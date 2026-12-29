package resolver

import (
	"slices"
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
	for level := r.partsOf(e, start); len(level) > 0; {
		var parents []*graph.Node
		var found *graph.Node
		for _, child := range level {
			for _, parent := range r.parentTypes(e, child) {
				if seen[parent.ID] {
					continue
				}
				parts := r.partsOf(e, parent)
				for _, part := range parts {
					seen[part.ID] = true
				}
				parents = append(parents, parts...)
				method := r.methodDeclaredBy(parts, candidates)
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

// typeQuestion is what an answer about a type depends on: the names that the asking
// call sees, the type, and the method if the question is about one.
type typeQuestion struct {
	scope          resolverNameLookupScope
	typeID, method string
}

// parentTypes returns the types that child inherits methods from. A Go
// EdgeExtends is a defined type (`type X Y`), which gets no methods from Y.
// Java keeps the superclass on the type node instead of in an edge.
func (r *Resolver) parentTypes(e *graph.Edge, child *graph.Node) []*graph.Node {
	var parents []*graph.Node
	if r.parentsOfType != nil {
		scope, _ := r.resolverNameScopeForEdge(e, "")
		key := typeQuestion{scope: scope, typeID: child.ID}
		if known, ok := r.parentsOfType[key]; ok {
			return known
		}
		defer func() { r.parentsOfType[key] = parents }()
	}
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
// the closest of these holds more than one. The parts of a C# partial type are one.
func (r *Resolver) typeNear(e *graph.Edge, name, file string) *graph.Node {
	return nearestType(r.cachedFindNodesByNameInRepoForEdge(name, r.callerRepoPrefix(e), e), file, r.dirFor)
}

// nearestType is typeNear for the declarations of one name.
func nearestType(named []*graph.Node, file string, dirFor func(string) string) *graph.Node {
	var closest *graph.Node
	best, unique := 0, false
	for _, n := range named {
		if n.Kind != graph.KindType && n.Kind != graph.KindInterface {
			continue
		}
		rank := 1
		if n.FilePath == file {
			rank = 3
		} else if dirFor(n.FilePath) == dirFor(file) {
			rank = 2
		}
		if rank > best {
			closest, best, unique = n, rank, true
		} else if rank == best && !partsOfOneType(closest, n) {
			unique = false
		}
	}
	if !unique {
		return nil
	}
	return closest
}

// partsOf returns n and, for a C# partial type, its other parts. Each can be in a
// file of its own, and only one of them needs to name the parents.
func (r *Resolver) partsOf(e *graph.Edge, n *graph.Node) []*graph.Node {
	parts := []*graph.Node{n}
	if _, partial := csharpTypeKeyOf(n); partial {
		for _, other := range r.cachedFindNodesByNameInRepoForEdge(n.Name, r.callerRepoPrefix(e), e) {
			if other.ID != n.ID && partsOfOneType(n, other) {
				parts = append(parts, other)
			}
		}
	}
	return parts
}

// partsOfOneType reports whether a and b are parts of the same C# partial type.
func partsOfOneType(a, b *graph.Node) bool {
	one, partial := csharpTypeKeyOf(a)
	other, _ := csharpTypeKeyOf(b)
	return partial && one == other
}

// methodDeclaredBy returns the method among candidates that a type with these
// parts declares. A type's methods can be spread over the files of its directory.
func (r *Resolver) methodDeclaredBy(parts, candidates []*graph.Node) *graph.Node {
	var method *graph.Node
	for _, c := range candidates {
		if c.Kind != graph.KindMethod || nodeReceiverType(c) != parts[0].Name {
			continue
		}
		if slices.ContainsFunc(parts, func(part *graph.Node) bool { return part.FilePath == c.FilePath }) {
			return c
		}
		if method == nil && slices.ContainsFunc(parts, func(part *graph.Node) bool { return r.dirFor(part.FilePath) == r.dirFor(c.FilePath) }) {
			method = c
		}
	}
	return method
}
