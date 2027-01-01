package resolver

import (
	"cmp"
	"slices"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// lowerLayerMethodState answers which methods and functions of a name the layer
// beneath a sparse layer build has. The pass reads only the changed files and
// the context they name, so a method it finds once can have more definitions
// in files it leaves to the layer below. Unlike the fields
// (lowerLayerFieldState), names are asked when a call needs them: only a few of
// a pass's calls come down to a single method.
type lowerLayerMethodState struct {
	lookup func(name string) []*graph.Node
	byName sync.Map // name -> func() []*graph.Node, which asks once
}

// SetLowerLayerMethodLookup installs that lookup. It returns the methods and
// functions of one name in this pass's repository, without those of files the
// build changed or deleted. Pass nil to remove it. Setup-only: call before
// resolving, never concurrently with a pass.
func (r *Resolver) SetLowerLayerMethodLookup(lookup func(name string) []*graph.Node) {
	r.lowerLayerMethods = nil
	if lookup != nil {
		r.lowerLayerMethods = &lowerLayerMethodState{lookup: lookup}
	}
}

// methodsBelow returns the layer below's methods and functions of this name,
// also those of files the pass has read as context.
func (r *Resolver) methodsBelow(name string) []*graph.Node {
	state := r.lowerLayerMethods
	if state == nil || name == "" {
		return nil
	}
	ask, _ := state.byName.LoadOrStore(name, sync.OnceValue(func() []*graph.Node {
		return withoutAttributedTerminals(state.lookup(name))
	}))
	return ask.(func() []*graph.Node)()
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
	if methods != 1 {
		receiver := r.receiverTypeOf(e)
		if receiver == "" || !slices.ContainsFunc(candidates, func(c *graph.Node) bool {
			return c.Kind == graph.KindMethod && nodeReceiverType(c) == receiver
		}) {
			return candidates
		}
	}
	_, languages := r.resolverNameScopeForEdge(e, r.callerRepoPrefix(e))
	all := slices.Clone(candidates)
	for _, n := range genericInstantiationOnly(e, r.methodsBelow(name)) {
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
	for _, n := range r.methodsBelow(strings.TrimPrefix(graph.UnresolvedName(oldTo), "*.")) {
		if n.ID == id {
			return n
		}
	}
	return nil
}
