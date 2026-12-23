package resolver

import (
	"slices"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// maxGoEmbedDepth bounds the walk through embedded types.
const maxGoEmbedDepth = 8

// resolveGoMethodCall binds a Go method call or method value by Go's rules:
//
//   - A receiver of a type the repository declares has the methods that type
//     declares, then those its embedded types promote. No other type's method
//     is a candidate, whatever its name.
//   - A receiver of another repository's type stays unresolved here.
//   - A call through an interface binds to one implementation, marked as such.
//   - A receiver of unknown type binds only to the one method of that name: in
//     the repository, or in the caller's package and those it imports if the
//     caller's own has it.
func (r *Resolver) resolveGoMethodCall(e *graph.Edge, name string, candidates []*graph.Node, stats *ResolveStats) {
	if e.Meta != nil {
		delete(e.Meta, "dispatch")
	}
	caller := r.cachedGetNode(e.From)
	if field, _ := e.Meta["recv_field"].(string); field != "" && caller != nil {
		if types, ok := r.goFieldTypes(e, caller, field); ok {
			method, iface := r.goSelectMethod(e, types, name)
			r.bindGoMethod(e, method, iface, candidates, stats)
			return
		}
	}
	if receiver := edgeReceiverType(e); receiver != "" {
		importPath, _ := e.Meta[graph.MetaReceiverImport].(string)
		types := r.goTypes(e, receiver, importPath, r.dirFor(e.FilePath), false)
		method, iface := r.goSelectMethod(e, types, name)
		if len(types) == 0 && importPath == "" {
			// The type's own file may be out of the graph while it is replaced.
			for _, c := range candidates {
				if c.Kind == graph.KindMethod && r.goReceiverKey(c) == r.dirFor(e.FilePath)+"\x00"+receiver {
					method = c
				}
			}
			if method != nil {
				r.bindGoMethod(e, method, nil, candidates, stats)
				return
			}
		}
		if method == nil && iface == nil {
			// The extractor takes NewFoo to return a Foo. This one may not.
			if result, ok := r.goResultTypes(e, "New"+receiver, importPath, 0); ok {
				method, iface = r.goSelectMethod(e, result, name)
				r.bindGoMethod(e, method, iface, candidates, stats)
				return
			}
		}
		if len(types) > 0 {
			r.bindGoMethod(e, method, iface, candidates, stats)
			return
		}
		if importPath != "" && !r.goOwnImport(e, importPath) {
			stats.Unresolved++
			return
		}
		// The type was guessed from a constructor's name and does not exist.
	}
	if function, i := goReceiverFunc(e); function != "" {
		importPath, _ := e.Meta[graph.MetaReceiverImport].(string)
		types, ok := r.goResultTypes(e, function, importPath, i)
		if ok || importPath != "" && !r.goOwnImport(e, importPath) {
			method, iface := r.goSelectMethod(e, types, name)
			r.bindGoMethod(e, method, iface, candidates, stats)
			return
		}
	}

	callable := r.goCallable(e, candidates)
	if near := r.filterByReachability(e.FilePath, callable); len(near) == 1 && r.dirFor(near[0].FilePath) == r.dirFor(e.FilePath) {
		callable = near
	}
	if len(callable) != 1 {
		stats.Unresolved++
		return
	}
	lone := callable[0]
	// The receiver is not the calling method's own: that one has a known type.
	if caller != nil && caller.Kind == graph.KindMethod &&
		r.goReceiverKey(caller) == r.goReceiverKey(lone) {
		stats.Unresolved++
		return
	}
	e.To, e.Origin, e.Confidence = lone.ID, graph.OriginASTInferred, 0.7
	stats.Resolved++
}

// goFieldTypes returns the declared type of the field a method calls through,
// `s.field.name()` with s its own receiver: none when the repository does not
// declare it. ok is false when the field is not found.
func (r *Resolver) goFieldTypes(e *graph.Edge, caller *graph.Node, field string) (types []*graph.Node, ok bool) {
	fields := r.cachedFindNodesByNameInRepoForEdge(field, r.callerRepoPrefix(e), e)
	owners := r.goTypes(e, stripGoTypeArgs(nodeReceiverType(caller)), "", r.dirFor(caller.FilePath), true)
	for depth := 0; depth < maxGoEmbedDepth && len(owners) > 0; depth++ {
		var next []*graph.Node
		for _, t := range owners {
			key := r.dirFor(t.FilePath) + "\x00" + t.Name
			for _, f := range fields {
				if f.Kind != graph.KindField || r.goReceiverKey(f) != key {
					continue
				}
				text, _ := f.Meta["field_type"].(string)
				importPath, _ := f.Meta[graph.MetaFieldTypeImport].(string)
				text = stripGoTypeArgs(strings.TrimPrefix(text, "*"))
				if importPath != "" {
					text = text[strings.LastIndexByte(text, '.')+1:]
				}
				return r.goTypes(e, text, importPath, r.dirFor(f.FilePath), true), true
			}
			next = append(next, r.goEmbedded(e, t)...)
		}
		owners = next
	}
	return nil, false
}

// bindGoMethod binds e to method, or to an implementation of iface, or leaves
// it unresolved when both are nil.
func (r *Resolver) bindGoMethod(e *graph.Edge, method, iface *graph.Node, candidates []*graph.Node, stats *ResolveStats) {
	switch {
	case method != nil:
		e.To, e.Origin, e.Confidence = method.ID, graph.OriginASTResolved, 0.85
		if r.dirFor(method.FilePath) == r.dirFor(e.FilePath) {
			e.Confidence = 0.95
		}
		stats.Resolved++
	case iface != nil:
		r.resolveGoInterfaceCall(e, iface, candidates, stats)
	default:
		stats.Unresolved++
	}
}

// goCallable returns the methods among candidates that code in e's file can
// call: a test file's only from the tests beside it, and an unexported one
// only from its own package.
func (r *Resolver) goCallable(e *graph.Edge, candidates []*graph.Node) []*graph.Node {
	dir, inTest := r.dirFor(e.FilePath), strings.HasSuffix(e.FilePath, "_test.go")
	out := candidates[:0:0]
	for _, c := range candidates {
		if c.Kind != graph.KindMethod {
			continue
		}
		if r.dirFor(c.FilePath) != dir && !isExportedGoName(c.Name) {
			continue
		}
		if strings.HasSuffix(c.FilePath, "_test.go") && (!inTest || r.dirFor(c.FilePath) != dir) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// resolveGoInterfaceCall binds a call through iface to one type that has all of
// its methods. The graph has no node for the interface's own method, so an
// implementation is where its callers are found; every caller gets the same
// one, as far as possible the main one: not a test's, declaring rather than
// embedding the methods, named like the interface, near the caller.
func (r *Resolver) resolveGoInterfaceCall(e *graph.Edge, iface *graph.Node, candidates []*graph.Node, stats *ResolveStats) {
	dir := r.dirFor(e.FilePath)
	var pick *graph.Node
	var pickRank [4]int
	for _, c := range r.goCallable(e, candidates) {
		promoted := r.goPromotedMethods(e, c, iface)
		if promoted < 0 {
			continue
		}
		rank := [4]int{0, promoted, 1, 1}
		if strings.HasSuffix(c.FilePath, "_test.go") {
			rank[0] = 1
		}
		if strings.EqualFold(stripGoTypeArgs(nodeReceiverType(c)), iface.Name) {
			rank[2] = 0
		}
		if r.dirFor(c.FilePath) == dir {
			rank[3] = 0
		}
		if order := slices.Compare(rank[:], pickRank[:]); pick == nil || order < 0 || order == 0 && c.ID < pick.ID {
			pick, pickRank = c, rank
		}
	}
	if pick == nil {
		stats.Unresolved++
		return
	}
	if e.Meta == nil {
		e.Meta = map[string]any{}
	}
	e.Meta["dispatch"] = "interface"
	e.To, e.Origin, e.Confidence = pick.ID, graph.OriginASTInferred, 0.7
	stats.Resolved++
}

// goPromotedMethods returns how many of iface's methods the receiver type of
// method has from types it embeds, -1 when it lacks one. Parameter types are
// not compared.
func (r *Resolver) goPromotedMethods(e *graph.Edge, method, iface *graph.Node) int {
	receiver := r.goReceiverKey(method)
	key := iface.ID + "\x00" + receiver
	r.goPromotedMu.Lock()
	promoted, ok := r.goPromotedMemo[key]
	r.goPromotedMu.Unlock()
	if ok {
		return promoted
	}
	types := r.goTypes(e, stripGoTypeArgs(nodeReceiverType(method)), "", r.dirFor(method.FilePath), true)
	for _, name := range r.goInterfaceMethods(e, iface) {
		m, i := r.goSelectMethod(e, types, name)
		if m == nil && i == nil {
			promoted = -1
			break
		}
		if m == nil || r.goReceiverKey(m) != receiver {
			promoted++
		}
	}
	r.goPromotedMu.Lock()
	if r.goPromotedMemo == nil {
		r.goPromotedMemo = map[string]int{}
	}
	r.goPromotedMemo[key] = promoted
	r.goPromotedMu.Unlock()
	return promoted
}

// goInterfaceMethods returns the methods iface and the interfaces it embeds
// name.
func (r *Resolver) goInterfaceMethods(e *graph.Edge, iface *graph.Node) []string {
	var names []string
	level, seen := []*graph.Node{iface}, map[string]bool{}
	for len(level) > 0 {
		t := level[0]
		level = level[1:]
		if seen[t.ID] {
			continue
		}
		seen[t.ID] = true
		names = append(names, interfaceMethodNames(t.Meta)...)
		level = append(level, r.goEmbedded(e, t)...)
	}
	return names
}

// goSelectMethod returns what x.name means for an x of one of types: the
// method declared at the shallowest depth of embedding, or the interface that
// has it. Both are nil when there is none, or two at that depth.
func (r *Resolver) goSelectMethod(e *graph.Edge, types []*graph.Node, name string) (method, iface *graph.Node) {
	methods := r.cachedFindNodesByNameInRepoForEdge(name, r.callerRepoPrefix(e), e)
	level, seen := types, map[string]bool{}
	for depth := 0; depth < maxGoEmbedDepth && len(level) > 0; depth++ {
		found := map[string]bool{}
		var next []*graph.Node
		for _, t := range level {
			key := r.dirFor(t.FilePath) + "\x00" + t.Name
			if seen[t.ID] {
				continue
			}
			seen[t.ID] = true
			if t.Kind == graph.KindInterface && slices.Contains(interfaceMethodNames(t.Meta), name) {
				iface = t
				found[key] = true
				continue
			}
			for _, m := range methods {
				if m.Kind == graph.KindMethod && r.goReceiverKey(m) == key {
					if !found[key] {
						method = m
					}
					found[key] = true
				}
			}
			if !found[key] {
				next = append(next, r.goEmbedded(e, t)...)
			}
		}
		if len(found) == 1 {
			return method, iface
		}
		if len(found) > 1 {
			return nil, nil
		}
		level = next
	}
	return nil, nil
}

// goEmbedded returns the types t embeds that the repository declares.
func (r *Resolver) goEmbedded(e *graph.Edge, t *graph.Node) (types []*graph.Node) {
	for _, embed := range metaStrings(t.Meta, graph.MetaEmbeds) {
		types = append(types, r.goNamedTypes(e, embed, r.dirFor(t.FilePath))...)
	}
	return types
}

// goTypes returns the types called name that code in directory dir means: with
// importPath, those of that package, or of any with that clause when only its
// name is known; without one, those of its own package. A
// name read from a signature has lost its package, so unless exact is set a
// name its own package lacks stands for that type in any package.
func (r *Resolver) goTypes(e *graph.Edge, name, importPath, dir string, exact bool) []*graph.Node {
	repo := r.callerRepoPrefix(e)
	var all, local []*graph.Node
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(name, repo, e) {
		if n.Kind != graph.KindType && n.Kind != graph.KindInterface || n.Language != "go" {
			continue
		}
		at := r.dirFor(n.FilePath)
		if importPath != "" {
			clause, unknown := strings.CutPrefix(importPath, graph.UnknownImportPrefix)
			if unknown && n.Meta[graph.MetaGoPackage] == clause || !unknown && r.goPackageDir(at, repo, importPath) {
				all = append(all, n)
			}
			continue
		}
		all = append(all, n)
		if at == dir {
			local = append(local, n)
		}
	}
	if importPath == "" && (exact || len(local) > 0) {
		return local
	}
	return all
}

// goReceiverFunc returns the function whose result e's receiver holds, and
// which result.
func goReceiverFunc(e *graph.Edge) (name string, result int) {
	name, _ = e.Meta[graph.MetaReceiverFunc].(string)
	name, index, _ := strings.Cut(name, "#")
	result, _ = strconv.Atoi(index)
	return name, result
}

// goResultTypes returns the declared type of result i of the function called
// name in the package importPath names, the caller's own without one; for a
// type of that name, whose call is a conversion, that type. ok is false when
// the package declares neither, or the function is generic.
func (r *Resolver) goResultTypes(e *graph.Edge, name, importPath string, i int) (types []*graph.Node, ok bool) {
	repo, dir := r.callerRepoPrefix(e), r.dirFor(e.FilePath)
	for _, fn := range r.cachedFindNodesByNameInRepoForEdge(name, repo, e) {
		at := r.dirFor(fn.FilePath)
		if fn.Kind != graph.KindFunction || fn.Meta["type_params"] != nil || importPath == "" && at != dir ||
			importPath != "" && !r.goPackageDir(at, repo, importPath) {
			continue
		}
		results := metaStrings(fn.Meta, graph.MetaResultTypes)
		if i >= len(results) || results[i] == "" {
			return nil, true
		}
		return r.goNamedTypes(e, results[i], at), true
	}
	types = r.goTypes(e, name, importPath, dir, true)
	return types, len(types) > 0
}

// goNamedTypes returns the types a name spelled as in graph.MetaEmbeds means
// in directory dir.
func (r *Resolver) goNamedTypes(e *graph.Edge, name, dir string) []*graph.Node {
	importPath := ""
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		importPath, name = name[:i], name[i+1:]
	}
	return r.goTypes(e, name, importPath, dir, true)
}

// goPackageDir reports whether directory dir of repo holds the package
// importPath names. Without the repository's module path, a directory the
// import path ends with is taken for it.
func (r *Resolver) goPackageDir(dir, repo, importPath string) bool {
	if replacement, ok := goModuleReplacementFor(r.goModuleReplacements, repo, importPath); ok && replacement.Directory != "" {
		return dir == replacement.Directory
	}
	rel := dir
	if repo != "" {
		rel = strings.TrimPrefix(strings.TrimPrefix(dir, repo), "/")
	}
	if rel == "." {
		rel = ""
	}
	module := r.goModules[repo]
	if module != "" && (importPath == module || strings.HasPrefix(importPath, module+"/")) {
		return rel == strings.TrimPrefix(strings.TrimPrefix(importPath, module), "/")
	}
	if rel != "" && strings.HasSuffix(rel, "/"+importPath) { // vendored or replaced
		return true
	}
	return module == "" && dirMatchesImport(rel, importPath)
}

// goOwnImport reports whether importPath is known to name a package of the
// caller's module.
func (r *Resolver) goOwnImport(e *graph.Edge, importPath string) bool {
	module := r.goModules[r.callerRepoPrefix(e)]
	return module != "" && (importPath == module || strings.HasPrefix(importPath, module+"/"))
}

// goReceiverKey identifies the type a Go method belongs to.
func (r *Resolver) goReceiverKey(method *graph.Node) string {
	return r.dirFor(method.FilePath) + "\x00" + stripGoTypeArgs(nodeReceiverType(method))
}

func stripGoTypeArgs(name string) string {
	name, _, _ = strings.Cut(name, "[")
	return name
}

func metaStrings(meta map[string]any, key string) []string {
	switch values := meta[key].(type) {
	case []string:
		return values
	case []any:
		out := make([]string, 0, len(values))
		for _, v := range values {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// resolveGoMethodCall binds a Go method call the caller's repository could not
// answer to another repository's method: that of the receiver's type or, when
// the type is unknown or has it only by embedding, the one method of that name
// the call can mean. A method of the caller's own repository is never taken:
// Resolver.resolveGoMethodCall has already refused it.
func (cr *CrossRepoResolver) resolveGoMethodCall(e *graph.Edge, candidates []*graph.Node, stats *CrossRepoStats) {
	callerRepo, callerWS := cr.callerRepoPrefix(e), cr.callerWorkspaceID(e)
	receiver := edgeReceiverType(e)
	importPath, _ := e.Meta[graph.MetaReceiverImport].(string)
	reachable := cr.reachabilityChecker(e)
	bind := func(c *graph.Node, origin string, confidence float64) {
		e.To, e.Origin, e.Confidence = c.ID, origin, confidence
		stats.Resolved++
		if isCrossRepoHop(callerRepo, c.RepoPrefix) {
			e.CrossRepo = true
			stats.CrossRepoEdges++
			stats.ByRepo[c.RepoPrefix]++
		}
	}
	var foreign, exact []*graph.Node
	for _, c := range candidates {
		if c.Kind != graph.KindMethod || !isExportedGoName(c.Name) || strings.HasSuffix(c.FilePath, "_test.go") {
			continue
		}
		if c.RepoPrefix == callerRepo {
			if receiver == "" {
				stats.Unresolved++
				return
			}
			continue
		}
		if !reachable(c.RepoPrefix) || !cr.crossWorkspaceEligible(callerWS, candidateWorkspaceID(c), "") {
			continue
		}
		inPackage := true
		if module := cr.goModules[c.RepoPrefix]; importPath != "" && module != "" {
			if importPath != module && !strings.HasPrefix(importPath, module+"/") {
				continue
			}
			inPackage = filePathDir(c.FilePath) == c.RepoPrefix+strings.TrimPrefix(importPath, module)
		}
		foreign = append(foreign, c)
		if inPackage && receiver != "" && stripGoTypeArgs(nodeReceiverType(c)) == receiver {
			exact = append(exact, c)
		}
	}
	if len(exact) == 1 && (importPath != "" || !cr.goDeclaresType(receiver, callerRepo)) {
		bind(exact[0], graph.OriginASTResolved, 0.85)
		return
	}
	if len(foreign) == 1 {
		bind(foreign[0], graph.OriginASTInferred, 0.7)
		return
	}
	stats.Unresolved++
}

// goDeclaresType reports whether repo declares a Go type called name.
func (cr *CrossRepoResolver) goDeclaresType(name, repo string) bool {
	for _, n := range cr.cachedFindNodesByName(name) {
		if (n.Kind == graph.KindType || n.Kind == graph.KindInterface) && n.RepoPrefix == repo && n.Language == "go" {
			return true
		}
	}
	return false
}
