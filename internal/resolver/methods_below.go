package resolver

import (
	"slices"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// methodsBelow answers which other methods and functions of a name the layer
// below a layer's build serves, and keeps the answer for the rest of the pass.
type methodsBelow struct {
	find   func(name string) []*graph.Node
	byName sync.Map // name -> []*graph.Node
}

// SetMethodsBelow installs that lookup. A layer's build reads only the files a
// commit affects, so a method name it finds once can have more definitions in
// the files it leaves to the layer below. find returns those of one name, in
// this pass's repository. Setup only: call it before resolving. A whole index
// has nothing below it and leaves this unset.
func (r *Resolver) SetMethodsBelow(find func(name string) []*graph.Node) {
	r.methodsBelow = &methodsBelow{find: find}
}

func (r *Resolver) namedBelow(name string) []*graph.Node {
	if r.methodsBelow == nil {
		return nil
	}
	if known, ok := r.methodsBelow.byName.Load(name); ok {
		return known.([]*graph.Node)
	}
	known, _ := r.methodsBelow.byName.LoadOrStore(name, withoutAttributedTerminals(r.methodsBelow.find(name)))
	return known.([]*graph.Node)
}

// withMethodsBelow adds to a name's candidates the ones the build did not
// read, when it read exactly one method the caller can reach: the choice then
// falls as in an index of the whole tree. Every other call keeps its
// candidates and asks nothing.
func (r *Resolver) withMethodsBelow(e *graph.Edge, name string, candidates []*graph.Node) []*graph.Node {
	if r.methodsBelow == nil {
		return candidates
	}
	methods := 0
	for _, c := range r.filterByReachability(e.FilePath, candidates) {
		if c.Kind == graph.KindMethod {
			methods++
		}
	}
	if methods != 1 {
		return candidates
	}
	_, languages := r.resolverNameScopeForEdge(e, r.callerRepoPrefix(e))
	all := slices.Clip(candidates)
	for _, n := range r.namedBelow(name) {
		if len(languages) == 0 || slices.Contains(languages, n.Language) {
			all = append(all, n)
		}
	}
	return genericInstantiationOnly(e, all)
}
