package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// kotlinImportMatches reports whether path, the import that puts a called name in
// scope, names n. A top-level function or an extension is imported from its
// package (`a.b.go`), a member of an object from its owner (`a.b.Util.go`). A
// private or local declaration can't be imported. A name that the file imports
// from several places has several paths and names nothing.
func kotlinImportMatches(path string, n *graph.Node) bool {
	if n == nil || n.Kind != graph.KindFunction && n.Kind != graph.KindMethod || n.Meta["visibility"] == "private" || n.Meta["local"] == true || strings.Contains(path, "\n") {
		return false
	}
	scope, ok := strings.CutSuffix(path, "."+n.Name)
	if !ok {
		return false
	}
	if kotlinMember(n) {
		if n.Meta["companion"] == true {
			scope = strings.TrimSuffix(scope, ".Companion")
		}
		if scope, ok = strings.CutSuffix(scope, "."+nodeReceiverType(n)); !ok {
			return false
		}
	}
	return scope == scopePkgOf(n)
}

// kotlinMember reports whether n is declared inside a class or an object.
func kotlinMember(n *graph.Node) bool {
	return n.Kind == graph.KindMethod && n.Meta["extension_receiver"] == nil
}

// kotlinImportedCandidates returns the candidates that the import of a bare Kotlin
// call names. ok is false when the import doesn't decide the call, because a
// member of a receiver in scope goes before it.
func kotlinImportedCandidates(e *graph.Edge, candidates []*graph.Node) (named []*graph.Node, ok bool) {
	path, _ := e.Meta["kotlin_import"].(string)
	if path == "" || e.Kind != graph.EdgeCalls {
		return nil, false
	}
	receiver := edgeReceiverType(e)
	inLambda := e.Meta["kotlin_lambda"] == true
	for _, c := range candidates {
		if kotlinImportMatches(path, c) {
			named = append(named, c)
		} else if kotlinMember(c) && (inLambda || receiver != "" && nodeReceiverType(c) == receiver) {
			// A lambda may run on the type that has this member, and nothing
			// records the receiver of a lambda.
			return nil, false
		}
	}
	// A package can declare the name for several types. The receiver tells which
	// of them the call means.
	if receiver != "" {
		onReceiver := func(c *graph.Node) bool { return nodeReceiverType(c) == receiver }
		if slices.ContainsFunc(named, onReceiver) {
			named = slices.DeleteFunc(named, func(c *graph.Node) bool { return !onReceiver(c) })
		}
	}
	return named, true
}

// resolveKotlinImport binds a bare call to the function that the file imports by
// this name. A name imported from outside the repository, or one that several
// files declare in the imported package, stays open. It reports whether the import
// decided the call.
func (r *Resolver) resolveKotlinImport(e *graph.Edge, candidates []*graph.Node, stats *ResolveStats) bool {
	named, ok := kotlinImportedCandidates(e, candidates)
	if !ok {
		return false
	}
	near := func(name string, from *graph.Node) *graph.Node { return r.typeNear(e, name, from.FilePath) }
	if kotlinCallerHasMember(r.graph, r.cachedGetNode(e.From), candidates, near) {
		return false
	}
	only, _ := onlyDeclaration(named, nil)
	if only == nil {
		stats.Unresolved++
		return true
	}
	e.To = only.ID
	e.Origin = graph.OriginASTResolved
	e.Confidence = 0.9
	e.Meta["resolution"] = "kotlin_import"
	stats.Resolved++
	return true
}

// kotlinCallerHasMember reports whether the type of the caller has one of the
// candidates as a member, its own or one from a superclass or an interface. Such
// a member goes before an imported function. near returns the type that a name
// means in the file of a node.
func kotlinCallerHasMember(g graph.Store, caller *graph.Node, candidates []*graph.Node, near func(name string, from *graph.Node) *graph.Node) bool {
	if caller == nil || nodeReceiverType(caller) == "" || !slices.ContainsFunc(candidates, kotlinMember) {
		return false
	}
	own := nodeReceiverType(caller)
	if slices.ContainsFunc(candidates, func(c *graph.Node) bool {
		return kotlinMember(c) && c.RepoPrefix == caller.RepoPrefix && nodeReceiverType(c) == own
	}) {
		return true
	}
	start := near(own, caller)
	if start == nil {
		return false
	}
	return jvmMember(g, start, candidates, jvmParents{near: near}) != nil
}

// jvmMember returns the one of candidates that a Java or Kotlin type has as a
// member, its own or the first one it inherits from a superclass or an interface.
func jvmMember(g graph.Store, start *graph.Node, candidates []*graph.Node, parents jvmParents) *graph.Node {
	declaredBy := func(t *graph.Node, inherited bool) *graph.Node {
		for _, c := range candidates {
			if kotlinMember(c) && c.FilePath == t.FilePath && nodeReceiverType(c) == t.Name && (!inherited || c.Meta["visibility"] != "private") {
				return c
			}
		}
		return nil
	}
	if own := declaredBy(start, false); own != nil {
		return own
	}
	var member *graph.Node
	jvmMemberWalk(g, start, parents, func(parent *graph.Node) bool {
		member = declaredBy(parent, true)
		return member != nil
	})
	return member
}

// jvmParents finds the supertypes of a type. near returns the type that a name
// means in the file of a node. named, if set, returns the one that a Java type
// means by one of these names in full, which the type's node lists.
type jvmParents struct {
	near  func(name string, from *graph.Node) *graph.Node
	named func(full string, from *graph.Node) *graph.Node
}

// jvmMemberWalk visits the superclasses and interfaces of a Java or Kotlin type,
// the nearest ones first, until visit returns true. A class goes before all
// interfaces in Java, however far up it is.
func jvmMemberWalk(g graph.Store, start *graph.Node, find jvmParents, visit func(parent *graph.Node) bool) {
	seen := map[string]bool{start.ID: true}
	for types := []*graph.Node{start}; len(types) > 0; {
		child := types[0]
		types = types[1:]
		if child != start && visit(child) {
			return
		}
		add := func(parent *graph.Node, first bool) {
			if parent == nil || seen[parent.ID] {
				return
			}
			seen[parent.ID] = true
			if first {
				types = slices.Insert(types, 0, parent)
			} else {
				types = append(types, parent)
			}
		}
		if find.named != nil && child.Language == "java" {
			supertypes, _ := child.Meta["java_supers"].(string)
			for full := range strings.SplitSeq(supertypes, "\n\n") {
				if full != "" {
					parent := find.named(full, child)
					add(parent, parent != nil && parent.Kind == graph.KindType)
				}
			}
			continue
		}
		if name := scopeMetaString(child.Meta, MetaScopeParentClass); name != "" {
			add(find.near(javaBaseTypeName(name), child), false) // a Java class
		}
		for _, edge := range g.GetOutEdges(child.ID) {
			if edge == nil {
				continue
			}
			switch edge.Kind {
			case graph.EdgeExtends, graph.EdgeImplements, graph.EdgeComposes:
			case graph.EdgeReferences:
				if edge.Meta["ref_context"] != "inherit" { // an interface that extends another
					continue
				}
			default:
				continue
			}
			// The edge may not be resolved yet in this pass.
			if name := graph.UnresolvedName(edge.To); name != "" {
				add(find.near(name[strings.LastIndexAny(name, ".:")+1:], child), false)
			} else {
				add(g.GetNode(edge.To), false)
			}
		}
	}
}
