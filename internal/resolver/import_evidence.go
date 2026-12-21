package resolver

import (
	"maps"
	"path"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// Import-evidence disambiguation for bare JS/TS calls.
//
// resolveFunctionCall's generic cascade is locality-driven: same-directory
// candidates win, then the first same-repo match, then (for JS/TS value
// callees) a unique repo-wide match — and any remaining ambiguity refuses.
// That cascade encodes Go package semantics, where a bare name IS visible
// from every file in the directory. The ES module system has no ambient
// directory scope: a bare call's callee is either defined in the caller's
// own file or explicitly imported. Two consequences the cascade gets wrong
// for JS/TS:
//
//   - A same-directory neighbour that defines the name (a test helper
//     shadowing a library export) captures the call even though the caller
//     never imports it — and explicitly imports the real target.
//   - Cross-directory ambiguity (the library export vs. several test-local
//     helpers of the same name) refuses, dropping every call edge to a
//     widely-used export (zustand's `createStore`: 20 refused call edges,
//     ~120 line-level false negatives).
//
// An exact symbol binding wins even if several imported files define the
// name. Without one, a unique callable in the import closure (directly or
// through re-export hops) supplies the evidence; ambiguity is not a pick.
//
// Language gate: the pick only runs for JS/TS caller files. This is a
// correctness requirement, not caution. In Go a bare call can never name a
// symbol from another package (that call is selector-shaped and resolved
// elsewhere), so letting an imported package's file outrank the caller's
// own directory would manufacture impossible edges. In Python a plain
// `import x` puts x's file in the closure without bringing `foo` into
// scope, so file-granularity closure membership is not scope evidence
// there. For the ES module system it is: every import form that binds a
// bare name (named, default, aliased) makes the target module's file the
// only place the name can come from. Go and Python resolution paths are
// bit-for-bit unchanged.
//
// Granularity: the closure is FILE-level, not the directory-level closure
// guardCrossPackageCallEdges uses. The guard's map is seeded with each
// file's own directory (so same-package calls survive the guard), which
// would make every same-dir shadow "import-reachable" and defeat point 3;
// and dir granularity cannot separate two same-named candidates living in
// one imported directory. The expansion machinery is shared, not
// duplicated: raw specifiers go through the exact resolveJSTSImportTarget
// helper resolveImport uses (relative join, tsconfig paths/baseUrl, npm
// alias, extension + index probing), so the closure is identical whether
// an import edge has already been resolved by this pass or not — the pick
// is order-independent inside the parallel worker phase.

func jsLexicalCallBinding(e *graph.Edge, target string) string {
	if e == nil || e.Kind != graph.EdgeCalls || e.Meta == nil {
		return ""
	}
	if strings.HasPrefix(target, "*.") || strings.HasPrefix(target, "import::") || strings.HasPrefix(target, "extern::") {
		return ""
	}
	b, _ := e.Meta[graph.JSLexicalBindingMeta].(string)
	return b
}

// handleJSLexicalRequire resolves a bare JS/TS call bound to an unshadowed
// static require(spec) strictly against spec (and its ES/CJS barrel re-exports)
// using O(1) point lookups without eager FindNodesByName seeding.
func (r *Resolver) handleJSLexicalRequire(e *graph.Edge, funcName, callerRepo string, stats *ResolveStats) {
	if pick, trackedNpmSpec := r.resolveJSRequireCallee(e, funcName, callerRepo); pick != nil {
		bindImportCall(e, pick, resolutionImportClosure, stats)
		clearEdgeTerminal(e)
		if trackedNpmSpec != "" {
			e.Meta[NpmImportSpecifierMeta] = trackedNpmSpec
		} else {
			delete(e.Meta, NpmImportSpecifierMeta)
		}
		return
	}
	stats.Unresolved++
}

func (r *Resolver) resolveJSRequireCallee(e *graph.Edge, funcName, callerRepo string) (*graph.Node, string) {
	spec, _ := e.Meta[graph.JSLexicalRequireSpecMeta].(string)
	callerFile := e.FilePath
	if spec == "" || callerFile == "" || !isJSTSPath(callerFile) {
		return nil, ""
	}
	lookupName, _ := e.Meta[graph.JSLexicalRequireSymbolMeta].(string)
	if lookupName == "" {
		lookupName = funcName
	}
	if lookupName == "" {
		return nil, ""
	}
	target, trackedNpmSpec := r.resolveJSRequireTarget(e, spec)
	targetFile := nodeFilePathWith(r.requireGetNode, target)
	if targetFile == "" {
		return nil, ""
	}
	env := jsRequireEnv{
		getNode:  r.requireGetNode,
		outEdges: r.callerOutEdges,
		resolveReExport: func(re *graph.Edge) (string, string) {
			return r.importedTargetOf(re), ""
		},
		eligible: func(n *graph.Node) bool {
			return n != nil && (callerRepo == "" || n.RepoPrefix == callerRepo)
		},
		fetchCandidates: func(name string) []*graph.Node {
			return withoutReExportForwarders(r.cachedFindNodesByNameInRepoForEdge(name, callerRepo, e))
		},
	}
	return resolveJSRequireFromTargetFile(env, targetFile, lookupName, trackedNpmSpec)
}

func jsBareDirMatches(file graph.FileNodeIdentity, importPath string) bool {
	if importPath == "" {
		return false
	}
	fullDir := filePathDir(file.FilePath)
	relDir := fullDir
	if file.RepoPrefix != "" {
		if relDir == file.RepoPrefix {
			relDir = ""
		} else {
			relDir = strings.TrimPrefix(relDir, file.RepoPrefix+"/")
		}
	}
	if fullDir == importPath || relDir == importPath {
		return true
	}
	if !strings.Contains(importPath, "/") {
		return lastPathComponent(fullDir) == importPath
	}
	return strings.HasSuffix(fullDir, "/"+importPath) || strings.HasSuffix(relDir, "/"+importPath)
}

func (r *Resolver) resolveJSRequireTarget(e *graph.Edge, spec string) (string, string) {
	if target := r.resolveJSTSSpecTarget(e, spec); target != "" {
		return target, ""
	}
	callerFile := e.FilePath
	rewritten, _ := rewriteNpmAliasImport(r.npmAlias, callerFile, spec)
	for _, imp := range r.callerOutEdges(callerFile) {
		if imp == nil || imp.Kind != graph.EdgeImports {
			continue
		}
		marked, _ := imp.Meta[NpmImportSpecifierMeta].(string)
		if marked == "" {
			continue
		}
		mod, _ := splitImportSpecSymbol(marked)
		if marked != spec && marked != rewritten && mod != spec && mod != rewritten {
			continue
		}
		if target := r.importedTargetOf(imp); target != "" {
			return target, mod
		}
	}
	// Node always loads a core module for a bare specifier, never a
	// same-named local directory.
	if !isJSTSBareSpecifier(callerFile, rewritten) || isNodeCoreModule(rewritten) ||
		declaresExternalNpmDep(r.npmDep, callerFile, spec) ||
		declaresExternalNpmDep(r.npmDep, callerFile, rewritten) {
		return "", ""
	}
	return r.resolveJSBareDirTarget(e, callerFile, rewritten), ""
}

// resolveJSBareDirTarget mirrors resolveImport's same-repo bare JS/TS
// directory entry-point lookup (for pnpm workspace members and local package
// directories reached via `require('pkg')`), while requiring multi-segment
// specifiers to match the full directory suffix rather than just the basename.
func (r *Resolver) resolveJSBareDirTarget(e *graph.Edge, callerFile, importPath string) string {
	callerRepo := r.callerRepoPrefix(e)
	callerLanguage := ""
	if source := r.requireGetNode(callerFile); source != nil {
		callerLanguage = source.Language
	}
	collectAll := r.workspaceMembers != nil
	const (
		fallback = iota
		suffixMatch
		exactMatch
	)
	var sameRepo graph.FileNodeIdentity
	var sameRepoFound bool
	var sameRepoQuality int
	var sameRepoAll []graph.FileNodeIdentity
	consider := func(file graph.FileNodeIdentity) {
		if !isJSTSDirEntryPoint(file.FilePath) || !jsBareDirMatches(file, importPath) {
			return
		}
		if callerRepo != "" && file.RepoPrefix != callerRepo {
			return
		}
		fullDir := filePathDir(file.FilePath)
		dir := fullDir
		if file.RepoPrefix != "" {
			if dir == file.RepoPrefix {
				dir = ""
			} else {
				dir = strings.TrimPrefix(dir, file.RepoPrefix+"/")
			}
		}
		quality := fallback
		if callerLanguage != "" && dir != "" && file.Language == callerLanguage {
			switch {
			case dir == importPath || fullDir == importPath:
				quality = exactMatch
			case strings.HasSuffix(dir, "/"+importPath) || strings.HasSuffix(fullDir, "/"+importPath):
				quality = suffixMatch
			}
		}
		if quality < sameRepoQuality {
			return
		}
		if quality > sameRepoQuality {
			sameRepoFound = false
			sameRepoAll = nil
			sameRepoQuality = quality
		}
		if !sameRepoFound {
			sameRepo, sameRepoFound = file, true
		}
		if collectAll {
			sameRepoAll = append(sameRepoAll, file)
		}
	}
	stop := func() bool {
		return !collectAll && sameRepoQuality == exactMatch
	}
	if r.ensurePendingDirIndex() {
		for _, file := range r.dirIndex[importPath] {
			consider(file)
			if stop() {
				break
			}
		}
		if !stop() {
			for _, file := range r.lastDirIndex[lastPathComponent(importPath)] {
				consider(file)
				if stop() {
					break
				}
			}
		}
	} else {
		for file := range graph.FileNodeIdentitiesSeq(r.graph, nil) {
			dir := filePathDir(file.FilePath)
			if strings.HasSuffix(dir, lastPathComponent(importPath)) || dir == importPath {
				consider(file)
				if stop() {
					break
				}
			}
		}
	}
	if !sameRepoFound {
		return ""
	}
	if workspaceFile, ok := r.preferSameWorkspaceFile(callerFile, sameRepoAll); ok {
		sameRepo = workspaceFile
	}
	return sameRepo.ID
}

func jsFileExportsNamed(getNode func(string) *graph.Node, filePath, exportName, localName string) bool {
	if filePath == "" || exportName == "" || localName == "" {
		return false
	}
	f := getNode(filePath)
	if f == nil {
		return false
	}
	locals, _ := f.Meta[graph.JSLocalExportsMeta].(string)
	return graph.JSBinding(locals, exportName) == localName
}

func isJSNamedExportNode(getNode func(string) *graph.Node, filePath, exportName string, n *graph.Node) bool {
	if n == nil {
		return false
	}
	if n.Meta["js_named_export"] == true {
		return true
	}
	return jsFileExportsNamed(getNode, filePath, exportName, n.Name)
}

func directExportedLeaf(getNode func(string) *graph.Node, filePath, exportName string) *graph.Node {
	if filePath == "" || exportName == "" {
		return nil
	}
	if file := getNode(filePath); file != nil {
		locals, _ := file.Meta[graph.JSLocalExportsMeta].(string)
		if local := graph.JSBinding(locals, exportName); local != "" {
			if n := getNode(graph.JSExportID(file, local)); n != nil &&
				importableValueKind(n.Kind) &&
				!graph.IsReExportNode(n) &&
				n.Meta["js_cjs_reexport_binding"] != true {
				return n
			}
		}
	}
	// Fallback for hand-constructed fixtures without JSLocalExportsMeta.
	if n := getNode(filePath + "::" + exportName); n != nil &&
		isImportableCallee(n, exportName) &&
		!graph.IsReExportNode(n) &&
		n.Meta["js_cjs_reexport_binding"] != true &&
		n.Meta["js_named_export"] == true {
		return n
	}
	return nil
}

// --- Shared Steps 1-5 require() + ES/CJS barrel resolution -----------------

type jsRequireEnv struct {
	getNode         func(id string) *graph.Node
	outEdges        func(nodeID string) []*graph.Edge
	resolveReExport func(e *graph.Edge) (target string, trackedNpmSpec string)
	eligible        func(n *graph.Node) bool
	fetchCandidates func(name string) []*graph.Node
}

type reExportTier uint8

const (
	tierNone reExportTier = iota
	tierBinding
	tierFallback
	tierExact
)

type reExportVisitKey struct {
	file string
	name string
}

type reExportMemoEntry struct {
	pick           *graph.Node
	trackedNpmSpec string
	tier           reExportTier
	ambiguous      bool
	hasReExports   bool
}

type reExportWalkState struct {
	inStack map[reExportVisitKey]bool
	memo    map[reExportVisitKey]reExportMemoEntry
	visits  int
}

type reExportResult struct {
	pick           *graph.Node
	trackedNpmSpec string
	tier           reExportTier
	ambiguous      bool
	hasReExports   bool
	cycleHit       bool
	depthTruncated bool
}

func reExportAlias(e *graph.Edge) string {
	if e == nil {
		return ""
	}
	if e.Alias != "" {
		return e.Alias
	}
	if e.Meta != nil {
		if alias, _ := e.Meta["import_alias"].(string); alias != "" {
			return alias
		}
	}
	return ""
}

func reExportOriginal(e *graph.Edge) string {
	if e == nil {
		return ""
	}
	if e.Meta != nil {
		if orig, _ := e.Meta["reexport_original"].(string); orig != "" {
			return orig
		}
	}
	to := e.To
	if graph.IsUnresolvedTarget(to) {
		if payload, ok := strings.CutPrefix(graph.UnresolvedName(to), "import::"); ok {
			_, orig := splitImportSpecSymbol(payload)
			return orig
		}
		return ""
	}
	if strings.HasPrefix(to, "external::") {
		_, orig := splitImportSpecSymbol(strings.TrimPrefix(to, "external::"))
		return orig
	}
	if strings.HasPrefix(to, "dep::") || graph.IsStdlibStub(to) {
		return ""
	}
	_, sym := splitImportSpecSymbol(to)
	return sym
}

func reExportBindings(e *graph.Edge) map[string]any {
	if e == nil || e.Meta == nil {
		return nil
	}
	b, _ := e.Meta["reexport_bindings"].(map[string]any)
	return b
}

func isReExportWildcardFlag(e *graph.Edge) bool {
	if e == nil || e.Meta == nil {
		return false
	}
	v, _ := e.Meta["reexport_wildcard"].(bool)
	return v
}

func isNamespaceReExport(e *graph.Edge) bool {
	if e == nil {
		return false
	}
	if e.Meta != nil {
		if ns, _ := e.Meta["reexport_namespace"].(bool); ns {
			return true
		}
	}
	if len(reExportBindings(e)) > 0 {
		return false
	}
	return reExportOriginal(e) == "" && reExportAlias(e) != ""
}

func nodeFilePathWith(getNode func(string) *graph.Node, id string) string {
	if id == "" {
		return ""
	}
	n := getNode(id)
	if n == nil {
		return ""
	}
	if n.FilePath != "" {
		return n.FilePath
	}
	if n.Kind == graph.KindFile {
		return n.ID
	}
	return ""
}

func resolveJSRequireFromTargetFile(env jsRequireEnv, targetFile, lookupName, initialTrackedNpmSpec string) (*graph.Node, string) {
	if targetFile == "" || lookupName == "" {
		return nil, ""
	}
	// Step 1: Direct ES named export fast path (depth == 0).
	if n := directExportedLeaf(env.getNode, targetFile, lookupName); n != nil && env.eligible(n) {
		return n, initialTrackedNpmSpec
	}

	// Step 2: Unified precedence-aware ES/CJS barrel walk.
	res := pickDirectReExportCandidate(env, targetFile, lookupName, 0, &reExportWalkState{})

	// Step 3: Accept unambiguous hit (tierExact beats dead truncated branches).
	if res.ambiguous {
		return nil, ""
	}
	if res.pick != nil && (res.tier == tierExact || !res.depthTruncated) {
		spec := res.trackedNpmSpec
		if spec == "" {
			spec = initialTrackedNpmSpec
		}
		return res.pick, spec
	}

	// Step 4: Zero-alloc leaf fast path when targetFile has no re-exports.
	if !res.hasReExports {
		if n := env.getNode(targetFile + "::" + lookupName); n != nil &&
			isImportableCallee(n, lookupName) &&
			!graph.IsReExportNode(n) &&
			!jsFileOnlyDefaultExport(env.getNode, targetFile, n.Name) &&
			env.eligible(n) {
			return n, initialTrackedNpmSpec
		}
		return nil, ""
	}

	// Step 5: Depth/visit-truncated fallback only (0% of normal graphs).
	if res.depthTruncated && env.fetchCandidates != nil {
		files, npmSpecByFile := requireClosureFiles(env, targetFile, lookupName)
		candidates := env.fetchCandidates(lookupName)
		if pick := pickRequireClosureCandidate(env.getNode, files, lookupName, candidates); pick != nil {
			spec := npmSpecByFile[pick.FilePath]
			if spec == "" {
				spec = initialTrackedNpmSpec
			}
			return pick, spec
		}
		if res.pick != nil {
			spec := res.trackedNpmSpec
			if spec == "" {
				spec = initialTrackedNpmSpec
			}
			return res.pick, spec
		}
	}
	return nil, ""
}

func pickDirectReExportCandidate(env jsRequireEnv, file, exportedName string, depth int, state *reExportWalkState) reExportResult {
	if file == "" || exportedName == "" {
		return reExportResult{}
	}
	if depth > 8 || state.visits >= 256 {
		return reExportResult{depthTruncated: true}
	}

	fileOut := env.outEdges(file)
	hasFileReExports := false
	for _, e := range fileOut {
		if e != nil && e.Kind == graph.EdgeReExports && !isNamespaceReExport(e) && e.Meta["type_only"] != true {
			hasFileReExports = true
			break
		}
	}
	fwd := env.getNode(file + "::" + exportedName)
	hasFwd := fwd != nil && graph.IsReExportNode(fwd)
	hasReExports := hasFileReExports || hasFwd
	if depth == 0 && !hasReExports {
		return reExportResult{}
	}

	key := reExportVisitKey{file: file, name: exportedName}
	if state.inStack[key] {
		return reExportResult{hasReExports: hasReExports, cycleHit: true}
	}
	if state.memo != nil {
		if entry, ok := state.memo[key]; ok {
			return reExportResult{
				pick:           entry.pick,
				trackedNpmSpec: entry.trackedNpmSpec,
				tier:           entry.tier,
				ambiguous:      entry.ambiguous,
				hasReExports:   entry.hasReExports,
			}
		}
	}
	if state.inStack == nil {
		state.inStack = make(map[reExportVisitKey]bool)
	}
	state.inStack[key] = true
	defer delete(state.inStack, key)
	state.visits++

	finish := func(res reExportResult) reExportResult {
		res.hasReExports = res.hasReExports || hasReExports
		if !res.cycleHit && !res.depthTruncated {
			if state.memo == nil {
				state.memo = make(map[reExportVisitKey]reExportMemoEntry)
			}
			state.memo[key] = reExportMemoEntry{
				pick:           res.pick,
				trackedNpmSpec: res.trackedNpmSpec,
				tier:           res.tier,
				ambiguous:      res.ambiguous,
				hasReExports:   res.hasReExports,
			}
		}
		return res
	}

	// Direct exported leaf at depth > 0.
	if depth > 0 {
		if n := directExportedLeaf(env.getNode, file, exportedName); n != nil && env.eligible(n) {
			return finish(reExportResult{pick: n, tier: tierExact})
		}
	}

	innerSpec := func(childSpec, hopSpec string) string {
		if childSpec != "" {
			return childSpec
		}
		return hopSpec
	}

	type bucket struct {
		pick      *graph.Node
		npmSpec   string
		ambiguous bool
	}
	mergeBucket := func(b *bucket, cand *graph.Node, spec string, amb bool) {
		if amb {
			b.pick = nil
			b.npmSpec = ""
			b.ambiguous = true
			return
		}
		if cand == nil || b.ambiguous {
			return
		}
		if b.pick == nil {
			b.pick = cand
			b.npmSpec = spec
			return
		}
		if b.pick.ID == cand.ID {
			if spec != "" && (b.npmSpec == "" || spec < b.npmSpec) {
				b.npmSpec = spec
			}
			return
		}
		b.pick = nil
		b.npmSpec = ""
		b.ambiguous = true
	}

	// Phase 1: Explicit named EdgeReExports + minted ES reexport node.
	var phase1 bucket
	var phase1Cycle, phase1Truncated bool

	handlePhase1Target := func(target, hopNpmSpec, orig string) {
		if target == "" {
			return
		}
		n := env.getNode(target)
		if n == nil {
			return
		}
		if n.Kind == graph.KindFile {
			sub := pickDirectReExportCandidate(env, n.ID, orig, depth+1, state)
			if sub.cycleHit {
				phase1Cycle = true
			}
			if sub.depthTruncated {
				phase1Truncated = true
			}
			if sub.ambiguous {
				mergeBucket(&phase1, nil, "", true)
			} else if sub.pick != nil {
				mergeBucket(&phase1, sub.pick, innerSpec(sub.trackedNpmSpec, hopNpmSpec), false)
			}
			return
		}
		if graph.IsReExportNode(n) {
			sub := pickDirectReExportCandidate(env, n.FilePath, n.Name, depth+1, state)
			if sub.cycleHit {
				phase1Cycle = true
			}
			if sub.depthTruncated {
				phase1Truncated = true
			}
			if sub.ambiguous {
				mergeBucket(&phase1, nil, "", true)
			} else if sub.pick != nil {
				mergeBucket(&phase1, sub.pick, innerSpec(sub.trackedNpmSpec, hopNpmSpec), false)
			}
			return
		}
		if n.Meta["js_cjs_reexport_binding"] == true {
			sub := pickDirectReExportCandidate(env, n.FilePath, orig, depth+1, state)
			if sub.cycleHit {
				phase1Cycle = true
			}
			if sub.depthTruncated {
				phase1Truncated = true
			}
			if sub.ambiguous {
				mergeBucket(&phase1, nil, "", true)
			} else if sub.pick != nil {
				mergeBucket(&phase1, sub.pick, innerSpec(sub.trackedNpmSpec, hopNpmSpec), false)
			} else if !sub.cycleHit && !sub.depthTruncated && isImportableCallee(n, n.Name) && env.eligible(n) {
				mergeBucket(&phase1, n, hopNpmSpec, false)
			}
			return
		}
		if isImportableCallee(n, n.Name) && env.eligible(n) {
			mergeBucket(&phase1, n, hopNpmSpec, false)
		}
	}

	if hasFwd {
		for _, e := range env.outEdges(fwd.ID) {
			if e == nil || e.Kind != graph.EdgeReExports || isNamespaceReExport(e) || e.Meta["type_only"] == true {
				continue
			}
			orig := reExportOriginal(e)
			if orig == "" {
				orig, _ = fwd.Meta["reexport_original"].(string)
			}
			if orig == "" {
				orig = exportedName
			}
			target, hopNpmSpec := env.resolveReExport(e)
			handlePhase1Target(target, hopNpmSpec, orig)
		}
	}

	for _, e := range fileOut {
		if e == nil || e.Kind != graph.EdgeReExports || isNamespaceReExport(e) || e.Meta["type_only"] == true {
			continue
		}
		if raw, _ := e.Meta[graph.ImportBindingsMeta].(string); raw != "" {
			if orig := graph.JSBinding(raw, exportedName); orig != "" {
				target, hopNpmSpec := env.resolveReExport(e)
				handlePhase1Target(target, hopNpmSpec, orig)
			}
			continue
		}
		if bindings := reExportBindings(e); len(bindings) > 0 {
			if orig, ok := bindings[exportedName].(string); ok && orig != "" {
				target, hopNpmSpec := env.resolveReExport(e)
				handlePhase1Target(target, hopNpmSpec, orig)
			}
			continue
		}
		orig := reExportOriginal(e)
		if orig == "" {
			continue
		}
		pub := reExportAlias(e)
		if pub == "" {
			pub = orig
		}
		if pub != exportedName {
			continue
		}
		target, hopNpmSpec := env.resolveReExport(e)
		handlePhase1Target(target, hopNpmSpec, orig)
	}

	if phase1.ambiguous {
		return finish(reExportResult{
			tier:           tierExact,
			ambiguous:      true,
			cycleHit:       phase1Cycle,
			depthTruncated: phase1Truncated,
		})
	}
	if phase1.pick != nil {
		return finish(reExportResult{
			pick:           phase1.pick,
			trackedNpmSpec: phase1.npmSpec,
			tier:           tierExact,
			cycleHit:       phase1Cycle,
			depthTruncated: phase1Truncated,
		})
	}

	// Phase 2: Wildcard EdgeReExports on file.
	var exactB, fallbackB, bindingB bucket
	anyCycle := phase1Cycle
	anyTruncated := phase1Truncated
	for _, e := range fileOut {
		if e == nil || e.Kind != graph.EdgeReExports || isNamespaceReExport(e) || e.Meta["type_only"] == true {
			continue
		}
		isWildcard := false
		if raw, _ := e.Meta[graph.ImportBindingsMeta].(string); raw != "" {
			isWildcard = e.Meta[graph.StarReExportMeta] == true || isReExportWildcardFlag(e)
		} else if bindings := reExportBindings(e); len(bindings) > 0 {
			isWildcard = e.Meta[graph.StarReExportMeta] == true || isReExportWildcardFlag(e)
		} else {
			isWildcard = e.Meta[graph.StarReExportMeta] == true || (reExportOriginal(e) == "" && reExportAlias(e) == "")
		}
		if !isWildcard {
			continue
		}
		target, hopNpmSpec := env.resolveReExport(e)
		targetFile := nodeFilePathWith(env.getNode, target)
		if targetFile == "" {
			continue
		}
		sub := pickDirectReExportCandidate(env, targetFile, exportedName, depth+1, state)
		if sub.cycleHit {
			anyCycle = true
		}
		if sub.depthTruncated {
			anyTruncated = true
		}
		spec := innerSpec(sub.trackedNpmSpec, hopNpmSpec)
		switch {
		case sub.ambiguous:
			switch sub.tier {
			case tierFallback:
				mergeBucket(&fallbackB, nil, "", true)
			case tierBinding:
				mergeBucket(&bindingB, nil, "", true)
			default:
				mergeBucket(&exactB, nil, "", true)
			}
		case sub.pick != nil:
			switch sub.tier {
			case tierExact:
				mergeBucket(&exactB, sub.pick, spec, false)
			case tierFallback:
				mergeBucket(&fallbackB, sub.pick, spec, false)
			case tierBinding:
				mergeBucket(&bindingB, sub.pick, spec, false)
			}
		}
	}

	if exactB.ambiguous {
		return finish(reExportResult{
			tier:           tierExact,
			ambiguous:      true,
			cycleHit:       anyCycle,
			depthTruncated: anyTruncated,
		})
	}
	if exactB.pick != nil {
		return finish(reExportResult{
			pick:           exactB.pick,
			trackedNpmSpec: exactB.npmSpec,
			tier:           tierExact,
			cycleHit:       anyCycle,
			depthTruncated: anyTruncated,
		})
	}

	// Unmarked leaf fallback (both depth == 0 when hasReExports and depth > 0).
	if n := env.getNode(file + "::" + exportedName); n != nil &&
		isImportableCallee(n, exportedName) &&
		!graph.IsReExportNode(n) &&
		env.eligible(n) {
		if n.Meta["js_cjs_reexport_binding"] == true {
			if !anyCycle && !anyTruncated {
				mergeBucket(&bindingB, n, "", false)
			}
		} else if !isJSNamedExportNode(env.getNode, file, exportedName, n) && !jsFileOnlyDefaultExport(env.getNode, file, n.Name) {
			mergeBucket(&fallbackB, n, "", false)
		}
	}

	if fallbackB.ambiguous {
		return finish(reExportResult{
			tier:           tierFallback,
			ambiguous:      true,
			cycleHit:       anyCycle,
			depthTruncated: anyTruncated,
		})
	}
	if fallbackB.pick != nil {
		return finish(reExportResult{
			pick:           fallbackB.pick,
			trackedNpmSpec: fallbackB.npmSpec,
			tier:           tierFallback,
			cycleHit:       anyCycle,
			depthTruncated: anyTruncated,
		})
	}
	if bindingB.ambiguous {
		return finish(reExportResult{
			tier:           tierBinding,
			ambiguous:      true,
			cycleHit:       anyCycle,
			depthTruncated: anyTruncated,
		})
	}
	if bindingB.pick != nil {
		return finish(reExportResult{
			pick:           bindingB.pick,
			trackedNpmSpec: bindingB.npmSpec,
			tier:           tierBinding,
			cycleHit:       anyCycle,
			depthTruncated: anyTruncated,
		})
	}
	return finish(reExportResult{
		cycleHit:       anyCycle,
		depthTruncated: anyTruncated,
	})
}

func requireClosureFiles(env jsRequireEnv, targetFile, lookupName string) (map[string]struct{}, map[string]string) {
	files := map[string]struct{}{targetFile: {}}
	npmSpecByFile := make(map[string]string)
	pending := []string{targetFile}
	for len(pending) > 0 {
		f := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		parentSpec := npmSpecByFile[f]
		for _, e := range env.outEdges(f) {
			if e == nil || e.Kind != graph.EdgeReExports || isNamespaceReExport(e) || e.Meta["type_only"] == true {
				continue
			}
			if raw, _ := e.Meta[graph.ImportBindingsMeta].(string); raw != "" {
				if graph.JSBinding(raw, lookupName) == "" && e.Meta[graph.StarReExportMeta] != true && !isReExportWildcardFlag(e) {
					continue
				}
			} else if bindings := reExportBindings(e); len(bindings) > 0 {
				_, hasNamed := bindings[lookupName].(string)
				if !hasNamed && e.Meta[graph.StarReExportMeta] != true && !isReExportWildcardFlag(e) {
					continue
				}
			} else if orig := reExportOriginal(e); orig != "" {
				pub := reExportAlias(e)
				if pub == "" {
					pub = orig
				}
				if pub != lookupName {
					continue
				}
			}
			target, hopNpmSpec := env.resolveReExport(e)
			nextFile := nodeFilePathWith(env.getNode, target)
			if nextFile == "" {
				continue
			}
			nextSpec := hopNpmSpec
			if nextSpec == "" {
				nextSpec = parentSpec
			}
			if _, seen := files[nextFile]; !seen {
				files[nextFile] = struct{}{}
				if nextSpec != "" {
					npmSpecByFile[nextFile] = nextSpec
				}
				pending = append(pending, nextFile)
			} else if nextSpec != "" {
				if cur := npmSpecByFile[nextFile]; cur == "" || nextSpec < cur {
					npmSpecByFile[nextFile] = nextSpec
				}
			}
		}
	}
	return files, npmSpecByFile
}

func jsFileOnlyDefaultExport(getNode func(string) *graph.Node, filePath, localName string) bool {
	if filePath == "" || localName == "" {
		return false
	}
	f := getNode(filePath)
	if f == nil {
		return false
	}
	def, _ := f.Meta[graph.DefaultExportMeta].(string)
	return def == localName
}

// pickRequireClosureCandidate prefers a unique directly named export across
// the required barrel closure, falling back to any unique importable symbol
// (preferring canonical symbols over 2-step CJS re-export bindings) only when
// the closure has no directly named export (e.g. pure CJS modules).
// An ES module's default-only export (`export default function f()`) is never
// a named property on `require()` and is excluded from the CJS fallback.
func pickRequireClosureCandidate(getNode func(string) *graph.Node, files map[string]struct{}, funcName string, candidates []*graph.Node) *graph.Node {
	if len(files) == 0 {
		return nil
	}
	var exported *graph.Node
	for _, c := range candidates {
		if graph.IsReExportNode(c) || c.Meta["js_cjs_reexport_binding"] == true || !isImportableCallee(c, funcName) {
			continue
		}
		if _, ok := files[c.FilePath]; !ok {
			continue
		}
		if !isJSNamedExportNode(getNode, c.FilePath, funcName, c) {
			continue
		}
		if exported != nil && exported.ID != c.ID {
			return nil
		}
		exported = c
	}
	if exported != nil {
		return exported
	}
	var canonical, binding *graph.Node
	canonicalAmbig, bindingAmbig := false, false
	for _, c := range candidates {
		if graph.IsReExportNode(c) || !isImportableCallee(c, funcName) {
			continue
		}
		if _, ok := files[c.FilePath]; !ok {
			continue
		}
		if jsFileOnlyDefaultExport(getNode, c.FilePath, c.Name) {
			continue
		}
		if c.Meta["js_cjs_reexport_binding"] == true {
			if binding != nil && binding.ID != c.ID {
				bindingAmbig = true
			} else {
				binding = c
			}
			continue
		}
		if canonical != nil && canonical.ID != c.ID {
			canonicalAmbig = true
		} else {
			canonical = c
		}
	}
	if canonicalAmbig {
		return nil
	}
	if canonical != nil {
		return canonical
	}
	if bindingAmbig {
		return nil
	}
	return binding
}

type jsRequireTarget struct {
	target         string
	trackedNpmSpec string
}

func (cr *CrossRepoResolver) requireGetNode(id string) *graph.Node {
	if id == "" {
		return nil
	}
	if cr.nodeByID != nil {
		if n, ok := cr.nodeByID[id]; ok && n != nil {
			return n
		}
	}
	cr.requireCacheMu.RLock()
	n, ok := cr.requireNodeByID[id]
	cr.requireCacheMu.RUnlock()
	if ok {
		return n
	}
	loaded := cr.graph.GetNode(id)
	cr.requireCacheMu.Lock()
	if cr.requireNodeByID == nil {
		cr.requireNodeByID = make(map[string]*graph.Node)
	}
	if existing, exists := cr.requireNodeByID[id]; exists {
		loaded = existing
	} else {
		cr.requireNodeByID[id] = loaded
	}
	cr.requireCacheMu.Unlock()
	return loaded
}

func (cr *CrossRepoResolver) jsRequireEnvWith(callerRepo, callerWS string, getNode func(string) *graph.Node) jsRequireEnv {
	return cr.jsRequireEnvMemo(callerRepo, callerWS, nil, getNode)
}

func (cr *CrossRepoResolver) jsRequireEnvMemo(callerRepo, callerWS string, memo *npmImportMemo, getNode func(string) *graph.Node) jsRequireEnv {
	return jsRequireEnv{
		getNode:  getNode,
		outEdges: cr.cachedOutEdges,
		resolveReExport: func(re *graph.Edge) (string, string) {
			return cr.importedTargetOfMemo(re, memo, getNode)
		},
		eligible: func(n *graph.Node) bool {
			return n != nil && (!isCrossRepoHop(callerRepo, n.RepoPrefix) || cr.crossWorkspaceEligible(callerWS, candidateWorkspaceID(n), ""))
		},
		fetchCandidates: func(name string) []*graph.Node {
			raw := withoutReExportForwarders(cr.cachedFindNodesByName(name))
			out := make([]*graph.Node, 0, len(raw))
			for _, c := range raw {
				if isCrossRepoHop(callerRepo, c.RepoPrefix) && !cr.crossWorkspaceEligible(callerWS, candidateWorkspaceID(c), "") {
					continue
				}
				out = append(out, c)
			}
			return out
		},
	}
}

func (cr *CrossRepoResolver) resolveJSRequireCall(e *graph.Edge, funcName string, stats *CrossRepoStats) {
	spec, _ := e.Meta[graph.JSLexicalRequireSpecMeta].(string)
	callerFile := e.FilePath
	if spec == "" || callerFile == "" || !isJSTSPath(callerFile) {
		stats.Unresolved++
		return
	}
	lookupName, _ := e.Meta[graph.JSLexicalRequireSymbolMeta].(string)
	if lookupName == "" {
		lookupName = funcName
	}
	if lookupName == "" {
		stats.Unresolved++
		return
	}
	callerRepo := cr.callerRepoPrefix(e)
	callerWS := cr.callerWorkspaceID(e)
	resolved := cr.resolveJSRequireTargetWith(e, callerFile, callerRepo, callerWS, spec, cr.requireGetNode)
	targetFile := nodeFilePathWith(cr.requireGetNode, resolved.target)
	if targetFile == "" {
		stats.Unresolved++
		return
	}
	env := cr.jsRequireEnvWith(callerRepo, callerWS, cr.requireGetNode)
	pick, npmSpec := resolveJSRequireFromTargetFile(env, targetFile, lookupName, resolved.trackedNpmSpec)
	if pick == nil {
		stats.Unresolved++
		return
	}
	e.To = pick.ID
	e.Origin = graph.OriginASTResolved
	e.Confidence = 0.9
	if e.Meta == nil {
		e.Meta = map[string]any{}
	} else {
		e.Meta = maps.Clone(e.Meta)
	}
	clearEdgeTerminal(e)
	e.Meta["resolution"] = "import_closure"
	if npmSpec != "" {
		e.Meta[NpmImportSpecifierMeta] = npmSpec
	} else {
		delete(e.Meta, NpmImportSpecifierMeta)
	}
	stats.Resolved++
	if isCrossRepoHop(callerRepo, pick.RepoPrefix) {
		e.CrossRepo = true
		stats.CrossRepoEdges++
		stats.ByRepo[pick.RepoPrefix]++
	}
}

func (cr *CrossRepoResolver) cachedOutEdges(file string) []*graph.Edge {
	cr.requireCacheMu.RLock()
	edges, ok := cr.outEdgesByFile[file]
	cr.requireCacheMu.RUnlock()
	if ok {
		return edges
	}
	loaded := cr.graph.GetOutEdges(file)
	cr.requireCacheMu.Lock()
	if edges, ok = cr.outEdgesByFile[file]; !ok {
		if cr.outEdgesByFile == nil {
			cr.outEdgesByFile = make(map[string][]*graph.Edge)
		}
		cr.outEdgesByFile[file] = loaded
		edges = loaded
	}
	cr.requireCacheMu.Unlock()
	return edges
}

func (cr *CrossRepoResolver) resolveJSRequireTargetWith(e *graph.Edge, callerFile, callerRepo, callerWS, spec string, getNode func(string) *graph.Node) jsRequireTarget {
	return cr.resolveJSRequireTargetMemo(e, callerFile, callerRepo, callerWS, spec, nil, getNode)
}

func (cr *CrossRepoResolver) resolveJSRequireTargetMemo(e *graph.Edge, callerFile, callerRepo, callerWS, spec string, memo *npmImportMemo, getNode func(string) *graph.Node) jsRequireTarget {
	cacheKey := "req\x00" + callerFile + "\x00" + spec
	cr.requireCacheMu.RLock()
	cached, ok := cr.requireTargetCache[cacheKey]
	cr.requireCacheMu.RUnlock()
	if ok {
		return cached
	}
	target := cr.resolveJSRequireTargetUncached(e, callerFile, callerRepo, callerWS, spec, memo, getNode)
	cr.requireCacheMu.Lock()
	if cr.requireTargetCache == nil {
		cr.requireTargetCache = make(map[string]jsRequireTarget)
	}
	cr.requireTargetCache[cacheKey] = target
	cr.requireCacheMu.Unlock()
	return target
}

func (cr *CrossRepoResolver) resolveJSRequireTargetUncached(e *graph.Edge, callerFile, callerRepo, callerWS, spec string, memo *npmImportMemo, getNode func(string) *graph.Node) jsRequireTarget {
	if to := resolveJSTSImportTarget(getNode, cr.pathAlias, callerFile, spec); to != "" {
		return jsRequireTarget{target: to}
	}
	rewritten, npmAliased := rewriteNpmAliasImport(cr.npmAlias, callerFile, spec)
	if npmAliased {
		if to := resolveJSTSImportTarget(getNode, cr.pathAlias, callerFile, rewritten); to != "" {
			return jsRequireTarget{target: to}
		}
	}
	if cr.npmPackages != nil && cr.eligibleTrackedNpmImport(e, spec) {
		if node := cr.trackedNpmImportWith(callerRepo, callerWS, spec, memo, getNode); node != nil {
			return jsRequireTarget{target: node.ID, trackedNpmSpec: spec}
		}
		return jsRequireTarget{}
	}
	for _, imp := range cr.cachedOutEdges(callerFile) {
		if imp == nil || imp.Kind != graph.EdgeImports {
			continue
		}
		marked, _ := imp.Meta[NpmImportSpecifierMeta].(string)
		if marked == "" {
			continue
		}
		mod, _ := splitImportSpecSymbol(marked)
		if marked != spec && marked != rewritten && mod != spec && mod != rewritten {
			continue
		}
		if to, _ := cr.importedTargetOfMemo(imp, memo, getNode); to != "" {
			trackedSpec := ""
			if cr.eligibleTrackedNpmImport(e, mod) {
				trackedSpec = mod
			}
			return jsRequireTarget{target: to, trackedNpmSpec: trackedSpec}
		}
	}
	return cr.resolveJSBareOrTrackedNpmTargetMemo(e, callerFile, callerRepo, callerWS, spec, memo, getNode)
}

func (cr *CrossRepoResolver) resolveJSBareOrTrackedNpmTargetMemo(e *graph.Edge, callerFile, callerRepo, callerWS, mod string, memo *npmImportMemo, getNode func(string) *graph.Node) jsRequireTarget {
	cacheKey := "bare\x00" + callerFile + "\x00" + mod
	cr.requireCacheMu.RLock()
	cached, ok := cr.requireTargetCache[cacheKey]
	cr.requireCacheMu.RUnlock()
	if ok {
		return cached
	}
	result := cr.resolveJSBareOrTrackedNpmTargetUncached(e, callerFile, callerRepo, callerWS, mod, memo, getNode)
	cr.requireCacheMu.Lock()
	if cr.requireTargetCache == nil {
		cr.requireTargetCache = make(map[string]jsRequireTarget)
	}
	cr.requireTargetCache[cacheKey] = result
	cr.requireCacheMu.Unlock()
	return result
}

func (cr *CrossRepoResolver) resolveJSBareOrTrackedNpmTargetUncached(e *graph.Edge, callerFile, callerRepo, callerWS, mod string, memo *npmImportMemo, getNode func(string) *graph.Node) jsRequireTarget {
	if cr.npmPackages != nil && cr.eligibleTrackedNpmImport(e, mod) {
		if node := cr.trackedNpmImportWith(callerRepo, callerWS, mod, memo, getNode); node != nil {
			return jsRequireTarget{target: node.ID, trackedNpmSpec: mod}
		}
	}
	rewritten, _ := rewriteNpmAliasImport(cr.npmAlias, callerFile, mod)
	// Node always loads a core module for a bare specifier, never a
	// same-named local directory.
	if !isJSTSBareSpecifier(callerFile, rewritten) || isNodeCoreModule(rewritten) ||
		declaresExternalNpmDep(cr.npmDep, callerFile, mod) ||
		declaresExternalNpmDep(cr.npmDep, callerFile, rewritten) {
		return jsRequireTarget{}
	}
	if cr.dirIndex == nil {
		cr.buildDirIndexes()
	}
	collectAll := cr.workspaceMembers != nil
	var sameRepo graph.FileNodeIdentity
	var sameRepoFound bool
	var sameRepoAll, crossRepoAll []graph.FileNodeIdentity
	consider := func(file graph.FileNodeIdentity) {
		if !isJSTSDirEntryPoint(file.FilePath) {
			return
		}
		if file.RepoPrefix == callerRepo {
			if !jsBareDirMatches(file, rewritten) {
				return
			}
			if !sameRepoFound {
				sameRepo, sameRepoFound = file, true
			}
			if collectAll {
				sameRepoAll = append(sameRepoAll, file)
			}
			return
		}
		if dirMatchesImport(filePathDir(file.FilePath), rewritten) {
			crossRepoAll = append(crossRepoAll, file)
		}
	}
	stop := func() bool { return sameRepoFound && !collectAll }
	for _, file := range cr.dirIndex[rewritten] {
		consider(file)
		if stop() {
			break
		}
	}
	if !sameRepoFound || collectAll {
		for _, file := range cr.lastDirIndex[lastPathComponent(rewritten)] {
			consider(file)
			if stop() {
				break
			}
		}
	}
	if sameRepoFound {
		if workspaceFile, ok := cr.preferSameWorkspaceFile(callerFile, sameRepoAll); ok {
			sameRepo = workspaceFile
		}
		return jsRequireTarget{target: sameRepo.ID}
	}
	if picked, ok := cr.pickImportCandidate(callerWS, rewritten, crossRepoAll); ok {
		return jsRequireTarget{target: picked.ID}
	}
	return jsRequireTarget{}
}

func (cr *CrossRepoResolver) importedTargetOfMemo(e *graph.Edge, memo *npmImportMemo, getNode func(string) *graph.Node) (string, string) {
	to := e.To
	if to == "" {
		return "", ""
	}
	if graph.IsUnresolvedTarget(to) {
		payload, ok := strings.CutPrefix(graph.UnresolvedName(to), "import::")
		if !ok || payload == "" {
			return "", ""
		}
		callerFile := jsTSImportCallerFile(e)
		target := resolveJSTSImportTarget(getNode, cr.pathAlias, callerFile, payload)
		if target == "" {
			if rewritten, aliased := rewriteNpmAliasImport(cr.npmAlias, callerFile, payload); aliased {
				target = resolveJSTSImportTarget(getNode, cr.pathAlias, callerFile, rewritten)
			}
		}
		if target != "" {
			return target, ""
		}
		if e.Kind == graph.EdgeReExports {
			mod, _ := splitImportSpecSymbol(payload)
			from := getNode(callerFile)
			callerRepo := graph.RepoPrefixOfID(callerFile)
			if from != nil && from.RepoPrefix != "" {
				callerRepo = from.RepoPrefix
			}
			callerWS := candidateWorkspaceID(from)
			if callerWS == "" {
				callerWS = callerRepo
			}
			res := cr.resolveJSBareOrTrackedNpmTargetMemo(e, callerFile, callerRepo, callerWS, mod, memo, getNode)
			return res.target, res.trackedNpmSpec
		}
		return "", ""
	}
	if strings.HasPrefix(to, "external::") {
		if e.Kind == graph.EdgeReExports && cr.npmPackages != nil {
			mod, _ := splitImportSpecSymbol(strings.TrimPrefix(to, "external::"))
			if mod != "" && cr.eligibleTrackedNpmImport(e, mod) {
				callerFile := jsTSImportCallerFile(e)
				from := getNode(callerFile)
				callerRepo := graph.RepoPrefixOfID(callerFile)
				if from != nil && from.RepoPrefix != "" {
					callerRepo = from.RepoPrefix
				}
				callerWS := candidateWorkspaceID(from)
				if callerWS == "" {
					callerWS = callerRepo
				}
				if node := cr.trackedNpmImportWith(callerRepo, callerWS, mod, memo, getNode); node != nil {
					return node.ID, mod
				}
			}
		}
		return "", ""
	}
	if strings.HasPrefix(to, "dep::") || graph.IsStdlibStub(to) {
		return "", ""
	}
	if e.Kind == graph.EdgeReExports && e.Meta != nil {
		if marked, _ := e.Meta[NpmImportSpecifierMeta].(string); marked != "" {
			mod, _ := splitImportSpecSymbol(marked)
			return to, mod
		}
	}
	return to, ""
}

func (cr *CrossRepoResolver) importClosureFilesMemo(target string, memo *npmImportMemo, getNode func(string) *graph.Node) map[string]struct{} {
	files := make(map[string]struct{})
	var pendingBarrels []string
	addTarget := func(f string) {
		if f == "" {
			return
		}
		if _, dup := files[f]; dup {
			return
		}
		files[f] = struct{}{}
		pendingBarrels = append(pendingBarrels, f)
	}
	addTarget(nodeFilePathWith(getNode, target))
	for len(pendingBarrels) > 0 {
		f := pendingBarrels[len(pendingBarrels)-1]
		pendingBarrels = pendingBarrels[:len(pendingBarrels)-1]
		for _, e := range cr.cachedOutEdges(f) {
			if e == nil || e.Kind != graph.EdgeReExports || isNamespaceReExport(e) || e.Meta["type_only"] == true {
				continue
			}
			to, _ := cr.importedTargetOfMemo(e, memo, getNode)
			addTarget(nodeFilePathWith(getNode, to))
		}
	}
	return files
}

// pickUniqueFileCandidate returns the only importable candidate defined in
// files, preferring canonical symbols over 2-step CJS re-export bindings, or
// nil when none or several are.
func pickUniqueFileCandidate(files map[string]struct{}, funcName string, candidates []*graph.Node) *graph.Node {
	if len(files) == 0 {
		return nil
	}
	var canonical, binding *graph.Node
	canonicalAmbig, bindingAmbig := false, false
	for _, c := range candidates {
		if !isImportableCallee(c, funcName) {
			continue
		}
		if _, ok := files[c.FilePath]; !ok {
			continue
		}
		if c.Meta["js_cjs_reexport_binding"] == true {
			if binding != nil && binding.ID != c.ID {
				bindingAmbig = true
			} else {
				binding = c
			}
			continue
		}
		if canonical != nil && canonical.ID != c.ID {
			// Two imported files (or one file with two same-named
			// top-level symbols) both define the name — the import
			// statement alone cannot arbitrate. Refuse, exactly like
			// the no-import case.
			canonicalAmbig = true
		} else {
			canonical = c
		}
	}
	if canonicalAmbig {
		return nil
	}
	if canonical != nil {
		return canonical
	}
	if bindingAmbig {
		return nil
	}
	return binding
}

// pickImportEvidenceCallee is the file-closure fallback, not an explicit binding.
func (r *Resolver) pickImportEvidenceCallee(callerFile, funcName string, candidates []*graph.Node) *graph.Node {
	if callerFile == "" || len(candidates) == 0 || !isJSTSPath(callerFile) {
		return nil
	}
	if hasLocalValue(callerFile, candidates) {
		return nil
	}
	imports := r.importEvidenceFor(callerFile)
	imports.closureOnce.Do(func() { imports.files = r.importClosureFiles(callerFile, imports.direct) })
	return pickUniqueFileCandidate(imports.files, funcName, candidates)
}

// jsCallHasScopeEvidence reports scope facts an edit can change while the call
// keeps its shape, so neither a skip nor a carried binding can stand in for them.
func jsCallHasScopeEvidence(e *graph.Edge) bool {
	return e.Meta[graph.JSLexicalBindingMeta] != nil || e.Meta[graph.JSAmbientShadowMeta] != nil ||
		e.Meta["via"] == storeFactoryVia || e.Meta["ref_context"] == "vue_import"
}

// hasSameFileValue includes nested declarations, unlike hasLocalValue: a shadow
// stamped on this call can be owned by a helper inside the enclosing function.
func hasSameFileValue(file string, candidates []*graph.Node) bool {
	for _, c := range candidates {
		if c.FilePath != file {
			continue
		}
		switch c.Kind {
		case graph.KindFunction, graph.KindMethod, graph.KindVariable, graph.KindConstant:
			return true
		}
	}
	return false
}

var (
	resolutionImportBinding  any = "import_binding"
	resolutionImportClosure  any = "import_closure"
	resolutionNuxtAutoImport any = "nuxt_auto_import"
)

// The module edge retains local:export pairs even for statements too large
// to emit a symbol edge per specifier. Bare entries have identical names.
func (r *Resolver) tryResolveExplicitImport(e *graph.Edge, name string, stats *ResolveStats) bool {
	imports := r.callerEvidence(e.FilePath)
	imports.bindingsOnce.Do(func() {
		for _, imp := range r.callerOutEdges(e.FilePath) {
			if imp == nil || imp.Kind != graph.EdgeImports {
				continue
			}
			raw, _ := imp.Meta[graph.ImportBindingsMeta].(string)
			if raw == "" {
				continue
			}
			var src *jsImportSource
			for local, exported := range graph.JSBindingPairs(raw) {
				if _, taken := imports.bindings[local]; taken || exported == "" {
					continue
				}
				if imports.bindings == nil {
					imports.bindings = make(map[string]*jsImportBinding)
				}
				if src == nil {
					src = &jsImportSource{edge: imp}
				}
				imports.bindings[local] = &jsImportBinding{
					source:   src,
					exported: exported,
					localAny: local,
				}
			}
		}
	})
	binding, ok := imports.bindings[name]
	if !ok {
		return false
	}
	src := binding.source
	src.once.Do(func() {
		stem := r.expandJSBindingStem(src.edge)
		if stem == "" {
			src.bare = true
			return
		}
		src.moduleStemAny = any(graph.JSModuleStem(stem))
		if target := probeJSTSImportFile(r.requireGetNode, jsTSImportCallerFile(src.edge), stem); target != nil {
			src.file = target.ID
			src.fileNode = target
		}
	})
	if src.bare {
		stem, file, fileNode, _ := r.jsBindingSourceWithNode(src.edge)
		r.resolveExactCallWithNode(e, binding.localAny, stem, file, fileNode, binding.exported, graph.JSPendingImport, resolutionImportBinding, stats)
		return true
	}
	binding.resolveOnce.Do(func() {
		if src.file == "" {
			binding.cached = true
			return
		}
		if target, cacheable := r.exportedCalleeWalk(e.FilePath, src.file, src.fileNode, binding.exported); cacheable {
			binding.target = target
			binding.cached = true
		}
	})
	target := binding.target
	if !binding.cached {
		target, _ = r.exportedCalleeWalk(e.FilePath, src.file, src.fileNode, binding.exported)
	}
	applyExactCallResult(e, binding.localAny, src.moduleStemAny, target, graph.JSPendingImport, resolutionImportBinding, stats)
	return true
}

// expandJSBindingStem expands a relative, tsconfig-alias, or npm-alias import
// source without probing the graph or consulting e.To.
func (r *Resolver) expandJSBindingStem(e *graph.Edge) string {
	spec, _ := e.Meta[graph.JSImportSourceMeta].(string)
	spec, _ = splitImportSpecSymbol(spec)
	stem := expandJSTSSpecifier(r.pathAlias, e.FilePath, spec)
	if stem == "" {
		if rewritten, ok := rewriteNpmAliasImport(r.npmAlias, e.FilePath, spec); ok {
			stem = expandJSTSSpecifier(r.pathAlias, e.FilePath, rewritten)
		}
	}
	return stem
}

// jsBindingStem returns the module stem for e without probing the graph when
// direct source expansion succeeds.
func (r *Resolver) jsBindingStem(e *graph.Edge) string {
	if stem := r.expandJSBindingStem(e); stem != "" {
		return stem
	}
	return r.importedFileOf(e)
}

// Expand the source spelling even if the old import row was parked on an
// external stub, or resolved before a higher priority module existed.
// bare reports that direct source expansion was empty and resolution fell back
// to importedFileOf(e).
func (r *Resolver) jsBindingSourceWithNode(e *graph.Edge) (stem, file string, fileNode *graph.Node, bare bool) {
	if stem = r.expandJSBindingStem(e); stem != "" {
		if target := probeJSTSImportFile(r.requireGetNode, jsTSImportCallerFile(e), stem); target != nil {
			return stem, target.ID, target, false
		}
		return stem, "", nil, false
	}
	file = r.importedFileOf(e)
	return file, file, nil, true
}

func (r *Resolver) resolveExactCallWithNode(e *graph.Edge, localAny any, stem, file string, fileNode *graph.Node, exported, kind string, evidence any, stats *ResolveStats) {
	var moduleStemAny any
	if stem != "" {
		moduleStemAny = graph.JSModuleStem(stem)
	}
	target, _ := r.exportedCalleeWalk(e.FilePath, file, fileNode, exported)
	applyExactCallResult(e, localAny, moduleStemAny, target, kind, evidence, stats)
}

func applyExactCallResult(e *graph.Edge, localAny, moduleStemAny any, target *graph.Node, kind string, evidence any, stats *ResolveStats) {
	if e.Meta == nil {
		e.Meta = make(map[string]any)
	}
	e.Meta[graph.JSBindingNameMeta] = localAny
	if moduleStemAny != nil {
		e.Meta[graph.JSBindingModuleMeta] = moduleStemAny
	} else {
		delete(e.Meta, graph.JSBindingModuleMeta)
	}
	if target != nil {
		bindImportCall(e, target, evidence, stats)
	} else {
		parkJSBinding(e, kind, stats)
	}
}

func parkJSBinding(e *graph.Edge, binding string, stats *ResolveStats) {
	if e.Meta == nil {
		e.Meta = make(map[string]any)
	}
	e.Meta[graph.JSPendingBindingMeta] = binding
	stats.Unresolved++
}

func bindImportCall(e *graph.Edge, target *graph.Node, evidence any, stats *ResolveStats) {
	e.To, e.Origin, e.Confidence = target.ID, graph.OriginASTResolved, 0.9
	if e.Meta == nil {
		e.Meta = make(map[string]any)
	}
	e.Meta["resolution"] = evidence
	stats.Resolved++
}

// jsConsumerMode is what a consumer's extension proves about a CommonJS default
// import. A .js or .ts file depends on package "type", compiler module settings
// or a bundler, none of which identify the runtime semantics on their own.
type jsConsumerMode uint8

const (
	jsConsumerUnproven jsConsumerMode = iota
	jsConsumerNative                  // default import is module.exports
	jsConsumerCompiled                // interop helper reads an __esModule .default
)

func jsConsumerModeOf(file string) jsConsumerMode {
	switch path.Ext(file) {
	case ".mjs", ".mts":
		return jsConsumerNative
	case ".cjs", ".cts":
		return jsConsumerCompiled
	}
	return jsConsumerUnproven
}

func jsConsumerModeFor(file, targetName string) jsConsumerMode {
	if targetName != graph.JSDefaultBinding {
		return jsConsumerUnproven
	}
	return jsConsumerModeOf(file)
}

// A named export (including a local alias or an imported value) wins over
// stars. Stars never forward default and two distinct implementations conflict.
// cacheable is false whenever any traversed barrel/forwarding hop fell back to
// a bare specifier whose edge.To can still change mid-pass.
func (r *Resolver) exportedCalleeWalk(caller, file string, fileNode *graph.Node, name string) (pick *graph.Node, cacheable bool) {
	if file == "" || name == graph.JSNamespaceBinding {
		return nil, true
	}
	type binding struct {
		file, name string
		mode       jsConsumerMode
	}
	pending := []binding{{file, name, jsConsumerModeFor(caller, name)}}
	var seen map[binding]bool
	var cjsFallback *graph.Node
	cjsFallbackAmbiguous := false
	cacheable = true
	firstNode := fileNode
	for len(pending) > 0 {
		b := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if b.file == "" || b.name == graph.JSNamespaceBinding || seen[b] {
			continue
		}
		var f *graph.Node
		if firstNode != nil {
			f = firstNode
			firstNode = nil
		} else {
			f = r.requireGetNode(b.file)
		}
		if f == nil {
			continue
		}
		locals, _ := f.Meta[graph.JSLocalExportsMeta].(string)
		local := graph.JSBinding(locals, b.name)
		if b.name == graph.JSDefaultBinding {
			// Compiled interop reads an __esModule object's .default; native ESM
			// takes module.exports. Without a proven consumer mode, both modes
			// must justify the same callable; an absent callable in either mode
			// is disagreement.
			native := local
			if native == "" {
				native, _ = f.Meta[graph.DefaultExportMeta].(string)
			}
			interop := graph.JSBinding(locals, graph.JSInteropDefaultBinding)
			esModule := interop != "" || graph.JSBinding(locals, graph.JSInteropMarkerBinding) != ""
			switch b.mode {
			case jsConsumerNative:
				local = native
			case jsConsumerCompiled:
				if esModule {
					local = interop
				} else {
					local = native
				}
			default:
				if esModule {
					if native == "" || native != interop {
						return nil, cacheable
					}
				}
				local = native
			}
		}
		localIsCJSBinding := false
		if local != "" {
			if n := r.requireGetNode(graph.JSExportID(f, local)); n != nil && !graph.IsReExportNode(n) && importableValueKind(n.Kind) {
				if n.Meta["js_cjs_reexport_binding"] == true {
					localIsCJSBinding = true
					if cjsFallback != nil && cjsFallback.ID != n.ID {
						cjsFallbackAmbiguous = true
					} else {
						cjsFallback = n
					}
				} else {
					if pick != nil && pick.ID != n.ID {
						return nil, cacheable
					}
					pick = n
					continue
				}
			}
		}
		if seen == nil {
			seen = map[binding]bool{}
		}
		seen[b] = true
		if local == "" {
			if n := r.requireGetNode(graph.JSExportID(f, b.name)); graph.IsReExportNode(n) {
				orig, _ := n.Meta["reexport_original"].(string)
				if orig == "" {
					orig = b.name
				}
				for _, edge := range r.callerOutEdges(n.ID) {
					if edge != nil && edge.Kind == graph.EdgeReExports && !isNamespaceReExport(edge) && edge.Meta["type_only"] != true {
						_, hopFile, _, bare := r.jsBindingSourceWithNode(edge)
						if bare {
							cacheable = false
						}
						pending = append(pending, binding{hopFile, orig, jsConsumerModeFor(b.file, orig)})
					}
				}
				continue
			}
		}
		edges := r.callerOutEdges(b.file)
		explicit := false
		for _, edge := range edges {
			if edge == nil {
				continue
			}
			bindings, _ := edge.Meta[graph.ImportBindingsMeta].(string)
			var forwarded string
			switch {
			case local != "" && !localIsCJSBinding && edge.Kind == graph.EdgeImports:
				forwarded = graph.JSBinding(bindings, local)
			case (local == "" || localIsCJSBinding) && edge.Kind == graph.EdgeReExports:
				if isNamespaceReExport(edge) || edge.Meta["type_only"] == true {
					continue
				}
				forwarded = graph.JSBinding(bindings, b.name)
				if forwarded == "" {
					if reBindings := reExportBindings(edge); len(reBindings) > 0 {
						forwarded, _ = reBindings[b.name].(string)
					} else if orig := reExportOriginal(edge); orig != "" {
						pub := reExportAlias(edge)
						if pub == "" {
							pub = orig
						}
						if pub == b.name {
							forwarded = orig
						}
					}
				}
			default:
				continue
			}
			if forwarded != "" {
				explicit = true
				_, hopFile, _, bare := r.jsBindingSourceWithNode(edge)
				if bare {
					cacheable = false
				}
				pending = append(pending, binding{hopFile, forwarded, jsConsumerModeFor(b.file, forwarded)})
			}
		}
		if (local != "" && !localIsCJSBinding) || explicit || b.name == graph.JSDefaultBinding {
			continue
		}
		for _, edge := range edges {
			if edge != nil && edge.Kind == graph.EdgeReExports &&
				!isNamespaceReExport(edge) && edge.Meta["type_only"] != true &&
				(edge.Meta[graph.StarReExportMeta] == true || isReExportWildcardFlag(edge)) {
				_, hopFile, _, bare := r.jsBindingSourceWithNode(edge)
				if bare {
					cacheable = false
				}
				pending = append(pending, binding{hopFile, b.name, jsConsumerUnproven})
			}
		}
	}
	if pick == nil && !cjsFallbackAmbiguous && cjsFallback != nil {
		return cjsFallback, cacheable
	}
	return pick, cacheable
}

func importBindingAlias(e *graph.Edge) string {
	if alias, _ := e.Meta["import_alias"].(string); alias != "" {
		return alias
	}
	return e.Alias
}

// Methods and type-only declarations do not introduce a module-local callable.
func hasLocalValue(file string, candidates []*graph.Node) bool {
	for _, c := range candidates {
		if c.FilePath == file && isImportableCallee(c, c.Name) {
			return true
		}
	}
	return false
}

// isImportableCallee reports whether a candidate is a symbol an ES import
// of `funcName` can actually bind a bare call to: a TOP-LEVEL function,
// variable, or constant (ID == <file>::<name>, the module's own namespace).
// Methods and nested/local bindings are never import targets — importing a
// file does not bring a class method or a function-scoped helper into the
// caller's scope, so accepting them would mint impossible edges. The
// variable/constant kinds are load-bearing, not a nicety: an identifier
// alias-cast export (zustand's `export const persist = persistImpl as
// unknown as Persist`) lands as a KindVariable/KindConstant node, the
// exact value-callee shape whose repo-wide ambiguity refuses call edges
// today (see pickTopLevelValueCallee).
func isImportableCallee(c *graph.Node, funcName string) bool {
	return c.FilePath != "" && c.ID == c.FilePath+"::"+funcName && importableValueKind(c.Kind)
}

// IsImportableValueKind reports the declaration kinds an exact import call
// binds to, for packages that must agree with the resolver.
func IsImportableValueKind(kind graph.NodeKind) bool {
	return importableValueKind(kind)
}

func importableValueKind(kind graph.NodeKind) bool {
	switch kind {
	case graph.KindFunction, graph.KindVariable, graph.KindConstant:
		return true
	}
	return false
}

// direct holds the expanded targets of the caller's imports. Exact bindings
// are resolved through module exports; these targets only seed the file tier.
// Walk barrels only if a call actually needs the file-level evidence.
type callerImportEvidence struct {
	directOnce   sync.Once
	direct       map[string]struct{}
	closureOnce  sync.Once
	files        map[string]struct{}
	bindingsOnce sync.Once
	bindings     map[string]*jsImportBinding // first import statement wins
}

type jsImportSource struct {
	once          sync.Once
	edge          *graph.Edge
	bare          bool // true when expandJSBindingStem was "" (depends on edge.To / JSImportSourceMeta)
	moduleStemAny any  // pre-boxed graph.JSModuleStem(stem) when !bare
	file          string
	fileNode      *graph.Node // avoids 2nd GetNode in exportedCalleeWalk on cold first hit
}

type jsImportBinding struct {
	source      *jsImportSource
	exported    string
	localAny    any // pre-boxed local name
	resolveOnce sync.Once
	target      *graph.Node
	cached      bool
}

func (r *Resolver) clearImportEvidence() {
	r.importFilesMu.Lock()
	r.importsByCaller = nil
	r.importOutByFile = nil
	r.requireNodeByID = nil
	r.importFilesMu.Unlock()
}

func (r *Resolver) requireGetNode(id string) *graph.Node {
	if id == "" {
		return nil
	}
	if r.nodeByID != nil {
		if n, ok := r.nodeByID[id]; ok && n != nil {
			return n
		}
	}
	if _, missing := r.missingNodeByID[id]; missing {
		return nil
	}
	r.importFilesMu.RLock()
	n, ok := r.requireNodeByID[id]
	r.importFilesMu.RUnlock()
	if ok {
		return n
	}
	loaded := r.graph.GetNode(id)
	r.importFilesMu.Lock()
	if r.requireNodeByID == nil {
		r.requireNodeByID = make(map[string]*graph.Node)
	}
	if existing, exists := r.requireNodeByID[id]; exists {
		loaded = existing
	} else {
		r.requireNodeByID[id] = loaded
	}
	r.importFilesMu.Unlock()
	return loaded
}

func (r *Resolver) callerEvidence(callerFile string) *callerImportEvidence {
	r.importFilesMu.RLock()
	imports := r.importsByCaller[callerFile]
	r.importFilesMu.RUnlock()
	if imports == nil {
		r.importFilesMu.Lock()
		if imports = r.importsByCaller[callerFile]; imports == nil {
			if r.importsByCaller == nil {
				r.importsByCaller = make(map[string]*callerImportEvidence)
			}
			imports = new(callerImportEvidence)
			r.importsByCaller[callerFile] = imports
		}
		r.importFilesMu.Unlock()
	}
	return imports
}

func (r *Resolver) importEvidenceFor(callerFile string) *callerImportEvidence {
	imports := r.callerEvidence(callerFile)
	imports.directOnce.Do(func() {
		for _, e := range r.callerOutEdges(callerFile) {
			if e.Kind != graph.EdgeImports {
				continue
			}
			target := r.importedTargetOf(e)
			if target == "" {
				continue
			}
			if imports.direct == nil {
				imports.direct = make(map[string]struct{})
			}
			imports.direct[target] = struct{}{}
		}
	})
	return imports
}

func (r *Resolver) importClosureFiles(excludeFile string, direct map[string]struct{}) map[string]struct{} {
	if len(direct) == 0 {
		return nil
	}
	files := make(map[string]struct{})
	var pendingBarrels []string
	addTarget := func(f string) {
		if f == "" || (excludeFile != "" && f == excludeFile) {
			return
		}
		if _, dup := files[f]; dup {
			return
		}
		files[f] = struct{}{}
		pendingBarrels = append(pendingBarrels, f)
	}

	for target := range direct {
		addTarget(r.nodeFilePath(target))
	}
	// Barrel hops: an import that lands on a re-exporting module makes the
	// re-exported modules visible too (`import { createStore } from
	// 'zustand'` → src/index.ts → src/vanilla.ts). Same transitive walk
	// buildImportClosure performs for the guard, at file granularity.
	for len(pendingBarrels) > 0 {
		f := pendingBarrels[len(pendingBarrels)-1]
		pendingBarrels = pendingBarrels[:len(pendingBarrels)-1]
		for _, e := range r.callerOutEdges(f) {
			if e == nil || e.Kind != graph.EdgeReExports || isNamespaceReExport(e) || e.Meta["type_only"] == true {
				continue
			}
			addTarget(r.nodeFilePath(r.importedTargetOf(e)))
		}
	}

	return files
}

// importedFileOf maps an EdgeImports / EdgeReExports edge to the file path
// of the module it names, or "" when the edge targets nothing indexable
// (third-party package, stdlib stub, dep contract, unexpandable specifier).
func (r *Resolver) importedFileOf(e *graph.Edge) string {
	return r.nodeFilePath(r.importedTargetOf(e))
}

func (r *Resolver) resolveJSTSSpecTarget(e *graph.Edge, payload string) string {
	// Same expansion, same precedence as resolveImport: tsconfig
	// paths / relative join first, npm-alias rewrite second.
	callerFile := jsTSImportCallerFile(e)
	target := resolveJSTSImportTarget(r.requireGetNode, r.pathAlias, callerFile, payload)
	if target == "" {
		if rewritten, aliased := rewriteNpmAliasImport(r.npmAlias, callerFile, payload); aliased {
			target = resolveJSTSImportTarget(r.requireGetNode, r.pathAlias, callerFile, rewritten)
		}
	}
	return target
}

// importedTargetOf shares symbol/file expansion across both evidence tiers.
// Parallel resolve workers mutate cloned edges, not these stored import edges.
func (r *Resolver) importedTargetOf(e *graph.Edge) string {
	to := e.To
	if to == "" {
		return ""
	}
	if graph.IsUnresolvedTarget(to) {
		payload, ok := strings.CutPrefix(graph.UnresolvedName(to), "import::")
		if !ok || payload == "" {
			return ""
		}
		if target := r.resolveJSTSSpecTarget(e, payload); target != "" {
			return target
		}
		if e.Kind == graph.EdgeReExports {
			callerFile := jsTSImportCallerFile(e)
			mod, _ := splitImportSpecSymbol(payload)
			rewritten, _ := rewriteNpmAliasImport(r.npmAlias, callerFile, mod)
			if isJSTSBareSpecifier(callerFile, rewritten) && !isNodeCoreModule(rewritten) &&
				!declaresExternalNpmDep(r.npmDep, callerFile, mod) &&
				!declaresExternalNpmDep(r.npmDep, callerFile, rewritten) {
				return r.resolveJSBareDirTarget(e, callerFile, rewritten)
			}
		}
		return ""
	}
	if strings.HasPrefix(to, "external::") || strings.HasPrefix(to, "dep::") || graph.IsStdlibStub(to) {
		return ""
	}
	return to
}

// nodeFilePath returns the file path of the node id names — the node's own
// path for a file node, its defining file for a symbol node (a per-binding
// import edge resolves to the exported symbol when it exists).
func (r *Resolver) nodeFilePath(id string) string {
	return nodeFilePathWith(r.requireGetNode, id)
}

// callerOutEdges returns a caller file's outgoing edges from the pass
// prefetch when prefetchImportEdges loaded them, else from the store.
func (r *Resolver) callerOutEdges(callerFile string) []*graph.Edge {
	r.importFilesMu.RLock()
	edges, ok := r.importOutByFile[callerFile]
	r.importFilesMu.RUnlock()
	if ok {
		return edges
	}
	// A re-export hop can reach a file outside the prefetched frontier. Read
	// it without the lock so a slow store read never blocks other callers;
	// two racing loads read the same edges and the first insert wins.
	loaded := r.graph.GetOutEdges(callerFile)
	r.importFilesMu.Lock()
	defer r.importFilesMu.Unlock()
	if edges, ok = r.importOutByFile[callerFile]; ok {
		return edges
	}
	if r.importOutByFile == nil {
		r.importOutByFile = make(map[string][]*graph.Edge)
	}
	r.importOutByFile[callerFile] = loaded
	return loaded
}

// prefetchImportEdges loads, in one batched read, the outgoing edges of
// every JS/TS caller file behind edges — the import statements
// importEvidenceFor reads for bare calls. known is an optional
// already-loaded out-edge map (the incremental page frontier) consumed
// before asking the store. Without this every JS/TS call edge cost one
// point GetOutEdges on the caller file, which on a disk backend is one
// round-trip per call.
func (r *Resolver) prefetchImportEdges(edges []*graph.Edge, known map[string][]*graph.Edge) {
	if len(edges) == 0 {
		return
	}
	r.importFilesMu.Lock()
	defer r.importFilesMu.Unlock()
	if r.importOutByFile == nil {
		r.importOutByFile = make(map[string][]*graph.Edge)
	}
	var missing []string
	seen := make(map[string]struct{})
	for _, e := range edges {
		if e == nil {
			continue
		}
		caller := e.FilePath
		if caller == "" || !isJSTSPath(caller) {
			continue
		}
		if _, dup := seen[caller]; dup {
			continue
		}
		seen[caller] = struct{}{}
		if _, ok := r.importOutByFile[caller]; ok {
			continue
		}
		if out, ok := known[caller]; ok {
			r.importOutByFile[caller] = out
			continue
		}
		missing = append(missing, caller)
	}
	if len(missing) == 0 {
		return
	}
	byFile := r.graph.GetOutEdgesByNodeIDs(missing)
	for _, caller := range missing {
		r.importOutByFile[caller] = byFile[caller]
	}
}
