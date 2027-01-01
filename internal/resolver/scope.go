package resolver

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Scope-resolution metadata keys. Extractors populate these on call
// edges and node payloads so the resolver can disambiguate same-named
// symbols using language-specific scope rules (C file-static, C++
// namespace + ADL, Java enclosing class / static-import, PHP
// namespace + parent::/self::) before falling back to the generic
// directory-locality cascade.
//
// Keep the key names short — every call edge in a million-symbol
// graph carries them, so a few bytes per key compound fast.
const (
	// MetaScopeNamespace — fully-qualified namespace the symbol lives
	// in (`std::detail`, `App\Service`, `com.example.foo`). Populated
	// on node payloads (KindFunction / KindMethod / KindType / …) and
	// on call edges (the namespace of the *caller*).
	MetaScopeNamespace = "scope_ns"

	// MetaScopeVisibleNamespace — MetaScopeNamespace without the inline
	// namespaces in it (`fmt` for `fmt::v11`), if there are any.
	MetaScopeVisibleNamespace = "scope_ns_visible"

	// MetaScopeReadNamespace is the namespace of a C++ definition as the braces of
	// its file say, when code that the parser can't read makes scope_ns differ. A
	// comma and the visible one follow if that is another. Only qualified calls
	// use it.
	MetaScopeReadNamespace = "scope_ns_read"

	// MetaScopeSpecialization is the class template that a C++ function belongs
	// to when its class is a specialization, which has no node.
	MetaScopeSpecialization = "scope_specialization"

	// MetaScopeQualifier — what stands in front of the name in a C++ call:
	// `a::b` for `a::b::c()`, with an alias declared in the file replaced.
	// `::a::b::c()` keeps the leading `::`.
	MetaScopeQualifier = "scope_qualifier"

	// MetaScopeTemporary — what stands in front of the arguments of the
	// temporary that a C++ method is called on: `a::T` for `a::T(1).c()`. It is
	// a function if there is no such class.
	MetaScopeTemporary = "scope_temporary"

	// MetaScopeLookup — where the first name of MetaScopeQualifier or
	// MetaScopeTemporary is looked up: the caller's namespace, which may be
	// empty, and then the ones that `using namespace` opens there, separated by
	// commas.
	MetaScopeLookup = "scope_lookup"

	// MetaScopeClass — name of the enclosing class for class-bound
	// callers / definitions (`User`, `App\Repository\UserRepo`).
	MetaScopeClass = "scope_class"

	// MetaScopeParentClass — name of the direct parent class. Set on
	// KindType nodes for C++/Java/PHP classes that extend a base.
	// Used by PHP's `parent::method` resolution and Java's super-call
	// disambiguation.
	MetaScopeParentClass = "scope_parent"

	// MetaScopeOuterClass — name of the lexically enclosing class for a
	// nested or anonymous Java class. Used when a bare call inside the
	// inner/anonymous class refers to a method of an enclosing class.
	MetaScopeOuterClass = "scope_outer"

	// MetaScopeBases — comma-separated direct bases of a C++ class or
	// struct, in the order of its base clause.
	MetaScopeBases = "scope_bases"

	// MetaScopeStatic — true on KindFunction nodes that have file-
	// local linkage (C `static void foo()`, PHP namespaced functions
	// that aren't reachable via `use function`). The resolver prefers
	// a static candidate defined in the caller's file over global
	// candidates with the same name.
	MetaScopeStatic = "scope_static"

	// MetaScopeKind — one of "unqualified", "qualified", "self",
	// "parent", "static", "method". Tells the resolver which scope-
	// resolution strategy to apply on a call edge.
	MetaScopeKind = "scope_kind"

	// MetaScopeArgTypes — comma-separated list of argument-type
	// names hinted by the C++ extractor for ADL ("Argument-Dependent
	// Lookup"). Each entry is a possibly-namespaced type
	// (`std::string`, `MyNs::Widget`); the resolver walks each
	// entry's namespace looking for a free function whose name
	// matches the call.
	MetaScopeArgTypes = "scope_arg_types"

	// MetaScopeUseAliases — semicolon-separated `alias=>target` pairs
	// from PHP `use function NS\foo as bar` declarations in the
	// caller's file. The resolver translates an unresolved call to
	// `bar` into a search for `NS\foo` before falling back to the
	// generic cascade.
	MetaScopeUseAliases = "scope_use_aliases"
)

// Per-language scope-kind constants. Stamped on the call edge by the
// extractor when the call site is something other than a plain
// unqualified identifier — `parent::foo()`, `self::foo()`,
// `Class::staticFoo()`, etc.
const (
	ScopeKindUnqualified = "unqualified"
	ScopeKindQualified   = "qualified"
	ScopeKindSelf        = "self"
	ScopeKindParent      = "parent"
	ScopeKindStatic      = "static"
)

// scopeMetaString returns the string value at key in m, or "" if
// missing / wrong type. Tiny accessor that keeps the hot path tidy.
func scopeMetaString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

// scopeMetaBool returns the bool value at key in m, or false if
// missing / wrong type.
func scopeMetaBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, _ := m[key].(bool)
	return v
}

// scopeArgTypeHints decodes the MetaScopeArgTypes payload into a
// slice of type-name strings (already split, no whitespace). Empty
// when the key is missing or the call has no positional arguments.
func scopeArgTypeHints(m map[string]any) []string {
	raw := scopeMetaString(m, MetaScopeArgTypes)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := parts[:0]
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// scopePositionalArgHints decodes MetaScopeArgTypes preserving argument
// positions (unlike scopeArgTypeHints, which drops empties for ADL). A "?"
// placeholder — an argument the extractor could not type — decodes to "" so the
// overload ranker treats that slot as unknown (compatible with any parameter).
func scopePositionalArgHints(m map[string]any) []string {
	raw := scopeMetaString(m, MetaScopeArgTypes)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, len(parts))
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if p == "?" {
			p = ""
		}
		out[i] = p
	}
	return out
}

// scopeUseAliases decodes the MetaScopeUseAliases payload into a
// map of (local-alias → fully-qualified target). Empty when the file
// has no `use function` declarations.
func scopeUseAliases(m map[string]any) map[string]string {
	raw := scopeMetaString(m, MetaScopeUseAliases)
	if raw == "" {
		return nil
	}
	out := make(map[string]string, 4)
	for _, pair := range strings.Split(raw, ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		eq := strings.IndexByte(pair, '=')
		if eq <= 0 || eq+2 > len(pair) || pair[eq+1] != '>' {
			continue
		}
		alias := strings.TrimSpace(pair[:eq])
		target := strings.TrimSpace(pair[eq+2:])
		if alias == "" || target == "" {
			continue
		}
		out[alias] = target
	}
	return out
}

// preferScopeCandidate returns the best per-language candidate for
// an unresolved call edge, or nil to fall through to the generic
// resolver cascade. Each language's branch is conservative — it
// returns nil unless it has high-confidence scope evidence — so the
// generic cascade still handles the long tail.
//
// The dispatch keys off the caller node's Language (not the edge,
// because legacy edges may not carry language). Returning nil keeps
// the resolver behavior identical for unsupported languages.
func (r *Resolver) preferScopeCandidate(e *graph.Edge, name string, candidates []*graph.Node) *graph.Node {
	caller := r.cachedGetNode(e.From)
	if caller == nil {
		return nil
	}
	switch caller.Language {
	case "abap":
		if perform, _ := e.Meta["abap_perform"].(bool); perform {
			return r.preferABAPForm(caller, candidates)
		}
	case "c":
		return r.preferCStaticCandidate(e, caller, candidates)
	case "cpp":
		return r.preferCppScopeCandidate(e, caller, name, candidates)
	case "java":
		return r.preferJavaScopeCandidate(e, caller, name, candidates)
	case "php":
		return r.preferPhpScopeCandidate(e, caller, name, candidates)
	}
	return nil
}

// ABAP includes share the enclosing program's FORM definitions, even when
// an export puts each include in its own directory.
func (r *Resolver) preferABAPForm(caller *graph.Node, candidates []*graph.Node) *graph.Node {
	owners := r.abapIncludeOwners(caller)
	var match *graph.Node
	for _, candidate := range candidates {
		if form, _ := candidate.Meta["abap_form"].(bool); !form || candidate.RepoPrefix != caller.RepoPrefix {
			continue
		}
		if candidate.FilePath == caller.FilePath {
			return candidate
		}
		for owner := range r.abapIncludeOwners(candidate) {
			if owners[owner] {
				if match != nil && match.ID != candidate.ID {
					return nil
				}
				match = candidate
			}
		}
	}
	return match
}

func (r *Resolver) abapIncludeOwners(n *graph.Node) map[string]bool {
	base := strings.ToLower(path.Base(n.FilePath))
	name := strings.TrimSuffix(strings.TrimSuffix(base, ".abap"), ".prog")
	owners := map[string]bool{n.FilePath: true}
	// INCLUDE edges can still be pending, resolved to a file, or stored as
	// external when generic import resolution could not map the SAP name.
	for _, id := range []string{n.FilePath, "unresolved::import::" + name, "external::" + name} {
		for _, edge := range r.graph.GetInEdges(id) {
			if edge.Kind == graph.EdgeImports {
				if parent := r.cachedGetNode(edge.From); parent != nil && parent.Language == "abap" && parent.RepoPrefix == n.RepoPrefix {
					owners[parent.FilePath] = true
				}
			}
		}
	}
	return owners
}

// preferCStaticCandidate — C scope rule: a `static` function has
// file-local linkage, so a same-file static candidate is the only
// legal target for an unresolved call when one exists. Prevents the
// generic cascade from binding the call to an extern function of
// the same name in a different translation unit.
func (r *Resolver) preferCStaticCandidate(e *graph.Edge, caller *graph.Node, candidates []*graph.Node) *graph.Node {
	for _, c := range candidates {
		if c.Kind != graph.KindFunction {
			continue
		}
		if c.FilePath != caller.FilePath {
			continue
		}
		if scopeMetaBool(c.Meta, MetaScopeStatic) {
			return c
		}
	}
	// File-local-static rule cuts the other way too: if a candidate
	// is `static` in a *different* file, it cannot be a legal target.
	// Filter it out by returning the first non-static candidate when
	// every same-file alternative is non-static. Caller falls through
	// otherwise.
	return nil
}

// preferCppScopeCandidate — C++ scope rule: namespace match wins
// over directory/locality match. ADL (Argument-Dependent Lookup):
// for an unqualified call `foo(a, b)`, if any of a's, b's argument
// types name a class in namespace `N`, then `N::foo` is a candidate.
// Implementation order:
//  1. Same-namespace function/method match (lexical scope).
//  2. ADL: walk each scope_arg_types entry's namespace.
//  3. Fall through to the generic cascade.
func (r *Resolver) preferCppScopeCandidate(e *graph.Edge, caller *graph.Node, name string, candidates []*graph.Node) *graph.Node {
	// In-engine overload resolution first: rank the candidates by C++ arity +
	// implicit-conversion-sequence and pick the best-viable. Returns nil to
	// DEGRADE to the namespace cascade when it cannot decide (no signatures,
	// no viable candidate, or genuine ambiguity), so it never binds a wrong
	// overload.
	if best := ResolveCppOverload(scopePositionalArgHints(e.Meta), candidates); best != nil {
		return best
	}
	callerNs := scopeMetaString(caller.Meta, MetaScopeNamespace)
	if callerNs != "" {
		for _, c := range candidates {
			if c.Kind != graph.KindFunction && c.Kind != graph.KindMethod {
				continue
			}
			if scopeMetaString(c.Meta, MetaScopeNamespace) == callerNs {
				return c
			}
		}
	}
	hints := scopeArgTypeHints(e.Meta)
	if len(hints) == 0 {
		return nil
	}
	adlNamespaces := make(map[string]struct{}, len(hints))
	for _, typeName := range hints {
		ns := splitNamespaceFromQualifiedName(typeName)
		if ns == "" {
			continue
		}
		adlNamespaces[ns] = struct{}{}
	}
	if len(adlNamespaces) == 0 {
		return nil
	}
	for _, c := range candidates {
		if c.Kind != graph.KindFunction && c.Kind != graph.KindMethod {
			continue
		}
		if _, ok := adlNamespaces[scopeMetaString(c.Meta, MetaScopeNamespace)]; ok {
			return c
		}
	}
	return nil
}

// cppOwnClassMethods returns the candidates that a bare call in a method finds
// through the method's class: the methods of the class itself, or else those of
// the nearest classes it derives from. C++ stops at the first class that has the
// name, whatever the arguments are, so nothing else can be meant.
//
// Nil when the call isn't bare (`::size()`, `std::size(x)`, `key.size()`), or
// when none of these classes is known to have the name.
func (r *Resolver) cppOwnClassMethods(e *graph.Edge, candidates []*graph.Node) []*graph.Node {
	if scopeMetaString(e.Meta, MetaScopeKind) != ScopeKindUnqualified {
		return nil
	}
	caller := r.cachedGetNode(e.From)
	if caller == nil || caller.Language != "cpp" ||
		!slices.ContainsFunc(candidates, func(c *graph.Node) bool { return c.Kind == graph.KindMethod }) {
		return nil
	}
	return r.cppClassMethods(e, callerEnclosingClass(caller), scopeMetaString(caller.Meta, MetaScopeNamespace), candidates)
}

// cppClassMethods returns the candidates that are methods of the class name in
// the namespace ns, or else of the nearest classes it derives from.
func (r *Resolver) cppClassMethods(e *graph.Edge, name, ns string, candidates []*graph.Node) []*graph.Node {
	nearDirs := map[string]bool{r.dirFor(e.FilePath): true}
	for dir := range r.reachableDirsByFile[e.FilePath] {
		nearDirs[dir] = true
	}
	type classRef struct{ name, ns string }
	level := []classRef{{name, ns}}
	seen := map[classRef]bool{}
	for hops := 0; hops < 8 && len(level) > 0; hops++ {
		var found []*graph.Node
		var bases []classRef
		for _, class := range level {
			if class.name == "" || seen[class] {
				continue
			}
			seen[class] = true
			classes, methods := r.cppClass(e, class.name, class.ns, candidates, nearDirs)
			found = append(found, methods...)
			for _, n := range classes {
				for _, base := range strings.Split(scopeMetaString(n.Meta, MetaScopeBases), ",") {
					ns, name := splitQualifiedFunctionName(base)
					if ns == "" {
						ns = scopeMetaString(n.Meta, MetaScopeNamespace)
					}
					bases = append(bases, classRef{name, ns})
				}
			}
		}
		if len(found) > 0 {
			return found
		}
		level = bases
	}
	return nil
}

// cppClass returns the definitions of the class that name means in the file of
// e, and the candidates that are its methods. Unrelated classes often share a
// name. One in the file itself comes first, and one in another source file is
// out of reach. If several are left, only those near the file count: in its
// folder, in a folder it includes from, or next to a class found before.
func (r *Resolver) cppClass(e *graph.Edge, name, ns string, candidates []*graph.Node, nearDirs map[string]bool) (classes, methods []*graph.Node) {
	var local, shared []*graph.Node
	otherFiles := map[string]bool{}
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(name, r.callerRepoPrefix(e), e) {
		// A forward declaration says nothing about the class.
		if n.Kind != graph.KindType || n.Language != "cpp" || !cppMayShareNamespace(n, ns) ||
			scopeMetaBool(n.Meta, "declaration_only") {
			continue
		}
		otherFiles[n.FilePath] = true
		if n.FilePath == e.FilePath {
			local = append(local, n)
		} else if !isCppSourceFile(n.FilePath) {
			shared = append(shared, n)
		}
	}
	isNear := func(n *graph.Node) bool { return nearDirs[r.dirFor(n.FilePath)] }
	unique := len(local)+len(shared) == 1
	for _, n := range append(local, shared...) {
		if (len(local) > 0 && n.FilePath != e.FilePath) || (!unique && !isNear(n)) {
			continue
		}
		classes = append(classes, n)
		delete(otherFiles, n.FilePath)
	}
	for _, n := range classes {
		nearDirs[r.dirFor(n.FilePath)] = true
	}
	for _, c := range candidates {
		if c.Kind == graph.KindMethod && callerEnclosingClass(c) == name && !otherFiles[c.FilePath] &&
			cppMayShareNamespace(c, ns) && (unique || isNear(c)) {
			methods = append(methods, c)
		}
	}
	return classes, methods
}

// isCppSourceFile reports whether no other file is expected to include path.
func isCppSourceFile(file string) bool {
	switch path.Ext(file) {
	case ".cc", ".cpp", ".cxx", ".C", ".metal":
		return true
	}
	return false
}

// cppMayShareNamespace reports whether n can be in the namespace ns. A file
// that opens a namespace with `using` or a macro names less of it than another,
// and so does the user of an inline namespace, so a missing part is no proof of
// a different one.
func cppMayShareNamespace(n *graph.Node, ns string) bool {
	short, long := scopeMetaString(n.Meta, MetaScopeNamespace), ns
	if len(short) > len(long) {
		short, long = long, short
	}
	return short == "" || short == long ||
		strings.HasPrefix(long, short+"::") || strings.HasSuffix(long, "::"+short)
}

// preferJavaScopeCandidate — Java scope rule: an unqualified call
// inside class C must bind to a method declared on C (or inherited
// via extends/implements) before any other class. Static-imported
// methods + outer-class methods are tried in order before the
// generic cascade.
func (r *Resolver) preferJavaScopeCandidate(e *graph.Edge, caller *graph.Node, name string, candidates []*graph.Node) *graph.Node {
	enclosing := callerEnclosingClass(caller)
	if enclosing == "" {
		return nil
	}
	// A selector call whose receiver is typed as a DIFFERENT class is not an
	// enclosing-class call: `testee.triggerException()` must bind to the
	// receiver's type, not to a same-named method that merely happens to live
	// in the caller's own class. Only bare calls (no receiver type) and calls
	// on a receiver typed as the enclosing class itself use this rule; the
	// receiver-type passes own everything else.
	if rt := edgeReceiverType(e); rt != "" && rt != enclosing {
		return nil
	}
	// Nor is a call that names another class in front of the method, such as
	// `RequestDispatch.get(req)`; see javaQualifiedMethod.
	if qualifier := javaCallQualifier(e); qualifier != "" && qualifier != enclosing {
		return nil
	}
	receiver := scopeMetaString(e.Meta, graph.JavaReceiverMeta)
	// Only `this` can have the type of an anonymous class, which has no name.
	if receiver == graph.JavaReceiverExpr && isJavaAnonymousTypeName(enclosing) {
		return nil
	}
	matchClass := func(cls string, sameFileOnly bool) *graph.Node {
		var fallback *graph.Node
		for _, c := range candidates {
			if c.Kind != graph.KindMethod {
				continue
			}
			if scopeMetaString(c.Meta, MetaScopeClass) != cls && !receiverEquals(c, cls) {
				continue
			}
			if c.FilePath == caller.FilePath {
				return c
			}
			if !sameFileOnly && fallback == nil {
				fallback = c
			}
		}
		return fallback
	}
	matchHierarchy := func(start string, sameFileStart bool) *graph.Node {
		if c := matchClass(start, sameFileStart); c != nil {
			return c
		}
		visited := map[string]struct{}{start: {}}
		current := start
		for hops := 0; hops < 8; hops++ {
			parent := r.javaParentClass(caller, current)
			if parent == "" {
				break
			}
			if _, seen := visited[parent]; seen {
				break
			}
			visited[parent] = struct{}{}
			if c := matchClass(parent, false); c != nil {
				return c
			}
			current = parent
		}
		return nil
	}
	if outer, qualified := strings.CutSuffix(receiver, ".this"); qualified {
		return matchHierarchy(outer, true)
	}
	// Pass 1 & 2: enclosing class and its super-class chain.
	// An enclosing class (including an anonymous class whose `T$anon@L` name
	// is only unique within one file) lives in the caller's file, so never
	// fall back to a same-named class in another file for `start`.
	if c := matchHierarchy(enclosing, true); c != nil {
		return c
	}
	// Pass 3: lexically enclosing outer classes (for anonymous and nested
	// classes) and their super-class chains. Lexically enclosing classes are
	// always in the caller's file. A call on anything, even on `this`, is no
	// call on them.
	if receiver != "" || edgeReceiverType(e) != "" || javaCallQualifier(e) != "" {
		return nil
	}
	visitedOuter := map[string]struct{}{enclosing: {}}
	current := enclosing
	for hops := 0; hops < 8; hops++ {
		outer := r.javaOuterClass(caller, current)
		if outer == "" {
			break
		}
		if _, seen := visitedOuter[outer]; seen {
			break
		}
		visitedOuter[outer] = struct{}{}
		if c := matchHierarchy(outer, true); c != nil {
			return c
		}
		current = outer
	}
	return nil
}

// preferPhpScopeCandidate — PHP scope rule: `parent::foo` walks the
// extends chain; `self::foo` is the enclosing class; `use function`
// aliases translate before search; unqualified calls in a namespace
// resolve in the same namespace before the global one. The edge's
// MetaScopeKind tells us which subroutine to run.
func (r *Resolver) preferPhpScopeCandidate(e *graph.Edge, caller *graph.Node, name string, candidates []*graph.Node) *graph.Node {
	switch scopeMetaString(e.Meta, MetaScopeKind) {
	case ScopeKindParent:
		parent, ok := r.phpParentID(strings.TrimSuffix(caller.ID, "."+caller.Name))
		if !ok {
			return nil
		}
		for _, c := range candidates {
			if c.Kind == graph.KindMethod && strings.TrimSuffix(c.ID, "."+c.Name) == parent {
				return c
			}
		}
		return nil
	case ScopeKindSelf:
		enclosing := callerEnclosingClass(caller)
		if enclosing == "" {
			return nil
		}
		for _, c := range candidates {
			if c.Kind != graph.KindMethod {
				continue
			}
			if scopeMetaString(c.Meta, MetaScopeClass) == enclosing ||
				receiverEquals(c, enclosing) {
				return c
			}
		}
		return nil
	}
	// Default: respect `use function` aliases + same-namespace
	// preference for unqualified calls.
	if alias := scopeUseAliases(e.Meta)[name]; alias != "" {
		ns, baseName := splitQualifiedFunctionName(alias)
		for _, c := range candidates {
			if c.Kind != graph.KindFunction {
				continue
			}
			if c.Name != baseName {
				continue
			}
			if ns == "" || scopeMetaString(c.Meta, MetaScopeNamespace) == ns {
				return c
			}
		}
	}
	callerNs := scopeMetaString(caller.Meta, MetaScopeNamespace)
	if callerNs == "" {
		return nil
	}
	for _, c := range candidates {
		if c.Kind != graph.KindFunction {
			continue
		}
		if scopeMetaString(c.Meta, MetaScopeNamespace) == callerNs {
			return c
		}
	}
	return nil
}

// callerEnclosingClass returns the enclosing class name for a caller
// node. Prefers the explicit MetaScopeClass stamp; falls back to the
// receiver field for method nodes so older indexes still work.
func callerEnclosingClass(caller *graph.Node) string {
	if cls := scopeMetaString(caller.Meta, MetaScopeClass); cls != "" {
		return cls
	}
	if caller.Kind == graph.KindMethod {
		return nodeReceiverType(caller)
	}
	return ""
}

// receiverEquals returns true when candidate is a method whose
// receiver type matches name.
func receiverEquals(candidate *graph.Node, name string) bool {
	if candidate.Kind != graph.KindMethod {
		return false
	}
	return nodeReceiverType(candidate) == name
}

// javaParentClass returns the Java parent class name for `child`, by
// looking at the child class's MetaScopeParentClass stamp on its
// graph node.
func (r *Resolver) javaParentClass(caller *graph.Node, child string) string {
	return r.javaTypeMeta(caller, child, MetaScopeParentClass, false)
}

// javaOuterClass returns the lexically enclosing Java class name for `inner`,
// from its MetaScopeOuterClass stamp. A lexically enclosing class is always
// in the caller's file.
func (r *Resolver) javaOuterClass(caller *graph.Node, inner string) string {
	return r.javaTypeMeta(caller, inner, MetaScopeOuterClass, true)
}

func (r *Resolver) javaTypeMeta(caller *graph.Node, typeName, key string, sameFileOnly bool) string {
	var fallback string
	var sawSameFile bool
	for _, n := range r.graph.FindNodesByName(typeName) {
		if n.Kind != graph.KindType && n.Kind != graph.KindInterface {
			continue
		}
		if n.Language != "java" {
			continue
		}
		val := scopeMetaString(n.Meta, key)
		if caller != nil && n.FilePath == caller.FilePath {
			if val != "" {
				return val
			}
			sawSameFile = true
			continue
		}
		if !sameFileOnly && fallback == "" && val != "" {
			fallback = val
		}
	}
	if sawSameFile || sameFileOnly {
		return ""
	}
	return fallback
}

// splitNamespaceFromQualifiedName splits a possibly-namespaced
// identifier into its (namespace, base) parts. "std::string" →
// "std", "App\Service\Foo" → "App\Service". Returns ""
// namespace for bare identifiers.
func splitNamespaceFromQualifiedName(name string) string {
	if i := strings.LastIndex(name, "::"); i >= 0 {
		return name[:i]
	}
	if i := strings.LastIndex(name, `\`); i >= 0 {
		return name[:i]
	}
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[:i]
	}
	return ""
}

// splitQualifiedFunctionName splits a fully-qualified function name
// into (namespace, base). Mirrors splitNamespaceFromQualifiedName
// but also returns the base name.
func splitQualifiedFunctionName(name string) (ns, base string) {
	if i := strings.LastIndex(name, "::"); i >= 0 {
		return name[:i], name[i+2:]
	}
	if i := strings.LastIndex(name, `\`); i >= 0 {
		return name[:i], name[i+1:]
	}
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[:i], name[i+1:]
	}
	return "", name
}
