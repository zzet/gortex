package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// kotlinImportMatches reports whether path, the import that puts a called name in
// scope, names n. A top-level function or an extension is imported from its
// package (`a.b.go`), a member of an object from its owner (`a.b.Util.go`). A
// private declaration can't be imported.
func kotlinImportMatches(path string, n *graph.Node) bool {
	if n == nil || n.Kind != graph.KindFunction && n.Kind != graph.KindMethod || n.Meta["visibility"] == "private" {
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
	if caller := r.cachedGetNode(e.From); caller != nil && nodeReceiverType(caller) != "" {
		own := nodeReceiverType(caller)
		if slices.ContainsFunc(candidates, func(c *graph.Node) bool { return kotlinMember(c) && nodeReceiverType(c) == own }) ||
			r.inheritedMethod(e, own, candidates) != nil {
			return false
		}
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
