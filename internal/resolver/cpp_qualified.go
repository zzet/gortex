package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// resolveCppQualifiedCall links a C++ call like `a::b::c()` to a function of the
// namespace or a method of the class that stands in front of the name. If no
// candidate fits, the call stays open: it goes outside the project.
func (r *Resolver) resolveCppQualifiedCall(e *graph.Edge, qualifier string, candidates []*graph.Node, stats *ResolveStats) {
	candidates = slices.DeleteFunc(slices.Clone(candidates), func(c *graph.Node) bool {
		return c.Kind != graph.KindFunction && c.Kind != graph.KindMethod
	})
	fits, proven := r.cppQualifiedCandidates(e, qualifier, candidates)
	if len(fits) == 0 {
		stats.Unresolved++
		return
	}
	args := scopePositionalArgHints(e.Meta)
	var pick *graph.Node
	if proven {
		pick = ResolveCppOverload(args, fits)
	}
	if pick == nil {
		proven = proven && len(fits) == 1
		near := r.nearestCppCandidates(e, fits)
		if pick = ResolveCppOverload(args, near); pick == nil {
			pick = near[0]
		}
	}
	e.To = pick.ID
	if proven {
		e.Origin = graph.OriginASTResolved
		e.Confidence = 0.92
		e.Meta["resolution"] = "scope"
	}
	stats.Resolved++
}

// cppQualifiedCandidates returns the candidates that qualifier can mean in the
// caller of e. It reports false when the candidates don't say which namespace
// or class they are in, so that they may as well be in another one.
func (r *Resolver) cppQualifiedCandidates(e *graph.Edge, qualifier string, candidates []*graph.Node) ([]*graph.Node, bool) {
	var callerNs string
	if caller := r.cachedGetNode(e.From); caller != nil {
		callerNs = scopeMetaString(caller.Meta, MetaScopeNamespace)
	}
	outer, class := splitQualifiedFunctionName(qualifier)
	for _, ns := range []string{cppJoinScope(callerNs, outer), outer} {
		if methods := r.cppClassMethods(e, class, ns, candidates); len(methods) > 0 {
			return methods, true
		}
	}
	if fits := cppNamespaceMembers(callerNs, qualifier, candidates); len(fits) > 0 {
		return fits, true
	}
	if fits := selectNodes(candidates, func(c *graph.Node) bool { return callerEnclosingClass(c) == class }); len(fits) > 0 {
		return fits, false
	}
	isClass := slices.ContainsFunc(r.cachedFindNodesByNameInRepoForEdge(class, r.callerRepoPrefix(e), e), func(n *graph.Node) bool {
		return n.Kind == graph.KindType
	})
	if isClass || qualifier == "std" || strings.HasPrefix(qualifier, "std::") {
		return nil, false
	}
	// A namespace opened by a macro isn't seen, so it is missing in the function.
	return selectNodes(candidates, func(c *graph.Node) bool {
		return cppInNamespace(c, func(ns string) bool { return ns == "" || strings.HasSuffix(qualifier, "::"+ns) })
	}), false
}

// cppNamespaceMembers returns the candidates in the namespace that qualifier
// means in callerNs: looked up from the caller's namespace outwards, and then
// in any namespace, which a `using` can open.
func cppNamespaceMembers(callerNs, qualifier string, candidates []*graph.Node) []*graph.Node {
	in := func(match func(ns string) bool) []*graph.Node {
		return selectNodes(candidates, func(c *graph.Node) bool {
			return cppInNamespace(c, match)
		})
	}
	for around := callerNs; ; {
		want := cppJoinScope(around, qualifier)
		if fits := in(func(ns string) bool { return ns == want }); len(fits) > 0 {
			return fits
		}
		if around == "" {
			break
		}
		cut := max(strings.LastIndex(around, "::"), 0)
		around = around[:cut]
	}
	return in(func(ns string) bool { return strings.HasSuffix(ns, "::"+qualifier) })
}

// cppInNamespace reports whether the name of n is looked up in a namespace that
// match accepts. So is a constructor's: `fmt::Buffer(1)` names the class.
func cppInNamespace(n *graph.Node, match func(ns string) bool) bool {
	if class := callerEnclosingClass(n); class != "" && class != n.Name {
		return false
	}
	ns := scopeMetaString(n.Meta, MetaScopeNamespace)
	if visible := scopeMetaString(n.Meta, MetaScopeVisibleNamespace); match(ns) || visible != "" && match(visible) {
		return true
	}
	// `buffer::buffer() {}` reads like a function of a namespace `buffer`.
	outer, last := splitQualifiedFunctionName(ns)
	return last == n.Name && match(outer)
}

func cppJoinScope(outer, inner string) string {
	if outer == "" || inner == "" {
		return outer + inner
	}
	return outer + "::" + inner
}

func selectNodes(nodes []*graph.Node, keep func(*graph.Node) bool) []*graph.Node {
	var out []*graph.Node
	for _, n := range nodes {
		if keep(n) {
			out = append(out, n)
		}
	}
	return out
}

// nearestCppCandidates prefers candidates in the file of e, then in headers, and
// then in its folder or in a folder it includes from.
func (r *Resolver) nearestCppCandidates(e *graph.Edge, candidates []*graph.Node) []*graph.Node {
	distance := func(c *graph.Node) int {
		if c.FilePath == e.FilePath {
			return 0
		}
		distance := 1
		if isCppSourceFile(c.FilePath) {
			distance += 2
		}
		dir := r.dirFor(c.FilePath)
		if _, included := r.reachableDirsByFile[e.FilePath][dir]; !included && dir != r.dirFor(e.FilePath) {
			distance++
		}
		return distance
	}
	var near []*graph.Node
	nearest := 0
	for _, c := range candidates {
		if d := distance(c); len(near) == 0 || d < nearest {
			near, nearest = []*graph.Node{c}, d
		} else if d == nearest {
			near = append(near, c)
		}
	}
	return near
}
