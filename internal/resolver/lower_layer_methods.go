package resolver

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/zzet/gortex/internal/graph"
)

// lowerLayerMethodLimit is how many methods and functions of one name a call
// gets from the layer below. Only those that the call can bind count, so other
// languages don't use it up. A name with more is ambiguous for nearly every
// caller. Those beyond the limit that could still decide the call are read for
// it (deciding), again at most this many.
const lowerLayerMethodLimit = 256

// lowerLayerMethodState answers which methods and functions of a name the layer
// beneath a sparse layer build has. The pass reads only the changed files and
// the context they name, so a method it finds once can have more definitions
// in files it leaves to the layer below. Unlike the fields
// (lowerLayerFieldState), names are asked when a call needs them: only a few of
// a pass's calls come down to a single method.
type lowerLayerMethodState struct {
	declared  func(name string) []*graph.Node
	read      func(ids []string) []*graph.Node
	byName    sync.Map // name -> func() []*graph.Node, which asks once
	byScope   sync.Map // methodScope -> func() methodsInScope, which reads once
	byCall    sync.Map // methodCallShape -> func() decidingMethods, which reads once
	languages sync.Map // ID -> language, of every node read
	full      sync.Map // ID -> *graph.Node, of those a call got
}

// methodScope is a name as one language's callers see it.
type methodScope struct{ name, languageKey string }

// methodsInScope holds the first lowerLayerMethodLimit methods of a scope in
// full, and the others that may belong to it with no more than their ID, name,
// kind and file.
type methodsInScope struct{ first, rest []*graph.Node }

// methodCallShape is what decides which methods beyond the limit matter to a call.
type methodCallShape struct {
	methodScope
	file, receiver string
	generic        bool
}

// decidingMethods are the methods beyond the limit that matter to a call. more
// says that there are others, moreNamed that one of them may be on a type named
// like the receiver's.
type decidingMethods struct {
	methods         []*graph.Node
	more, moreNamed bool
}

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

// ofName lists what the layer below declares under a name, methods first: a
// member call binds a function only when there is no method.
func (s *lowerLayerMethodState) ofName(name string) []*graph.Node {
	ask, _ := s.byName.LoadOrStore(name, sync.OnceValue(func() []*graph.Node {
		all := slices.Clone(withoutAttributedTerminals(s.declared(name)))
		slices.SortFunc(all, func(a, b *graph.Node) int {
			if methodA, methodB := a.Kind == graph.KindMethod, b.Kind == graph.KindMethod; methodA != methodB {
				if methodA {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.ID, b.ID)
		})
		return slices.CompactFunc(all, func(a, b *graph.Node) bool { return a.ID == b.ID })
	}))
	return ask.(func() []*graph.Node)()
}

// firstOf reads nodes in full, in their order, until it has limit of those that
// eligible accepts. A node whose language is known not to fit isn't read again.
func (s *lowerLayerMethodState) firstOf(nodes []*graph.Node, limit int, languages []string, eligible func(*graph.Node) bool) []*graph.Node {
	var found []*graph.Node
	for len(nodes) > 0 && len(found) < limit {
		var ids []string
		for len(nodes) > 0 && len(ids) < lowerLayerMethodLimit {
			if s.mayBeIn(nodes[0], languages) {
				ids = append(ids, nodes[0].ID)
			}
			nodes = nodes[1:]
		}
		if len(ids) == 0 {
			break
		}
		for _, n := range s.read(ids) {
			s.languages.Store(n.ID, n.Language)
			if len(found) < limit && inLanguages(n.Language, languages) && eligible(n) {
				s.full.Store(n.ID, n)
				found = append(found, n)
			}
		}
	}
	return found
}

func (s *lowerLayerMethodState) mayBeIn(n *graph.Node, languages []string) bool {
	language, known := s.languages.Load(n.ID)
	return !known || inLanguages(language.(string), languages)
}

// inLanguages: no languages means all of them (resolverCompatibleLanguages).
func inLanguages(language string, languages []string) bool {
	return len(languages) == 0 || slices.Contains(languages, language)
}

// methodsBelow returns the layer below's methods and functions of this name in
// these languages, also those of files the pass has read as context.
func (r *Resolver) methodsBelow(name, languageKey string, languages []string) methodsInScope {
	state := r.lowerLayerMethods
	if state == nil || name == "" {
		return methodsInScope{}
	}
	ask, _ := state.byScope.LoadOrStore(methodScope{name, languageKey}, sync.OnceValue(func() methodsInScope {
		all := state.ofName(name)
		first := state.firstOf(all, lowerLayerMethodLimit, languages, func(*graph.Node) bool { return true })
		if len(first) < lowerLayerMethodLimit {
			return methodsInScope{first: first}
		}
		taken := make(map[string]struct{}, len(first))
		for _, n := range first {
			taken[n.ID] = struct{}{}
		}
		var rest []*graph.Node
		for _, n := range all {
			if _, is := taken[n.ID]; !is && state.mayBeIn(n, languages) {
				rest = append(rest, n)
			}
		}
		return methodsInScope{first: first, rest: rest}
	}))
	return ask.(func() methodsInScope)()
}

// anotherBelow reports whether the layer below has a method, or with functions
// also a function, of this name and language besides the one with this ID.
func (r *Resolver) anotherBelow(name, language, id string, functions bool) bool {
	return slices.ContainsFunc(r.methodsBelow(name, "only:"+language, []string{language}).first, func(n *graph.Node) bool {
		return n.ID != id && (n.Kind == graph.KindMethod || functions && n.Kind == graph.KindFunction)
	})
}

// deciding returns those of rest that can change where a call leads: the ones
// on a type named like its receiver, and the ones in a folder that its file can
// reach. If there are too many, the ones that are both come first.
func (r *Resolver) deciding(e *graph.Edge, shape methodCallShape, languages []string, rest []*graph.Node) decidingMethods {
	if len(rest) == 0 {
		return decidingMethods{}
	}
	state := r.lowerLayerMethods
	ask, _ := state.byCall.LoadOrStore(shape, sync.OnceValue(func() decidingMethods {
		var byRank [3][]*graph.Node
		named := map[string]struct{}{}
		for _, n := range rest {
			near := r.inReachOf(e, n)
			switch isNamed := shape.receiver != "" && symbolNames(n.ID, shape.receiver); {
			case isNamed && near:
				byRank[0] = append(byRank[0], n)
				named[n.ID] = struct{}{}
			case isNamed:
				byRank[1] = append(byRank[1], n)
				named[n.ID] = struct{}{}
			case near:
				byRank[2] = append(byRank[2], n)
			}
		}
		found := state.firstOf(slices.Concat(byRank[0], byRank[1], byRank[2]), lowerLayerMethodLimit+1, languages, func(n *graph.Node) bool {
			return len(genericInstantiationOnly(e, []*graph.Node{n})) == 1 &&
				(shape.receiver != "" && nodeReceiverType(n) == shape.receiver || r.inReachOf(e, n))
		})
		if len(found) <= lowerLayerMethodLimit {
			return decidingMethods{methods: found}
		}
		_, moreNamed := named[found[lowerLayerMethodLimit].ID]
		return decidingMethods{methods: found[:lowerLayerMethodLimit], more: true, moreNamed: moreNamed}
	}))
	return ask.(func() decidingMethods)()
}

// inReachOf reports whether a node is in the folder of the call's file or in
// one that the file imports from.
func (r *Resolver) inReachOf(e *graph.Edge, n *graph.Node) bool {
	dir := r.dirFor(n.FilePath)
	_, reachable := r.reachableDirsByFile[e.FilePath][dir]
	return reachable || dir == r.dirFor(e.FilePath)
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
// and asks nothing. more says that the layer below has other methods that the
// call could bind, and that none of those returned wins over them.
func (r *Resolver) withMethodsBelow(e *graph.Edge, name string, candidates []*graph.Node) (all []*graph.Node, more bool) {
	if r.lowerLayerMethods == nil {
		return candidates, false
	}
	methods := 0
	for _, c := range r.filterByReachability(e.FilePath, candidates) {
		if c.Kind == graph.KindMethod {
			methods++
		}
	}
	receiver, stdlib := r.receiverTypeOf(e)
	if stdlib || methods != 1 && (receiver == "" || !slices.ContainsFunc(candidates, func(c *graph.Node) bool {
		return c.Kind == graph.KindMethod && nodeReceiverType(c) == receiver
	})) {
		return candidates, false
	}
	scope, languages := r.resolverNameScopeForEdge(e, r.callerRepoPrefix(e))
	generic, _ := e.Meta[graph.MetaGenericInstantiation].(bool)
	below := r.methodsBelow(name, scope.languageKey, languages)
	beyond := r.deciding(e, methodCallShape{methodScope{name, scope.languageKey}, e.FilePath, receiver, generic}, languages, below.rest)
	all = slices.Clone(candidates)
	for _, n := range genericInstantiationOnly(e, slices.Concat(below.first, beyond.methods)) {
		if !slices.ContainsFunc(candidates, func(c *graph.Node) bool { return c.ID == n.ID }) {
			all = append(all, n)
		}
	}
	more = beyond.more && !slices.ContainsFunc(all, func(n *graph.Node) bool {
		return n.Kind == graph.KindMethod && receiver != "" && nodeReceiverType(n) == receiver && (!beyond.moreNamed || r.inReachOf(e, n))
	})
	if len(all) == len(candidates) {
		return candidates, more
	}
	slices.SortStableFunc(all, func(a, b *graph.Node) int { return cmp.Compare(a.ID, b.ID) })
	return all, more
}

// methodBelow returns the layer below's method that a call was linked to, or
// nil if the pass knows no such one.
func (r *Resolver) methodBelow(oldTo, id string) *graph.Node {
	if r.lowerLayerMethods == nil {
		return nil
	}
	state := r.lowerLayerMethods
	if n, ok := state.full.Load(id); ok {
		return n.(*graph.Node)
	}
	name := strings.TrimPrefix(graph.UnresolvedName(oldTo), "*.")
	if name == "" || !slices.ContainsFunc(state.ofName(name), func(n *graph.Node) bool { return n.ID == id }) {
		return nil
	}
	if found := state.read([]string{id}); len(found) == 1 {
		return found[0]
	}
	return nil
}
