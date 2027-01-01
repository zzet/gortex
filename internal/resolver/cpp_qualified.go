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

func cppScopeOfCall(e *graph.Edge, key string) cppScope {
	name, global := strings.CutPrefix(scopeMetaString(e.Meta, key), "::")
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
	scope := cppScopeOfCall(e, MetaScopeQualifier)
	fits, proven := r.cppQualifiedCandidates(e, scope, candidates)
	args := scopePositionalArgHints(e.Meta)
	if len(fits) > 0 {
		if fits = cppTakingArgs(args, fits); len(fits) == 0 {
			// One elsewhere fits less well, but takes the arguments. Something
			// has to tie it to the scope, as the right one may be in a library.
			fits, _ = r.cppQualifiedCandidates(e, scope, cppTakingArgs(args, candidates))
			fits = selectNodes(fits, func(c *graph.Node) bool { return r.cppSharesPartOf(scope.name, c) })
			proven = false
		}
		if missed := cppTakingArgs(args, r.cppMissedMembers(e, scope.class, candidates, fits)); len(missed) > 0 {
			fits = append(slices.Clone(fits), missed...)
			proven = false
		}
	}
	r.linkCppCall(e, args, fits, proven, stats)
}

// resolveCppTemporaryCall links a C++ call like `T(1).c()` to a method of the
// class T, or of its bases, and reports whether it settled the call. If T can't
// be found or is a function, the call is like any other on an object.
func (r *Resolver) resolveCppTemporaryCall(e *graph.Edge, candidates []*graph.Node, stats *ResolveStats) bool {
	fits, proven := r.cppTemporaryMethods(e, candidates)
	args := scopePositionalArgHints(e.Meta)
	if fits = cppTakingArgs(args, fits); len(fits) == 0 {
		return false
	}
	r.linkCppCall(e, args, fits, proven, stats)
	return true
}

// cppTemporaryMethods returns the candidates that are methods of the class T in
// a call like `T(1).c()`. It reports false when they may as well be in another.
func (r *Resolver) cppTemporaryMethods(e *graph.Edge, candidates []*graph.Node) ([]*graph.Node, bool) {
	if scopeMetaString(e.Meta, MetaScopeTemporary) == "" {
		return nil, false
	}
	scope := cppScopeOfCall(e, MetaScopeTemporary)
	if scope.dependent {
		return nil, false
	}
	named := r.cachedFindNodesByNameInRepoForEdge(scope.class, r.callerRepoPrefix(e), e)
	if slices.ContainsFunc(named, func(n *graph.Node) bool { return r.cppMakesObject(e, n) }) {
		return nil, false
	}
	classes := selectNodes(named, func(n *graph.Node) bool { return n.Kind == graph.KindType && n.Language == "cpp" })
	if scope.outer != "" {
		// A library can have a class or a function of that name: `std::move(a).c()`.
		// One whose namespace a macro opens has to be in a path like include/fmt.
		inside, _ := scope.find(scope.outer, classes, cppHasNamespace)
		if len(inside) == 0 {
			inside = selectNodes(classes, func(c *graph.Node) bool {
				return r.cppSharesPartOf(scope.outer, c) && cppHasNamespace(c, func(ns string) bool {
					return ns == "" || strings.HasSuffix(scope.outer, "::"+ns)
				})
			})
		}
		classes = inside
	}
	if len(classes) == 0 {
		return nil, false
	}
	return r.cppScopeMethods(e, scope, candidates)
}

// cppMakesObject reports whether a call of n's name, like `T(1)`, may be one of n
// and not of a constructor.
func (r *Resolver) cppMakesObject(e *graph.Edge, n *graph.Node) bool {
	class := cppClassOf(n)
	switch n.Kind {
	case graph.KindFunction:
		_, last := splitQualifiedFunctionName(scopeMetaString(n.Meta, MetaScopeNamespace))
		return class != n.Name && last != n.Name
	case graph.KindMethod:
		caller := r.cachedGetNode(e.From)
		return class != n.Name && caller != nil && class == callerEnclosingClass(caller)
	}
	return false
}

// linkCppCall links e to the one of fits that takes args best. If the scope of
// the call doesn't prove that it is one of them, the link is a guess.
func (r *Resolver) linkCppCall(e *graph.Edge, args []string, fits []*graph.Node, proven bool, stats *ResolveStats) {
	if len(fits) == 0 {
		stats.Unresolved++
		return
	}
	var pick *graph.Node
	if proven {
		pick = ResolveCppOverload(args, fits)
	}
	if pick != nil {
		if longer := cppMayTakeDefaults(args, fits); len(longer) > 0 {
			pick, proven, fits = nil, false, append(longer, pick)
		}
	}
	if pick == nil {
		proven = proven && len(fits) == 1
		pick = r.likeliestCppOverload(e, args, fits)
	}
	e.To = pick.ID
	if proven {
		e.Origin = graph.OriginASTResolved
		e.Confidence = 0.92
		e.Meta["resolution"] = "scope"
	}
	stats.Resolved++
}

// likeliestCppOverload picks one of fits, which args don't tell apart for sure.
func (r *Resolver) likeliestCppOverload(e *graph.Edge, args []string, fits []*graph.Node) *graph.Node {
	prefer := func(keep func(c *graph.Node) bool) {
		if kept := selectNodes(fits, keep); len(kept) > 0 {
			fits = kept
		}
	}
	prefer(func(c *graph.Node) bool { return r.cppTakesLiterals(e, args, c) })
	prefer(func(c *graph.Node) bool { return c.FilePath == e.FilePath || r.cppIncludes(e.FilePath, c.FilePath) })
	fits = r.nearestCppCandidates(e, fits)
	if pick := ResolveCppOverload(args, fits); pick != nil {
		return pick
	}
	// `f(format, args...)` is likelier than `f(style, format, args...)`.
	fewest := -1
	for _, c := range fits {
		if sig, ok := parseCppCandidate(c); ok && sig.reqParams <= len(args) && (fewest < 0 || sig.reqParams < fewest) {
			fewest = sig.reqParams
		}
	}
	prefer(func(c *graph.Node) bool {
		sig, ok := parseCppCandidate(c)
		return ok && sig.reqParams == fewest
	})
	return fits[0]
}

// cppTakesLiterals reports whether the literals among args can be passed to n. A
// class of the project only takes one that a constructor of it takes.
func (r *Resolver) cppTakesLiterals(e *graph.Edge, args []string, n *graph.Node) bool {
	sig, ok := parseCppCandidate(n)
	if !ok {
		return true
	}
	for i, arg := range args {
		if i == len(sig.paramTypes) || arg == cppArgPack {
			break
		}
		if arg != "string" && arg != "null" && !cppArithmetic[arg] {
			continue
		}
		class, shape := cppParamAt(sig, i)
		if shape.isPointer {
			if !r.cppMayConvertLiteral(e, arg, class, shape) {
				return false
			}
			continue
		}
		named := r.cachedFindNodesByNameInRepoForEdge(class, r.callerRepoPrefix(e), e)
		if !slices.ContainsFunc(named, func(c *graph.Node) bool { return c.Kind == graph.KindType }) {
			continue
		}
		constructors, takes := 0, false
		for _, c := range named {
			constructor, ok := parseCppCandidate(c)
			if !ok || !cppArityCompatible(constructor, 1) || len(constructor.paramTypes) == 0 || constructor.paramTypes[0] == class {
				continue
			}
			constructors++
			paramType, param := cppParamAt(constructor, 0)
			takes = takes || r.cppMayConvertLiteral(e, arg, paramType, param)
		}
		if constructors > 0 && !takes {
			return false
		}
	}
	return true
}

// cppMayConvertLiteral reports whether a literal can become a paramType without
// a constructor.
func (r *Resolver) cppMayConvertLiteral(e *graph.Edge, literal, paramType string, param cppShape) bool {
	if param.isPointer {
		// The character type can be wchar_t or a template's Char as well.
		return literal == "null" || literal == "string" && strings.Contains(strings.ToLower(paramType), "char")
	}
	if cppArithmetic[paramType] {
		return cppArithmetic[literal]
	}
	return !slices.ContainsFunc(r.cachedFindNodesByNameInRepoForEdge(paramType, r.callerRepoPrefix(e), e), func(c *graph.Node) bool {
		return c.Kind == graph.KindType
	})
}

// cppMissedMembers returns the candidates that are members of class, but read
// like functions of its namespace, as a macro in `class API Name {` hides the
// class from the parser. Its constructor then reads like one too.
func (r *Resolver) cppMissedMembers(e *graph.Edge, class string, candidates, known []*graph.Node) []*graph.Node {
	if class == "" {
		return nil
	}
	constructors := selectNodes(r.cachedFindNodesByNameInRepoForEdge(class, r.callerRepoPrefix(e), e), func(n *graph.Node) bool {
		return n.Kind == graph.KindFunction && n.Language == "cpp" && cppClassOf(n) == ""
	})
	return selectNodes(candidates, func(c *graph.Node) bool {
		return cppClassOf(c) == "" && !slices.Contains(known, c) && slices.ContainsFunc(constructors, func(n *graph.Node) bool {
			return n.FilePath == c.FilePath && n.StartLine < c.StartLine &&
				scopeMetaString(n.Meta, MetaScopeNamespace) == scopeMetaString(c.Meta, MetaScopeNamespace)
		})
	})
}

// cppQualifiedCandidates returns the candidates that scope can mean. It reports
// false when they may as well be in another namespace or class.
func (r *Resolver) cppQualifiedCandidates(e *graph.Edge, scope cppScope, candidates []*graph.Node) ([]*graph.Node, bool) {
	if scope.dependent {
		return nil, false
	}
	if methods, proven := r.cppScopeMethods(e, scope, candidates); len(methods) > 0 {
		return methods, proven
	}
	fits, proven := scope.namespaceMembers(candidates)
	if proven {
		return fits, true
	}
	// `auto a::Holder<int>::get()` reads like a function of a namespace too.
	if fits = append(fits, selectNodes(candidates, func(c *graph.Node) bool {
		return cppClassOf(c) == scope.class && !slices.Contains(fits, c)
	})...); len(fits) > 0 {
		return fits, false
	}
	if scope.name == "std" || strings.HasPrefix(scope.name, "std::") {
		return nil, false
	}
	isClass := slices.ContainsFunc(r.cachedFindNodesByNameInRepoForEdge(scope.class, r.callerRepoPrefix(e), e), func(n *graph.Node) bool {
		return n.Kind == graph.KindType
	})
	// A namespace opened by a macro isn't seen, so it is missing in the function.
	return r.cppLikeliest(e, scope.name, selectNodes(candidates, func(c *graph.Node) bool {
		if !isClass && !cppNeedsClass(c) && !cppHasNamespace(c, func(ns string) bool { return ns != "" }) {
			return true
		}
		return cppInNamespace(c, func(ns string) bool {
			return ns == "" && !isClass || ns != "" && strings.HasSuffix(scope.name, "::"+ns)
		})
	}))
}

// cppScopeMethods returns the candidates that are methods of the class that scope
// means. It reports false when they may as well be in another class.
func (r *Resolver) cppScopeMethods(e *graph.Edge, scope cppScope, candidates []*graph.Node) ([]*graph.Node, bool) {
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
	return nil, false
}

// cppLikeliest returns those of fits, whose namespace isn't fully known, that
// have the most in common with qualifier, and reports whether that is enough to
// be sure. It is if the target's own path has the parts of qualifier that its
// namespace lacks, like include/fmt/core.h for `fmt::detail::f()`. If only the
// path of a project header that the target's file includes has them, as in
// src/os.cc, that goes for a test as well, so it has to be the only one that fits.
func (r *Resolver) cppLikeliest(e *graph.Edge, qualifier string, fits []*graph.Node) ([]*graph.Node, bool) {
	// A function with the name of the one it calls is rather a wrapper of it.
	if others := selectNodes(fits, func(c *graph.Node) bool { return c.ID != e.From }); len(others) > 0 {
		fits = others
	} else {
		return fits, false
	}
	missing := func(c *graph.Node, files ...string) bool {
		var known []string
		for _, key := range []string{MetaScopeNamespace, MetaScopeReadNamespace} {
			known = append(known, strings.FieldsFunc(scopeMetaString(c.Meta, key), func(r rune) bool { return r == ':' || r == ',' })...)
		}
		for _, file := range files {
			known = append(known, cppPathParts(file)...)
		}
		for part := range strings.SplitSeq(qualifier, "::") {
			if !slices.Contains(known, part) {
				return true
			}
		}
		return false
	}
	if named := selectNodes(fits, func(c *graph.Node) bool { return !missing(c, cppPathInRepo(c, c.FilePath)) }); len(named) > 0 {
		return named, true
	}
	return fits, len(fits) == 1 && !missing(fits[0], r.cppProjectHeaders(fits[0])...)
}

// cppSharesPartOf reports whether a part of qualifier also names the namespace,
// the class or the path of n, or the path of a project header n's file includes.
func (r *Resolver) cppSharesPartOf(qualifier string, n *graph.Node) bool {
	parts := strings.Split(qualifier, "::")
	in := func(names []string) bool {
		return slices.ContainsFunc(names, func(name string) bool { return name != "" && slices.Contains(parts, name) })
	}
	return in([]string{cppClassOf(n)}) || in(cppPathParts(cppPathInRepo(n, n.FilePath))) ||
		cppHasNamespace(n, func(ns string) bool { return in(strings.Split(ns, "::")) }) ||
		slices.ContainsFunc(r.cppProjectHeaders(n), func(header string) bool { return in(cppPathParts(header)) })
}

// cppPathInRepo returns file without the name of the repository of n, which says
// nothing about a namespace: the tests in it have that name too.
func cppPathInRepo(n *graph.Node, file string) string {
	return strings.TrimPrefix(file, n.RepoPrefix+"/")
}

// cppProjectHeaders returns the quoted includes of n's file that are files of
// the project, next to it or in an include folder.
func (r *Resolver) cppProjectHeaders(n *graph.Node) []string {
	var headers []string
	for _, header := range r.cppQuotedIncludes(n.FilePath) {
		if r.isCppFile(header) {
			headers = append(headers, cppPathInRepo(n, header))
		} else if r.cppHeaderNear(header, n.FilePath) != "" || r.cppHeaderNear("include/"+header, n.FilePath) != "" {
			headers = append(headers, header)
		}
	}
	return headers
}

// cppMayTakeDefaults returns the functions that need more arguments than args
// has. A declaration elsewhere may have defaults for them, and isn't in the
// graph. Templates have theirs in the definition, as that is in a header.
func cppMayTakeDefaults(args []string, candidates []*graph.Node) []*graph.Node {
	return selectNodes(candidates, func(c *graph.Node) bool {
		sig, ok := parseCppCandidate(c)
		return ok && len(args) < sig.reqParams && cppClassOf(c) == "" && scopeMetaString(c.Meta, "cpp_template") == ""
	})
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
// kept too. For a call on a temporary, it has to be a method of that class
// or of a base.
func (r *Resolver) cppQualifierGuardKeep(e *graph.Edge, target *graph.Node) bool {
	if made := scopeMetaString(e.Meta, MetaScopeTemporary); made != "" {
		if methods, _ := r.cppTemporaryMethods(e, []*graph.Node{target}); len(methods) > 0 {
			return true
		}
		// `Buffer::Options().size()`, where Options is a class in Buffer.
		outer, class := splitQualifiedFunctionName(made)
		return callerEnclosingClass(target) == class && (outer == "" || r.cppSharesPartOf(outer, target))
	}
	qualifier := scopeMetaString(e.Meta, MetaScopeQualifier)
	if qualifier == "" {
		return false
	}
	parts := strings.Split(scopeMetaString(target.Meta, MetaScopeNamespace), "::")
	parts = append(parts, callerEnclosingClass(target))
	for _, file := range append(r.cppQuotedIncludes(target.FilePath), target.FilePath) {
		parts = append(parts, cppPathParts(file)...)
	}
	for name := range strings.SplitSeq(qualifier, "::") {
		if name != "" && slices.Contains(parts, name) {
			return true
		}
	}
	return r.cppIncludes(r.edgeCallerFile(e), target.FilePath)
}

// cppQuotedIncludes returns the paths of the quoted includes of file.
func (r *Resolver) cppQuotedIncludes(file string) []string {
	var paths []string
	for _, imp := range r.callerOutEdges(file) {
		// The include may not be linked to its file yet, but it has the path.
		if imp != nil && imp.Kind == graph.EdgeImports && scopeMetaString(imp.Meta, "include_kind") == "quoted" {
			paths = append(paths, imp.To[strings.LastIndex(imp.To, ":")+1:])
		}
	}
	return paths
}

func cppPathParts(file string) []string {
	return strings.Split(strings.TrimSuffix(file, path.Ext(file)), "/")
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
	if set, ok := r.cppIncludeMemo.Load(file); ok {
		return set.(cppIncludeSet)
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
	r.cppIncludeMemo.Store(file, set)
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
	if known, ok := r.cppFileMemo.Load(file); ok {
		return known.(bool)
	}
	n := r.cachedGetNode(file)
	known := n != nil && n.Kind == graph.KindFile
	r.cppFileMemo.Store(file, known)
	return known
}

// cppNeedsClass reports whether n is a method and no constructor.
func cppNeedsClass(n *graph.Node) bool {
	class := cppClassOf(n)
	return class != "" && class != n.Name
}

// cppClassOf returns the class that n is a member of, or the class template if
// that is a specialization.
func cppClassOf(n *graph.Node) string {
	if class := callerEnclosingClass(n); class != "" {
		return class
	}
	return scopeMetaString(n.Meta, MetaScopeSpecialization)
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
