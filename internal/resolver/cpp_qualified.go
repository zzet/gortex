package resolver

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// cppScope is what stands in front of the name in a qualified C++ call.
type cppScope struct {
	name         string
	outer, class string // name, split before its last part
	// lookup holds the namespaces that name is looked up in, nearest first.
	// Those of one element are looked up together.
	lookup [][]string
	global bool // ::a::b::c()
	// dependent marks a template parameter or a decltype, which can be any class.
	dependent bool
}

func cppScopeOfCall(e *graph.Edge) cppScope {
	name, global := strings.CutPrefix(scopeMetaString(e.Meta, MetaScopeQualifier), "::")
	s := cppScope{
		name: name, global: global,
		dependent: strings.HasPrefix(name, "typename::") || strings.HasPrefix(name, "decltype("),
	}
	s.outer, s.class = splitQualifiedFunctionName(name)

	around, usings, _ := strings.Cut(scopeMetaString(e.Meta, MetaScopeLookup), ",")
	var opened []string
	for {
		s.lookup = append(s.lookup, []string{around})
		for using := range strings.SplitSeq(usings, ",") {
			if using = strings.TrimPrefix(using, "::"); using != "" {
				opened = append(opened, cppJoinScope(around, using))
			}
		}
		if around == "" {
			break
		}
		around = around[:max(strings.LastIndex(around, "::"), 0)]
	}
	s.lookup = append(s.lookup, opened)
	return s
}

// resolveCppQualifiedCall links a C++ call like `a::b::c()` to a function of the
// namespace or a method of the class that stands in front of the name. If no
// candidate fits, the call stays open: it goes outside the project.
func (r *Resolver) resolveCppQualifiedCall(e *graph.Edge, candidates []*graph.Node, stats *ResolveStats) {
	candidates = slices.DeleteFunc(slices.Clone(candidates), func(c *graph.Node) bool {
		return c.Kind != graph.KindFunction && c.Kind != graph.KindMethod
	})
	fits, proven := r.cppQualifiedCandidates(e, cppScopeOfCall(e), candidates)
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

// cppQualifiedCandidates returns the candidates that scope can mean. It reports
// false when they may as well be in another namespace or class.
func (r *Resolver) cppQualifiedCandidates(e *graph.Edge, scope cppScope, candidates []*graph.Node) ([]*graph.Node, bool) {
	if scope.dependent {
		return nil, false
	}
	for _, ns := range []string{cppJoinScope(scope.lookup[0][0], scope.outer), scope.outer} {
		methods := r.cppClassMethods(e, scope.class, ns, candidates)
		if len(methods) == 0 {
			continue
		}
		if exact, one := scope.find(scope.outer, methods, cppHasNamespace); len(exact) > 0 {
			return exact, one
		}
		return methods, !scope.global
	}
	if fits, proven := scope.namespaceMembers(candidates); len(fits) > 0 {
		return fits, proven
	}
	if fits := selectNodes(candidates, func(c *graph.Node) bool {
		return callerEnclosingClass(c) == scope.class || scopeMetaString(c.Meta, MetaScopeSpecialization) == scope.class
	}); len(fits) > 0 {
		return fits, false
	}
	if scope.name == "std" || strings.HasPrefix(scope.name, "std::") {
		return nil, false
	}
	isClass := slices.ContainsFunc(r.cachedFindNodesByNameInRepoForEdge(scope.class, r.callerRepoPrefix(e), e), func(n *graph.Node) bool {
		return n.Kind == graph.KindType
	})
	// A namespace opened by a macro isn't seen, so it is missing in the function.
	return selectNodes(candidates, func(c *graph.Node) bool {
		if !isClass && !cppNeedsClass(c) && !cppHasNamespace(c, func(ns string) bool { return ns != "" }) {
			return true
		}
		return cppInNamespace(c, func(ns string) bool {
			return ns == "" && !isClass || ns != "" && strings.HasSuffix(scope.name, "::"+ns)
		})
	}), false
}

// namespaceMembers returns the candidates in the namespace that the scope means.
// It reports false for one of a namespace that only ends like the scope: the
// `using` that would open it isn't in the file.
func (s cppScope) namespaceMembers(candidates []*graph.Node) ([]*graph.Node, bool) {
	if fits, one := s.find(s.name, candidates, cppInNamespace); len(fits) > 0 || s.global {
		return fits, one
	}
	return selectNodes(candidates, func(c *graph.Node) bool {
		return cppInNamespace(c, func(ns string) bool { return strings.HasSuffix(ns, "::"+s.name) })
	}), false
}

// find returns the candidates in the nearest namespace called name, and reports
// whether it is the only one that near.
func (s cppScope) find(name string, candidates []*graph.Node, in func(n *graph.Node, match func(ns string) bool) bool) ([]*graph.Node, bool) {
	for _, together := range s.lookup {
		var fits []*graph.Node
		found := map[string]bool{}
		for _, around := range together {
			want := cppJoinScope(around, name)
			if found[want] {
				continue
			}
			if members := selectNodes(candidates, func(c *graph.Node) bool {
				return in(c, func(ns string) bool { return ns == want })
			}); len(members) > 0 {
				found[want] = true
				fits = append(fits, members...)
			}
		}
		if len(fits) > 0 {
			return fits, len(found) == 1
		}
	}
	return nil, false
}

// cppHasNamespace reports whether match accepts the namespace n is in.
func cppHasNamespace(n *graph.Node, match func(ns string) bool) bool {
	if read := scopeMetaString(n.Meta, MetaScopeReadNamespace); read != "" {
		return slices.ContainsFunc(strings.Split(read, ","), match)
	}
	visible := scopeMetaString(n.Meta, MetaScopeVisibleNamespace)
	return match(scopeMetaString(n.Meta, MetaScopeNamespace)) || visible != "" && match(visible)
}

// cppInNamespace reports whether the name of n is looked up in a namespace that
// match accepts. So is a constructor's: `fmt::Buffer(1)` names the class.
func cppInNamespace(n *graph.Node, match func(ns string) bool) bool {
	if cppNeedsClass(n) {
		return false
	}
	if cppHasNamespace(n, match) {
		return true
	}
	// `buffer::buffer() {}` reads like a function of a namespace `buffer`.
	outer, last := splitQualifiedFunctionName(scopeMetaString(n.Meta, MetaScopeNamespace))
	return last == n.Name && match(outer)
}

// cppQualifierGuardKeep reports whether a part of the qualifier of a C++ call
// also names the namespace, the class or the path of target, or the path of a
// project header it includes. So `fmt::format()` may end in include/fmt/format.h or in the
// src/format.cc that includes it. A target that the file of the call includes is
// kept too.
func (r *Resolver) cppQualifierGuardKeep(e *graph.Edge, target *graph.Node) bool {
	qualifier := scopeMetaString(e.Meta, MetaScopeQualifier)
	if qualifier == "" {
		return false
	}
	parts := strings.Split(scopeMetaString(target.Meta, MetaScopeNamespace), "::")
	parts = append(parts, callerEnclosingClass(target))
	files := []string{target.FilePath}
	for _, imp := range r.callerOutEdges(target.FilePath) {
		// The include may not be linked to its file yet, but it has the path.
		if imp != nil && imp.Kind == graph.EdgeImports && scopeMetaString(imp.Meta, "include_kind") == "quoted" {
			files = append(files, imp.To[strings.LastIndex(imp.To, ":")+1:])
		}
	}
	for _, file := range files {
		parts = append(parts, strings.Split(strings.TrimSuffix(file, path.Ext(file)), "/")...)
	}
	for name := range strings.SplitSeq(qualifier, "::") {
		if name != "" && slices.Contains(parts, name) {
			return true
		}
	}
	return r.cppIncludes(r.edgeCallerFile(e), target.FilePath)
}

// maxCppIncludeFiles caps how many files cppIncludes looks through.
const maxCppIncludeFiles = 64

// cppIncludeSet is what a file includes, directly or through other headers.
type cppIncludeSet struct {
	files map[string]bool
	// open holds the headers with a folder in their name, like fmt/format.h, that
	// aren't near the file including them. They need an include path.
	open []string
}

// cppIncludes reports whether file includes target, directly or through other
// headers. A header that isn't found from the including file is looked up in the
// folders above target, as one of them is usually on the include path.
func (r *Resolver) cppIncludes(file, target string) bool {
	files := []string{file}
	for i := 0; i < len(files) && i < maxCppIncludeFiles; i++ {
		set := r.cppIncludesOf(files[i])
		if set.files[target] {
			return true
		}
		for _, header := range set.open {
			found := r.cppHeaderNear(header, target)
			if found == target {
				return true
			}
			if found != "" && !slices.Contains(files, found) {
				files = append(files, found)
			}
		}
	}
	return false
}

func (r *Resolver) cppIncludesOf(file string) cppIncludeSet {
	if set, ok := r.cppIncludeMemo[file]; ok {
		return set
	}
	set := cppIncludeSet{files: map[string]bool{}}
	files := []string{file}
	for i := 0; i < len(files) && i < maxCppIncludeFiles; i++ {
		for _, imp := range r.callerOutEdges(files[i]) {
			if imp == nil || imp.Kind != graph.EdgeImports {
				continue
			}
			header := imp.To[strings.LastIndex(imp.To, ":")+1:]
			if IsCppStdlibHeader(header) {
				continue
			}
			found := header
			if header != imp.To {
				found = r.cppHeaderNear(header, files[i])
			}
			switch {
			case found == "":
				if strings.Contains(header, "/") && !slices.Contains(set.open, header) {
					set.open = append(set.open, header)
				}
			case !set.files[found]:
				set.files[found] = true
				files = append(files, found)
			}
		}
	}
	if r.cppIncludeMemo == nil {
		r.cppIncludeMemo = make(map[string]cppIncludeSet)
	}
	r.cppIncludeMemo[file] = set
	return set
}

// cppHeaderNear looks for header next to file and in the folders above it.
func (r *Resolver) cppHeaderNear(header, file string) string {
	for dir := path.Dir(file); ; dir = path.Dir(dir) {
		if found := path.Join(dir, header); r.isCppFile(found) {
			return found
		}
		if dir == "." || dir == "/" {
			return ""
		}
	}
}

// isCppFile reports whether file is a file of the project.
func (r *Resolver) isCppFile(file string) bool {
	known, ok := r.cppFileMemo[file]
	if !ok {
		n := r.cachedGetNode(file)
		known = n != nil && n.Kind == graph.KindFile
		if r.cppFileMemo == nil {
			r.cppFileMemo = make(map[string]bool)
		}
		r.cppFileMemo[file] = known
	}
	return known
}

// cppNeedsClass reports whether n is a method and no constructor.
func cppNeedsClass(n *graph.Node) bool {
	class := callerEnclosingClass(n)
	return class != "" && class != n.Name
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
