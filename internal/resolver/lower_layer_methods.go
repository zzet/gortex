package resolver

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/zzet/gortex/internal/graph"
)

// lowerLayerMethodLimit is how many methods and functions of one name are read
// in full from the layer below. A name with more is ambiguous for nearly every
// caller. Those beyond the limit that could still decide a call are read for it
// (deciding), again at most this many.
const lowerLayerMethodLimit = 256

// lowerLayerMethodState answers which methods and functions of a name the layer
// beneath a sparse layer build has. The pass reads only the changed files and
// the context they name, so a method it finds once can have more definitions
// in files it leaves to the layer below. Unlike the fields
// (lowerLayerFieldState), names are asked when a call needs them: only a few of
// a pass's calls come down to a single method.
type lowerLayerMethodState struct {
	declared func(name string) []*graph.Node
	read     func(ids []string) []*graph.Node
	byName   sync.Map // name -> func() methodsOfName, which asks once
	byCall   sync.Map // methodCallShape -> func() []*graph.Node, which reads once
}

// methodsOfName holds what the layer below declares under one name, in the
// order of the IDs: the first lowerLayerMethodLimit in full, the rest with no
// more than their ID, name, kind and file.
type methodsOfName struct{ first, rest []*graph.Node }

// methodCallShape is what decides which methods beyond the limit matter to a call.
type methodCallShape struct{ name, file, receiver string }

// SetLowerLayerMethodLookup installs that lookup. declared returns every method
// and function of one name in this pass's repository, without those of files the
// build changed or deleted; of a node it has to fill only ID, name, kind and
// file. read returns the nodes with these IDs in full. Pass nil to remove the
// lookup. Setup-only: call before resolving, never concurrently with a pass.
func (r *Resolver) SetLowerLayerMethodLookup(declared func(name string) []*graph.Node, read func(ids []string) []*graph.Node) {
	r.lowerLayerMethods = nil
	if declared != nil && read != nil {
		r.lowerLayerMethods = &lowerLayerMethodState{declared: declared, read: read}
	}
}

func (s *lowerLayerMethodState) readAll(nodes []*graph.Node) []*graph.Node {
	if len(nodes) == 0 {
		return nil
	}
	ids := make([]string, len(nodes))
	for i, n := range nodes {
		ids[i] = n.ID
	}
	return s.read(ids)
}

func (s *lowerLayerMethodState) ofName(name string) methodsOfName {
	ask, _ := s.byName.LoadOrStore(name, sync.OnceValue(func() methodsOfName {
		all := slices.Clone(withoutAttributedTerminals(s.declared(name)))
		slices.SortFunc(all, func(a, b *graph.Node) int { return cmp.Compare(a.ID, b.ID) })
		all = slices.CompactFunc(all, func(a, b *graph.Node) bool { return a.ID == b.ID })
		head := min(len(all), lowerLayerMethodLimit)
		return methodsOfName{first: s.readAll(all[:head]), rest: all[head:]}
	}))
	return ask.(func() methodsOfName)()
}

// methodsBelow returns the layer below's methods and functions of this name,
// also those of files the pass has read as context, up to
// lowerLayerMethodLimit.
func (r *Resolver) methodsBelow(name string) []*graph.Node {
	if r.lowerLayerMethods == nil || name == "" {
		return nil
	}
	return r.lowerLayerMethods.ofName(name).first
}

// deciding returns the methods beyond the limit that can change where a call
// leads: those on a type named like its receiver, and those in a folder that its
// file can reach. If there are too many, the ones that are both come first.
func (r *Resolver) deciding(e *graph.Edge, name, receiver string) []*graph.Node {
	state := r.lowerLayerMethods
	rest := state.ofName(name).rest
	if len(rest) == 0 {
		return nil
	}
	ask, _ := state.byCall.LoadOrStore(methodCallShape{name, e.FilePath, receiver}, sync.OnceValue(func() []*graph.Node {
		reachable := r.reachableDirsByFile[e.FilePath]
		var byRank [3][]*graph.Node
		for _, n := range rest {
			_, near := reachable[r.dirFor(n.FilePath)]
			switch named := receiver != "" && symbolNames(n.ID, receiver); {
			case named && near:
				byRank[0] = append(byRank[0], n)
			case named:
				byRank[1] = append(byRank[1], n)
			case near:
				byRank[2] = append(byRank[2], n)
			}
		}
		found := slices.Concat(byRank[0], byRank[1], byRank[2])
		return state.readAll(found[:min(len(found), lowerLayerMethodLimit)])
	}))
	return ask.(func() []*graph.Node)()
}

// symbolNames reports whether the symbol part of an ID contains typeName as a
// whole word.
func symbolNames(id, typeName string) bool {
	_, symbol, _ := strings.Cut(id, "::")
	return slices.Contains(strings.FieldsFunc(symbol, func(c rune) bool {
		return c != '_' && c != '$' && !unicode.IsLetter(c) && !unicode.IsDigit(c)
	}), typeName)
}

// withMethodsBelow adds the layer below's candidates of a name when the pass
// has read exactly one method that the caller can reach, or one on a type named
// like the receiver's, which wins among any number of methods. So the choice
// falls as in an index of the whole tree. Every other call keeps its candidates
// and asks nothing.
func (r *Resolver) withMethodsBelow(e *graph.Edge, name string, candidates []*graph.Node) []*graph.Node {
	if r.lowerLayerMethods == nil {
		return candidates
	}
	methods := 0
	for _, c := range r.filterByReachability(e.FilePath, candidates) {
		if c.Kind == graph.KindMethod {
			methods++
		}
	}
	receiver := r.receiverTypeOf(e)
	if methods != 1 && (receiver == "" || !slices.ContainsFunc(candidates, func(c *graph.Node) bool {
		return c.Kind == graph.KindMethod && nodeReceiverType(c) == receiver
	})) {
		return candidates
	}
	_, languages := r.resolverNameScopeForEdge(e, r.callerRepoPrefix(e))
	all := slices.Clone(candidates)
	for _, n := range genericInstantiationOnly(e, slices.Concat(r.methodsBelow(name), r.deciding(e, name, receiver))) {
		if (len(languages) == 0 || slices.Contains(languages, n.Language)) &&
			!slices.ContainsFunc(candidates, func(c *graph.Node) bool { return c.ID == n.ID }) {
			all = append(all, n)
		}
	}
	if len(all) == len(candidates) {
		return candidates
	}
	slices.SortStableFunc(all, func(a, b *graph.Node) int { return cmp.Compare(a.ID, b.ID) })
	return all
}

// methodBelow returns the layer below's method that a call was linked to, or
// nil if the pass knows no such one.
func (r *Resolver) methodBelow(oldTo, id string) *graph.Node {
	if r.lowerLayerMethods == nil {
		return nil
	}
	methods := r.lowerLayerMethods.ofName(strings.TrimPrefix(graph.UnresolvedName(oldTo), "*."))
	is := func(n *graph.Node) bool { return n.ID == id }
	if i := slices.IndexFunc(methods.first, is); i >= 0 {
		return methods.first[i]
	}
	if i := slices.IndexFunc(methods.rest, is); i >= 0 {
		if found := r.lowerLayerMethods.readAll(methods.rest[i : i+1]); len(found) == 1 {
			return found[0]
		}
	}
	return nil
}
