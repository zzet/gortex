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
	seen := map[string]bool{start.ID: true}
	for types := []*graph.Node{start}; len(types) > 0; types = types[1:] {
		child := types[0]
		var parents []*graph.Node
		if name := scopeMetaString(child.Meta, MetaScopeParentClass); name != "" {
			parents = append(parents, near(javaBaseTypeName(name), child)) // a Java class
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
				parents = append(parents, near(name[strings.LastIndexAny(name, ".:")+1:], child))
			} else {
				parents = append(parents, g.GetNode(edge.To))
			}
		}
		for _, parent := range parents {
			if parent == nil || seen[parent.ID] {
				continue
			}
			seen[parent.ID] = true
			if slices.ContainsFunc(candidates, func(c *graph.Node) bool {
				return kotlinMember(c) && c.FilePath == parent.FilePath && nodeReceiverType(c) == parent.Name && c.Meta["visibility"] != "private"
			}) {
				return true
			}
			types = append(types, parent)
		}
	}
	return false
}
