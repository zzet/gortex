package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// inheritedMethod returns the method that a call reaches through the parents of
// its receiver type, nearest parent first. It returns nil when no parent in the
// repository declares the method, or when two parents at the same distance do.
func (r *Resolver) inheritedMethod(e *graph.Edge, receiverType string, candidates []*graph.Node) *graph.Node {
	start := r.typeNear(e, receiverType, e.FilePath)
	if start == nil {
		return nil
	}
	seen := map[string]bool{start.ID: true}
	for level := []*graph.Node{start}; len(level) > 0; {
		var parents []*graph.Node
		var found *graph.Node
		for _, child := range level {
			for _, parent := range r.parentTypes(e, child) {
				if seen[parent.ID] {
					continue
				}
				seen[parent.ID] = true
				parents = append(parents, parent)
				method := r.methodDeclaredBy(parent, candidates)
				if method == nil {
					continue
				}
				if found != nil {
					return nil
				}
				found = method
			}
		}
		if found != nil {
			return found
		}
		level = parents
	}
	return nil
}

// parentTypes returns the types that child inherits methods from. A Go
// EdgeExtends is a defined type (`type X Y`), which gets no methods from Y.
// Java keeps the superclass on the type node instead of in an edge.
func (r *Resolver) parentTypes(e *graph.Edge, child *graph.Node) []*graph.Node {
	var parents []*graph.Node
	add := func(n *graph.Node) {
		if n != nil && (n.Kind == graph.KindType || n.Kind == graph.KindInterface) {
			parents = append(parents, n)
		}
	}
	for _, edge := range r.graph.GetOutEdges(child.ID) {
		if edge == nil || (edge.Kind != graph.EdgeComposes && (edge.Kind != graph.EdgeExtends || child.Language == "go")) {
			continue
		}
		// The parent's own edge may not be resolved yet in this pass.
		if name := graph.UnresolvedName(edge.To); name != "" {
			add(r.typeNear(e, name[strings.LastIndexAny(name, ".:")+1:], child.FilePath))
		} else {
			add(r.cachedGetNode(edge.To))
		}
	}
	if name := scopeMetaString(child.Meta, MetaScopeParentClass); name != "" {
		add(r.typeNear(e, javaBaseTypeName(name), child.FilePath))
	}
	return parents
}

// typeNear returns the type called name that file refers to: the one in the same
// file, else in the same directory, else in the repository. It returns nil when
// the closest of these holds more than one.
func (r *Resolver) typeNear(e *graph.Edge, name, file string) *graph.Node {
	var closest *graph.Node
	best, count := 0, 0
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(name, r.callerRepoPrefix(e), e) {
		if n.Kind != graph.KindType && n.Kind != graph.KindInterface {
			continue
		}
		rank := 1
		if n.FilePath == file {
			rank = 3
		} else if r.dirFor(n.FilePath) == r.dirFor(file) {
			rank = 2
		}
		if rank > best {
			closest, best, count = n, rank, 0
		}
		if rank == best {
			count++
		}
	}
	if count != 1 {
		return nil
	}
	return closest
}

// methodDeclaredBy returns owner's method among candidates. A type's methods can
// be spread over the files of its directory.
func (r *Resolver) methodDeclaredBy(owner *graph.Node, candidates []*graph.Node) *graph.Node {
	var method *graph.Node
	for _, c := range candidates {
		if c.Kind != graph.KindMethod || nodeReceiverType(c) != owner.Name {
			continue
		}
		if c.FilePath == owner.FilePath {
			return c
		}
		if method == nil && r.dirFor(c.FilePath) == r.dirFor(owner.FilePath) {
			method = c
		}
	}
	return method
}
