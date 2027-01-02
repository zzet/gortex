package resolver

import (
	"maps"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
	"go.uber.org/zap"
	gomodule "golang.org/x/mod/module"
)

const goSelectorMeta = "go_selector"

// SetGoModules supplies go.mod identities keyed by the graph path of their
// folder: the tracked repository prefix for a root go.mod, a folder below it for
// a nested one. Graph paths are relative to these folders, not to the module name.
func (r *Resolver) SetGoModules(modules map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	published := maps.Clone(modules)
	r.goModules = published
	r.publishedGoModules.Store(&published)
	r.goModulePaths, r.goModuleRepos = indexGoModulePaths(modules), indexGoModuleRepos(modules)
}

// SetCrossWorkspaceDepLookup installs the same boundary policy used by the
// cross-repository resolver. A nil lookup retains the legacy unwired behavior.
func (r *Resolver) SetCrossWorkspaceDepLookup(lookup CrossWorkspaceDepLookup) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.crossWorkspaceLookup = lookup
}

// SetGoModuleLookup installs a revision-cached identity lookup for every resolve
// entry point, including watcher batches that never run a per-repo full pass.
func (r *Resolver) SetGoModuleLookup(lookup func() map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.goModuleLookup = lookup
	r.publishedGoModules.Store(nil)
}

// GoModules returns the Go module paths keyed as in SetGoModules, as the last
// resolve pass published them. It does not wait for a running pass: it takes the
// resolver lock only when nothing is published yet. The map is shared, so
// callers must not change it.
func (r *Resolver) GoModules() map[string]string {
	if published := r.publishedGoModules.Load(); published != nil {
		return *published
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshGoModules()
	return r.goModules
}

// refreshGoModules runs under the resolver lock before pass workers start.
// The lookup publishes an immutable map; edges read it without shared locks.
func (r *Resolver) refreshGoModules() {
	if r.goModuleReplacementLookup != nil {
		r.goModuleReplacements = r.goModuleReplacementLookup()
	}
	if r.goModuleLookup != nil {
		modules := r.goModuleLookup()
		if !maps.Equal(modules, r.goModules) {
			r.goModulePaths, r.goModuleRepos = indexGoModulePaths(modules), indexGoModuleRepos(modules)
		}
		r.goModules = modules
		r.publishedGoModules.Store(&modules)
	}
}

// SetDeferGoModuleMisses preserves symbol-bearing imports only while the
// indexer resolves against a repository-only cold shadow.
func (r *Resolver) SetDeferGoModuleMisses(deferMisses bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deferredGoMu.Lock()
	defer r.deferredGoMu.Unlock()
	r.deferGoModuleMisses = deferMisses
	if deferMisses {
		r.deferredGoEdges = nil
	}
}

func (r *Resolver) pendingGoModuleExtern(e *graph.Edge) bool {
	if !r.deferGoModuleMisses || !strings.HasSuffix(e.FilePath, ".go") {
		return false
	}
	target := graph.UnresolvedName(e.To)
	if !strings.HasPrefix(target, "extern::") {
		return false
	}
	spec := strings.TrimPrefix(target, "extern::")
	sep := strings.LastIndex(spec, "::")
	if sep < 0 {
		return false
	}
	importPath := spec[:sep]
	caller := r.callerRepoPrefix(e)
	if caller == "" && r.cachedGetNode(e.From) == nil {
		// An argument's source is a placeholder until it resolves, so it has no
		// node to name the repository. Without one, the caller's own module
		// would look like another repository's.
		caller = r.recordingRepo(e)
	}
	ownModule := r.goModules[caller]
	longest := r.goModulePaths.longest(importPath)
	if longest != "" && longest == r.goModulePaths.nested(importPath, caller) && !r.goModulePaths.root(longest) {
		return false // the caller's repository holds that module, below its root
	}
	if len(longest) > len(ownModule) {
		return true
	}
	if ownModule != "" && (importPath == ownModule || strings.HasPrefix(importPath, ownModule+"/")) {
		return false // the cold shadow already contains the caller's whole module
	}
	return longest != ""
}

// recordingRepo is the repository of the Go module whose file e was read from.
// It is all there is when e's source names none, as an argument does that is
// the result of a call into another module.
func (r *Resolver) recordingRepo(e *graph.Edge) string {
	return r.goModuleRepos.recording(e)
}

// goModuleRepos are the repositories with a go.mod, in the root or below.
type goModuleRepos map[string]bool

func indexGoModuleRepos(modules map[string]string) goModuleRepos {
	repos := make(goModuleRepos)
	for folder, module := range modules {
		if repo, _, _ := strings.Cut(folder, "/"); module != "" {
			repos[repo] = true
		}
	}
	return repos
}

func (repos goModuleRepos) recording(e *graph.Edge) string {
	if prefix := graph.RepoPrefixOfID(e.FilePath); repos[prefix] {
		return prefix
	}
	return ""
}

func (r *Resolver) externWorkspaceEligible(e *graph.Edge, candidate *graph.Node, importPath string) bool {
	return crossWorkspaceEligible(r.crossWorkspaceLookup,
		candidateWorkspaceID(r.cachedGetNode(e.From)), candidateWorkspaceID(candidate), importPath)
}

// resolveGoModuleExtern prefers module identity over graph-directory suffixes.
// A tracked checkout is a source hint, not proof of the required module version.
func (r *Resolver) resolveGoModuleExtern(e *graph.Edge, importPath, callerRepo string, candidates []*graph.Node, stats *ResolveStats) bool {
	if !strings.HasSuffix(e.FilePath, ".go") {
		return false
	}
	own := callerRepo
	if own == "" {
		own = r.recordingRepo(e)
	}
	replacement, replaced := goModuleReplacementFor(r.goModuleReplacements, own, importPath)
	match := goModulePreciseLocal(r.goModules, r.goModulePaths, importPath, candidates, own, replacement.Directory)
	if match.node == nil && replaced {
		return false
	}
	if match.node == nil && r.pendingGoModuleExtern(e) {
		var remote []*graph.Node
		for _, candidate := range candidates {
			if candidate.RepoPrefix != own {
				remote = append(remote, candidate)
			}
		}
		match = goModuleCandidate(r.goModules, r.goModulePaths, importPath, remote,
			own, candidateWorkspaceID(r.cachedGetNode(e.From)), r.crossWorkspaceLookup)
	} else if match.node == nil {
		match = goModuleCandidate(r.goModules, r.goModulePaths, importPath, candidates,
			own, candidateWorkspaceID(r.cachedGetNode(e.From)), r.crossWorkspaceLookup)
	}
	if match.node == nil {
		return false
	}
	if match = match.version(r.goVersionFor(e, match.node, candidates)); match.open {
		stats.Unresolved++
		return true
	}
	bindGoModuleEdge(e, match.node, match.proven, own, r.goModules[own], r.goModuleReplacements)
	stats.Resolved++
	return true
}

// goModuleMatch carries the selected declaration together with whether the
// selection proved a package-level identity: an unambiguous exact own-module
// package selector landing on a valid package-level declaration. Replacement,
// suffix, duplicate, and cross-module matches can still bind, but never rise
// above their earned tier.
type goModuleMatch struct {
	node   *graph.Node
	proven bool
	exact  bool // in the folder that the own module gives the import path
	open   bool // the package declares it, but nothing tells which version is meant
}

// version returns the match for the version of the node that is meant, out of
// this many that can be (see goBuilds.goVersion). The only one is as good as the
// only declaration.
func (m goModuleMatch) version(node *graph.Node, versions int) goModuleMatch {
	m.node, m.open = node, node == nil
	m.proven = node != nil && (m.proven || m.exact && versions == 1)
	return m
}

func goPackageLevelKind(k graph.NodeKind) bool {
	switch k {
	case graph.KindFunction, graph.KindType, graph.KindInterface:
		return true
	}
	return false
}

func pickGoModuleCandidate(current, candidate *graph.Node) *graph.Node {
	if current == nil || candidate.ID < current.ID {
		return candidate
	}
	return current
}

// goRootDir is the directory key of files at the root of a repository.
func goRootDir(repoPrefix string) string {
	if repoPrefix == "" {
		return "."
	}
	return repoPrefix
}

// bindGoRootPackage links e to the package that goRootPackageByClause finds. The
// link keeps its import path: when the declaration moves to another file, the
// name alone doesn't say which package it was.
func (r *Resolver) bindGoRootPackage(e *graph.Edge, importPath, repo string, candidates []*graph.Node, gate goImportCandidateGate) bool {
	if trackedGoImport(r.goModulePaths, importPath) {
		return false
	}
	c := r.goRootPackageByClause(e, importPath, repo, candidates, gate)
	if c == nil {
		return false
	}
	if c, _ = r.goVersionFor(e, c, candidates); c == nil {
		return true // the package has the name, but e stays open
	}
	e.Meta = maps.Clone(e.Meta)
	if e.Meta == nil {
		e.Meta = make(map[string]any)
	}
	e.Meta[goSelectorMeta] = importPath + "::" + c.Name
	e.To = c.ID
	e.CrossRepo = false
	return true
}

// goRootPackageGuardKeep reports whether the import path that e has kept still
// means the root package that target is in.
func (r *Resolver) goRootPackageGuardKeep(e *graph.Edge, target *graph.Node) bool {
	spec, _ := e.Meta[goSelectorMeta].(string)
	importPath, ok := strings.CutSuffix(spec, "::"+target.Name)
	if !ok || trackedGoImport(r.goModulePaths, importPath) {
		return false
	}
	probe := *e
	probe.To = graph.UnresolvedMarker + "extern::" + spec
	gate := r.goImportGateForEdge(&probe, importPath)
	return r.goRootPackageByClause(&probe, importPath, r.callerRepoPrefix(e), []*graph.Node{target}, gate) != nil
}

// goRootPackageByClause finds an imported name in the package at the root of a
// repository without a go.mod. The package clause must match the import, and
// the repository must show that it lives at that path (goRootPathProven).
// Anything that speaks for another package wins.
//
// Limits: a repository without a go.mod whose files import none of its own
// folders shows no path, so uses of its root package stay open. When a save
// adds or removes the import that shows the path, the links of other files
// change only when those files are resolved again.
func (r *Resolver) goRootPackageByClause(e *graph.Edge, importPath, repo string, candidates []*graph.Node, gate goImportCandidateGate) *graph.Node {
	if !strings.HasSuffix(e.FilePath, ".go") || r.goModules[repo] != "" || isStdlibLike(importPath) {
		return nil
	}
	if gate.lookup == nil {
		return nil // nothing can tell which files are in a module
	}
	name, root := importPath[strings.LastIndexByte(importPath, '/')+1:], goRootDir(repo)
	if name == "main" {
		return nil
	}
	var match *graph.Node
	for _, c := range candidates {
		if c.RepoPrefix == repo && c.Language == "go" && goPackageLevelKind(c.Kind) && r.dirFor(c.FilePath) == root && r.goPackageForNode(c) == name && !goExternalTestPackage(c.FilePath, name) {
			match = pickGoModuleCandidate(match, c)
		}
	}
	if match == nil {
		return nil
	}
	if r.dirFor(e.FilePath) == root && r.goPackageForEdge(e) == name {
		return nil // a package does not import itself
	}
	// Unknown means the importer has no go.mod of its own.
	if gate.ownership(e.FilePath, repo, e.FilePath, nil) != GoPackageOwnershipUnknown {
		return nil // the importer is in a module, the root is not
	}
	if !r.ensurePendingDirIndex() {
		return nil // no index, no evidence
	}
	for _, files := range [][]graph.FileNodeIdentity{r.dirIndex[name], r.lastDirIndex[name]} {
		for _, file := range files {
			if file.RepoPrefix == repo && file.Language == "go" && r.dirFor(file.FilePath) != root {
				return nil // a folder has the name of the import
			}
		}
	}
	if !r.goRootPathProven(repo, importPath, gate) {
		return nil
	}
	return match
}

type goRootPath struct{ repo, path string }

// goRootPathProven reports whether a repository without a go.mod shows that its
// root has the import path: a file outside any module imports <path>/<sub>, and
// <sub> is a folder with Go files here. An outside package <path>/<sub> with a
// folder <sub> here counts too: the two look the same. The caller has built the
// directory index.
func (r *Resolver) goRootPathProven(repo, importPath string, gate goImportCandidateGate) bool {
	key := goRootPath{repo, importPath}
	proven, ok := r.goRootPathProof.Load(key)
	if !ok {
		proven, _ = r.goRootPathProof.LoadOrStore(key, sync.OnceValue(func() bool {
			for _, n := range graph.ReadRepoNodesByKindsWithMetaKey(r.graph, repo, "", []graph.NodeKind{graph.KindImport}, "path") {
				imported, _ := n.Meta["path"].(string)
				sub, below := strings.CutPrefix(imported, importPath+"/")
				if !below || n.Language != "go" || !r.goFolderInRepo(repo, sub) {
					continue
				}
				// Check the module of the file supplying the evidence, not the original caller.
				evidence := gate
				evidence.query.ImporterFilePath = n.FilePath
				evidence.query.ImportPath = imported
				if evidence.ownership(n.FilePath, repo, n.FilePath, nil) == GoPackageOwnershipUnknown {
					return true
				}
			}
			return false
		}))
	}
	return proven.(func() bool)()
}

// goFolderInRepo reports whether the folder, relative to the repository's root,
// has Go files.
func (r *Resolver) goFolderInRepo(repo, folder string) bool {
	if repo != "" {
		folder = repo + "/" + folder
	}
	for _, file := range r.dirIndex[folder] {
		if file.RepoPrefix == repo && file.Language == "go" {
			return true
		}
	}
	return false
}

func goModulePreciseLocal(modules map[string]string, paths goModulePathIndex, importPath string, candidates []*graph.Node, callerRepo, replacementDir string) goModuleMatch {
	ownModule := modules[callerRepo]
	nestedDir := paths.nestedDir(importPath, callerRepo)
	ownDir := ""
	ownSelector := ownModule != "" && (importPath == ownModule || strings.HasPrefix(importPath, ownModule+"/"))
	if ownSelector {
		rel := strings.TrimPrefix(importPath, ownModule)
		switch {
		case rel == "":
			ownDir = callerRepo
		case callerRepo == "":
			ownDir = strings.TrimPrefix(rel, "/")
		default:
			if !strings.HasPrefix(rel, "/") {
				rel = "/" + rel
			}
			ownDir = callerRepo + rel
		}
	}
	if nestedDir != "" {
		ownSelector, ownDir = true, nestedDir
	}
	var exact, fallback *graph.Node
	exactCount := 0
	// Only precise same-repo forms outrank a tracked module identity. Methods
	// are not package-level declarations: a package selector cannot name one.
	for _, c := range candidates {
		if c == nil || c.RepoPrefix != callerRepo || (c.Language != "" && c.Language != "go") || !goPackageLevelKind(c.Kind) || goExternalTestPackage(c.FilePath, nodeGoPackage(c)) {
			continue
		}
		dir := filePathDir(c.FilePath)
		if replacementDir != "" {
			if dir == replacementDir {
				fallback = pickGoModuleCandidate(fallback, c)
			}
			continue
		}
		if ownSelector && dir == ownDir {
			if exact == nil || c.ID != exact.ID {
				exactCount++
			}
			exact = pickGoModuleCandidate(exact, c)
			continue
		}
		// Legacy same-repo directory hints remain a fallback selection, never
		// proof of package identity.
		if goFolderHolds(dir, callerRepo, ownModule, importPath) {
			fallback = pickGoModuleCandidate(fallback, c)
		}
	}
	if exact != nil {
		return goModuleMatch{node: exact, proven: exactCount == 1, exact: true}
	}
	if fallback != nil {
		return goModuleMatch{node: fallback}
	}
	return goModuleMatch{}
}

func goModuleCandidate(modules map[string]string, paths goModulePathIndex, importPath string, candidates []*graph.Node, callerRepo, sourceWS string, lookup CrossWorkspaceDepLookup) goModuleMatch {
	if match := goModulePreciseLocal(modules, paths, importPath, candidates, callerRepo, ""); match.node != nil {
		return match
	}
	own := paths.nested(importPath, callerRepo)
	var match *graph.Node
	longest := 0
	ambiguous := false
	priority := -1
	for _, c := range candidates {
		if (c.Language != "" && c.Language != "go") || (c.Kind != graph.KindFunction && c.Kind != graph.KindType && c.Kind != graph.KindInterface) || goExternalTestPackage(c.FilePath, nodeGoPackage(c)) {
			continue // a package selector does not name a receiver method or an external *_test package
		}
		dir := filePathDir(c.FilePath)
		folder, module := goModuleOf(modules, c.RepoPrefix, dir)
		if module == "" || (importPath != module && !strings.HasPrefix(importPath, module+"/")) {
			continue
		}
		if folder != c.RepoPrefix && len(module) <= len(own) {
			continue // the caller's repository has that nested module itself
		}
		if dir != folder+strings.TrimPrefix(importPath, module) || !crossWorkspaceEligible(lookup, sourceWS, candidateWorkspaceID(c), importPath) {
			continue
		}
		// Dedicated worktrees use <primary>@<admin>. Prefer a primary
		// checkout, but still refuse ties between independent primaries.
		rank := 0
		if !strings.Contains(c.RepoPrefix, "@") {
			rank = 1
		}
		if c.RepoPrefix == callerRepo {
			rank = 2
		}
		switch {
		case match == nil || len(module) > longest || len(module) == longest && rank > priority:
			match, longest, priority, ambiguous = c, len(module), rank, false
		case len(module) == longest && rank == priority:
			if c.RepoPrefix != match.RepoPrefix || filePathDir(c.FilePath) != filePathDir(match.FilePath) {
				ambiguous = true
			} else if c.ID < match.ID {
				match = c
			}
		}
	}
	if ambiguous {
		return goModuleMatch{}
	}
	return goModuleMatch{node: match}
}

func goModuleProvenanceStronger(kind graph.EdgeKind, meta map[string]any, origin string, confidence float64, thanOrigin string, thanConfidence float64) bool {
	a := graph.OriginRank(graph.EffectiveOriginFor(kind, origin, confidence, meta))
	b := graph.OriginRank(graph.EffectiveOriginFor(kind, thanOrigin, thanConfidence, meta))
	if a != b {
		return a > b
	}
	return confidence > thanConfidence
}

func bindGoModuleEdge(e *graph.Edge, match *graph.Node, proven bool, callerRepo, ownModule string, replacements map[string][]GoModuleReplacement) {
	oldTo := e.To
	oldOrigin, oldConfidence, oldLabel, oldTier := e.Origin, e.Confidence, e.ConfidenceLabel, e.Tier
	hadStash := graph.HasRestubProvenance(e)
	e.CrossRepo = callerRepo != "" && match.RepoPrefix != "" && match.RepoPrefix != callerRepo
	// Only foreign or replacement bindings depend on a module-map recheck.
	spec := goModuleEdgeSpec(e)
	if sep := strings.LastIndex(spec, "::"); sep >= 0 {
		e.Meta = maps.Clone(e.Meta)
		importPath := spec[:sep]
		_, replaced := goModuleReplacementFor(replacements, callerRepo, importPath)
		own := ownModule != "" && (importPath == ownModule || strings.HasPrefix(importPath, ownModule+"/"))
		if e.CrossRepo || replaced || !own {
			if e.Meta == nil {
				e.Meta = make(map[string]any)
			}
			e.Meta["go_import"] = spec
		}
		// Preserve the package-qualified selector behind a proven same-repo
		// binding. Eviction restubs the edge to a bare unresolved name; the
		// genuine import path must survive so restoring the provider can
		// re-enter the module binder and earn the same proof as a cold index.
		if proven && !e.CrossRepo && !replaced {
			if e.Meta == nil {
				e.Meta = make(map[string]any)
			}
			e.Meta[goSelectorMeta] = spec
		} else if e.Meta != nil {
			delete(e.Meta, goSelectorMeta)
		}
	}
	e.To = match.ID
	e.Tier = ""
	switch {
	case proven && !e.CrossRepo:
		e.Confidence = 0.9
		// Keep the same wire shape as the clean-index import-evidence path:
		// confidence 0.9 and ast_resolved, without a stale extracted label.
		e.ConfidenceLabel = ""
		e.Origin = graph.OriginASTResolved
	case e.CrossRepo:
		e.Confidence = 0.6
		e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
		e.Origin = graph.OriginASTInferred
	default:
		e.Confidence = 0
		e.ConfidenceLabel = ""
		e.Origin = ""
	}
	clearEdgeTerminal(e)
	if hadStash {
		graph.RestoreRestubProvenance(e)
	} else if match.ID == oldTo && goModuleProvenanceStronger(e.Kind, e.Meta, oldOrigin, oldConfidence, e.Origin, e.Confidence) {
		// An idempotent same-target rebind must not demote stronger live
		// evidence (for example an LSP-confirmed edge). A changed target
		// never enters this branch, so stale provenance never transfers.
		e.Origin = oldOrigin
		e.Confidence = oldConfidence
		e.ConfidenceLabel = oldLabel
		e.Tier = oldTier
	}
}

func (r *Resolver) tryResolvePreservedGoSelector(e *graph.Edge, funcName string, stats *ResolveStats) bool {
	if e == nil || e.Meta == nil || !strings.HasSuffix(e.FilePath, ".go") {
		return false
	}
	spec, _ := e.Meta[goSelectorMeta].(string)
	sep := strings.LastIndex(spec, "::")
	if sep < 0 || spec[sep+2:] != funcName {
		return false
	}
	importPath := spec[:sep]
	candidates, err := r.cachedFindExternNodesByName(funcName, e)
	if err != nil {
		r.logger.Warn("resolver: preserved Go selector candidate lookup failed",
			zap.String("selector", spec), zap.Error(err))
		return false
	}
	probe := *e
	probe.To = graph.UnresolvedMarker + "extern::" + spec
	gate := r.goImportGateForEdge(&probe, importPath)
	caller := r.callerRepoPrefix(e)
	if !r.resolveGoModuleExtern(&probe, importPath, caller, gate.filterNodes(candidates), stats) {
		if !r.bindGoRootPackage(&probe, importPath, caller, candidates, gate) {
			if r.goModules[caller] != "" || trackedGoImport(r.goModulePaths, importPath) {
				return false
			}
			// No file of the root package has the name now. By its name alone, the
			// use would go to another package and stay there.
			stats.Unresolved++
			return true
		}
		stats.Resolved++
	}
	*e = probe
	return true
}

// goModuleOf returns the module that dir, a folder of repo, belongs to: that of
// the nearest go.mod at or above it, and the folder of that go.mod.
func goModuleOf(modules map[string]string, repo, dir string) (folder, module string) {
	if repo == "" {
		return "", modules[""] // paths can be absolute here, and only the root is known
	}
	for folder = dir; strings.HasPrefix(folder, repo+"/"); folder = path.Dir(folder) {
		if module = modules[folder]; module != "" {
			return folder, module
		}
	}
	return repo, modules[repo]
}

// goModulesIn returns the modules that the go.mod files of repo declare.
func goModulesIn(modules map[string]string, repo string) []string {
	var in []string
	for folder, module := range modules {
		if module != "" && (folder == repo || strings.HasPrefix(folder, repo+"/")) {
			in = append(in, module)
		}
	}
	return in
}

// Index module paths once per snapshot; import lookups depend only on path depth.
// Each path lists the folders whose go.mod declares it.
type goModulePathIndex map[string][]string

func indexGoModulePaths(modules map[string]string) goModulePathIndex {
	paths := make(goModulePathIndex, len(modules))
	for folder, module := range modules {
		if module != "" {
			paths[module] = append(paths[module], folder)
		}
	}
	return paths
}

func (paths goModulePathIndex) longest(importPath string) string {
	for path := importPath; path != ""; {
		if _, ok := paths[path]; ok {
			return path
		}
		sep := strings.LastIndexByte(path, '/')
		if sep < 0 {
			break
		}
		path = path[:sep]
	}
	return ""
}

// root reports whether module is declared in the root of a repository.
func (paths goModulePathIndex) root(module string) bool {
	return slices.ContainsFunc(paths[module], func(folder string) bool { return !strings.Contains(folder, "/") })
}

// nested returns the longest module path of importPath that a go.mod below the
// root of repo declares.
func (paths goModulePathIndex) nested(importPath, repo string) string {
	for module := paths.longest(importPath); module != ""; module = paths.longest(path.Dir(module)) {
		if slices.ContainsFunc(paths[module], func(folder string) bool { return strings.HasPrefix(folder, repo+"/") }) {
			return module
		}
	}
	return ""
}

// nestedDir returns the folder of importPath's package if it belongs to a nested
// module of repo. A copy of a module that a repository has in its root doesn't
// count: without a replace directive, an import doesn't mean the copy.
func (paths goModulePathIndex) nestedDir(importPath, repo string) string {
	module := paths.nested(importPath, repo)
	if module == "" || module != paths.longest(importPath) || paths.root(module) {
		return ""
	}
	dir := ""
	for _, folder := range paths[module] {
		if strings.HasPrefix(folder, repo+"/") {
			if dir != "" {
				return "" // declared twice
			}
			dir = folder + strings.TrimPrefix(importPath, module)
		}
	}
	return dir
}

func trackedGoImport(paths goModulePathIndex, importPath string) bool {
	return paths.longest(importPath) != ""
}

// goForeignImport places a Go import in the tracked repositories other than the
// importing one, by the module path of their go.mod.
type goForeignImport struct {
	importPath, callerRepo string
	modules                map[string]string
	paths                  goModulePathIndex
	replaced               bool // the caller's go.mod takes the module from elsewhere
}

func newGoForeignImport(importPath, callerRepo string, modules map[string]string, paths goModulePathIndex, replacements map[string][]GoModuleReplacement) *goForeignImport {
	_, replaced := goModuleReplacementFor(replacements, callerRepo, importPath)
	return &goForeignImport{importPath: importPath, callerRepo: callerRepo, modules: modules, paths: paths, replaced: replaced}
}

// admits reports whether file, found by the name of its folder, can belong to
// the imported package. In a repository with a known module path the folder has
// to lie where the import places it. The major version is left out of that path:
// next to example.org/lib/v2 in the root, a nested go.mod can declare
// example.org/lib/api. A folder equal to the import is a link parked while its
// repository was away, not a guess.
func (i *goForeignImport) admits(file graph.FileNodeIdentity) bool {
	if !goImportableFile(file.FilePath) {
		return false
	}
	dir := filePathDir(file.FilePath)
	folder, module := goModuleOf(i.modules, file.RepoPrefix, dir)
	if module == "" || dir == i.importPath {
		return true
	}
	base, _, _ := gomodule.SplitPathVersion(module)
	rest, within := strings.CutPrefix(i.importPath, base)
	return within && !i.replaced && dir == folder+rest
}

// file returns the first file of the imported package. The repository is the one
// a call into the package binds to (goModuleCandidate): the longest module path
// that has the folder, a primary checkout before a dedicated worktree, and none
// when two of them are equal.
func (i *goForeignImport) file(dirs map[string][]graph.FileNodeIdentity, workspace string, lookup CrossWorkspaceDepLookup) (graph.FileNodeIdentity, bool) {
	var none graph.FileNodeIdentity
	if i.replaced {
		return none, false
	}
	own, nested := i.modules[i.callerRepo], i.paths.nested(i.importPath, i.callerRepo)
	for module := i.paths.longest(i.importPath); module != "" && module != own; module = i.paths.longest(path.Dir(module)) {
		var match graph.FileNodeIdentity
		priority, ambiguous := -1, false
		for _, folder := range i.paths[module] {
			if len(module) <= len(nested) && strings.Contains(folder, "/") {
				continue // the caller's repository has that nested module itself
			}
			dir := folder + strings.TrimPrefix(i.importPath, module)
			files := dirs[dir]
			first := slices.IndexFunc(files, func(file graph.FileNodeIdentity) bool {
				in, _ := goModuleOf(i.modules, file.RepoPrefix, dir)
				return in == folder && goImportableFile(file.FilePath)
			})
			if first < 0 || !crossWorkspaceEligible(lookup, workspace, fileCandidateWorkspaceID(files[first]), i.importPath) {
				continue
			}
			rank := 0
			if !strings.Contains(files[first].RepoPrefix, "@") {
				rank = 1
			}
			if rank > priority {
				match, priority, ambiguous = files[first], rank, false
			} else if rank == priority {
				ambiguous = true
			}
		}
		if priority >= 0 {
			return match, !ambiguous
		}
	}
	return none, false
}

func goImportableFile(filePath string) bool {
	return strings.HasSuffix(filePath, ".go") && !strings.HasSuffix(filePath, "_test.go")
}

// TakeDeferredGoModuleEdges drains only imports the cold shadow left pending.
func (r *Resolver) TakeDeferredGoModuleEdges() []*graph.Edge {
	r.deferredGoMu.Lock()
	defer r.deferredGoMu.Unlock()
	if r.deferGoModuleMisses {
		return nil // a global pass must not drain a shadow that has not published yet
	}
	edges := make([]*graph.Edge, 0, len(r.deferredGoEdges))
	for _, e := range r.deferredGoEdges {
		edges = append(edges, e)
	}
	r.deferredGoEdges = nil
	return edges
}

func (r *Resolver) noteDeferredGoModuleEdge(e *graph.Edge) {
	r.deferredGoMu.Lock()
	defer r.deferredGoMu.Unlock()
	if r.deferredGoEdges == nil {
		r.deferredGoEdges = make(map[graph.EdgeIdentity]*graph.Edge)
	}
	copy := *e
	copy.Meta = maps.Clone(e.Meta)
	r.deferredGoEdges[graph.EdgeIdentityFor(e)] = &copy
}

// refreshDeferredGoSources re-reads the argument edges that were deferred with
// a placeholder source. The pass replaces such a source once it resolves, and
// the later pass drops an edge whose source is no longer in the store.
func (r *Resolver) refreshDeferredGoSources() {
	type site struct {
		to, filePath string
		line         int
		kind         graph.EdgeKind
	}
	sites := make(map[site]struct{})
	var targets []string
	r.deferredGoMu.Lock()
	if r.deferGoModuleMisses {
		for identity := range r.deferredGoEdges {
			if !graph.PlaceholderSourceKind(identity.Kind) || !strings.Contains(identity.From, graph.UnresolvedMarker) {
				continue
			}
			delete(r.deferredGoEdges, identity)
			sites[site{identity.To, identity.FilePath, identity.Line, identity.Kind}] = struct{}{}
			targets = append(targets, identity.To)
		}
	}
	r.deferredGoMu.Unlock()
	if len(targets) == 0 {
		return
	}
	for _, edges := range r.graph.GetInEdgesByNodeIDs(targets) {
		for _, e := range edges {
			if _, deferred := sites[site{e.To, e.FilePath, e.Line, e.Kind}]; deferred {
				r.noteDeferredGoModuleEdge(e)
			}
		}
	}
}

// SetGoModuleReplacementLookup supplies immutable caller-local replacement restrictions.
func (r *Resolver) SetGoModuleReplacementLookup(lookup func() map[string][]GoModuleReplacement) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.goModuleReplacementLookup = lookup
}

// GoModuleReplacement restricts a caller's import to an exact in-checkout
// graph directory. An empty Directory refuses remote module-path binding.
type GoModuleReplacement struct {
	Module    string
	Directory string
}

func goModuleReplacementFor(replacements map[string][]GoModuleReplacement, caller, importPath string) (GoModuleReplacement, bool) {
	var selected GoModuleReplacement
	found := false
	for _, replacement := range replacements[caller] {
		module := replacement.Module
		if (module == "" || importPath == module || strings.HasPrefix(importPath, module+"/")) &&
			(!found || len(module) > len(selected.Module)) {
			selected, found = replacement, true
		}
	}
	if selected.Directory != "" {
		selected.Directory += strings.TrimPrefix(importPath, selected.Module)
	}
	return selected, found
}
