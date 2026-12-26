package resolver

import (
	"context"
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

// SetGoModules supplies root go.mod identities keyed by tracked repository
// prefix. Graph paths are relative to these roots, not to the module name.
func (r *Resolver) SetGoModules(modules map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.goModules = maps.Clone(modules)
	r.goModulePaths = indexGoModulePaths(modules)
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
			r.goModulePaths = indexGoModulePaths(modules)
		}
		r.goModules = modules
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
	if prefix := graph.RepoPrefixOfID(e.FilePath); r.goModules[prefix] != "" {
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
	replacement, replaced := goModuleReplacementFor(r.goModuleReplacements, callerRepo, importPath)
	match := goModulePreciseLocal(r.goModules, importPath, candidates, callerRepo, replacement.Directory)
	if match.node == nil && replaced {
		return false
	}
	if match.node == nil && r.pendingGoModuleExtern(e) {
		var remote []*graph.Node
		for _, candidate := range candidates {
			if candidate.RepoPrefix != callerRepo {
				remote = append(remote, candidate)
			}
		}
		match = goModuleCandidate(r.goModules, importPath, remote,
			callerRepo, candidateWorkspaceID(r.cachedGetNode(e.From)), r.crossWorkspaceLookup)
	} else if match.node == nil {
		match = goModuleCandidate(r.goModules, importPath, candidates,
			callerRepo, candidateWorkspaceID(r.cachedGetNode(e.From)), r.crossWorkspaceLookup)
	}
	if match.node == nil {
		return false
	}
	bindGoModuleEdge(e, match.node, match.proven, callerRepo, r.goModules[callerRepo], r.goModuleReplacements)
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
		if c.RepoPrefix == repo && c.Language == "go" && goPackageLevelKind(c.Kind) && r.dirFor(c.FilePath) == root && r.goPackageForNode(c) == name {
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

// relinkGoRootPackageUses links again the uses that a root package without a
// go.mod lost with a declaration. Only the import path ties such a use to the
// root folder, and the incoming leg looks for a name:
//
//   - Deleting a root file reads its importers again from source. That leaves
//     them at dep::<path>::<name>, a call at the external-call node of the path.
//   - Taking a declaration out of a root file parks them under the bare name,
//     with the path in go_selector.
//
// Each use is resolved from the extern form that a whole index resolves, and
// stays as it is unless that links it to a declaration. The caller runs this
// before it reads its frontier, which then holds the uses as this leaves them.
func (r *Resolver) relinkGoRootPackageUses(filePaths []string, stats *ResolveStats) {
	var saved []string
	for _, file := range filePaths {
		// A root file is <name>.go, in a prefixed graph <repository>/<name>.go.
		if strings.HasSuffix(file, ".go") && strings.Count(file, "/") <= 1 {
			saved = append(saved, file)
		}
	}
	if len(saved) == 0 {
		return
	}
	nodesByFile := r.graph.GetFileNodesByPaths(saved)
	specs := make(map[string]string)             // dep::<path>::<name> -> <path>::<name>
	calls := make(map[string]struct{})           // external-call::dep::<path>
	imported := make(map[string]map[string]bool) // repository -> import paths of its Go files
	rootRepos := make(map[string]struct{})
	var roots []string
	var declared []*graph.Node
	for _, file := range saved {
		nodes := nodesByFile[file]
		if len(nodes) == 0 || nodes[0] == nil {
			continue // deleted: its importers were read again from source
		}
		repo := nodes[0].RepoPrefix
		if r.goModules[repo] != "" || filePathDir(file) != goRootDir(repo) {
			continue
		}
		roots = append(roots, file)
		rootRepos[repo] = struct{}{}
		for _, n := range nodes {
			if n == nil || n.Language != "go" || n.Name == "" || !goPackageLevelKind(n.Kind) {
				continue
			}
			pkg := r.goPackageForNode(n)
			if pkg == "" || pkg == "main" {
				continue
			}
			declared = append(declared, n)
			paths, read := imported[repo]
			if !read {
				paths = make(map[string]bool)
				for _, imp := range graph.ReadRepoNodesByKindsWithMetaKey(r.graph, repo, "", []graph.NodeKind{graph.KindImport}, "path") {
					if importPath, _ := imp.Meta["path"].(string); imp.Language == "go" && importPath != "" {
						paths[importPath] = true
					}
				}
				imported[repo] = paths
			}
			for importPath := range paths {
				if importPath[strings.LastIndexByte(importPath, '/')+1:] == pkg {
					specs["dep::"+importPath+"::"+n.Name] = importPath + "::" + n.Name
					calls[externalCallPrefix+"dep::"+importPath] = struct{}{}
				}
			}
		}
	}
	if len(roots) == 0 {
		return
	}
	// Admit dep/external-call keys separately from unresolved::<name> keys so a
	// large bare-name bucket cannot starve dep relinking, and so the unresolved
	// key set matches the frontier's admission charge key.
	depKeys := make([]string, 0, len(specs)+len(calls))
	depKeys = append(depKeys, slices.Sorted(maps.Keys(specs))...)
	depKeys = append(depKeys, slices.Sorted(maps.Keys(calls))...)
	stubKeys := incomingStubKeys(slices.Values(declared), r.vanishedDeclarationKeys(roots, nodesByFile))
	if len(depKeys) == 0 && len(stubKeys) == 0 {
		return
	}
	var stored, probes []*graph.Edge
	collect := func(keys []string) {
		if len(keys) == 0 {
			return
		}
		inByKey, fact, err := graph.AdmitIncomingRowsBounded(context.Background(), r.graph.GetInEdgesByNodeIDs, keys, nil)
		recordIncomingAdmission(stats, keys, fact, err)
		if err != nil {
			logIncomingAdmissionRefusal(r.logger, "go_root_package", len(keys), fact, err)
			return
		}
		for _, key := range keys {
			for _, e := range inByKey[key] {
				if e == nil || e.To != key || !strings.HasSuffix(e.FilePath, ".go") {
					continue
				}
				spec := specs[key]
				_, call := calls[key]
				if call {
					target, _ := e.Meta["go_extern_target"].(string)
					spec = specs[target]
				} else if graph.IsUnresolvedTarget(key) {
					spec, _ = e.Meta[goSelectorMeta].(string)
					if !strings.HasSuffix(spec, "::"+graph.UnresolvedName(key)) {
						continue // parked under the name for another reason
					}
				}
				if spec == "" {
					continue
				}
				callerRepo := r.callerRepoPrefix(e)
				if _, inScope := rootRepos[callerRepo]; !inScope || r.goModules[callerRepo] != "" {
					continue
				}
				probe := *e
				probe.Meta = maps.Clone(e.Meta)
				if call {
					// As the call was before it moved to the node of its package.
					probe.Origin, probe.Confidence, probe.ConfidenceLabel = "", 0, ""
					delete(probe.Meta, "external_call")
					delete(probe.Meta, "go_extern_target")
				}
				// Re-prove go_selector during resolveEdge rather than carrying a stale value.
				delete(probe.Meta, goSelectorMeta)
				probe.To = graph.UnresolvedMarker + "extern::" + spec
				stored, probes = append(stored, e), append(probes, &probe)
			}
		}
	}
	collect(depKeys)
	collect(stubKeys)
	if len(probes) == 0 {
		return
	}
	if err := r.warmLookupCache(probes); err != nil {
		r.logger.Warn("resolver: lookup cache warm failed for Go root package relink", zap.Error(err))
		return
	}
	defer r.clearLookupCache()
	clear := r.buildPassIndexesForPending(probes)
	defer clear()
	var batch []graph.EdgeReindex
	var jobs []reindexJob
	for i, probe := range probes {
		stashed, prevTo := restubStash(probe)
		// The pass counts the links it writes, not the uses that stay as they are.
		oldTo, changed := r.resolveEdge(probe, &ResolveStats{})
		if !changed || graph.IsUnresolvedTarget(probe.To) || isSyntheticResolveTarget(probe.To) {
			continue
		}
		graph.RestoreRestubProvenance(probe)
		clearEdgeTerminal(probe)
		e := stored[i]
		reindex := graph.EdgeReindex{Edge: e, OldTo: e.To, OldKind: e.Kind}
		*e = *probe
		batch = append(batch, reindex)
		roundTrip := stashed && prevTo != "" && prevTo == e.To
		// oldTo is the extern form, which keeps the link out of the guard
		// against name-only guesses, as in a whole index.
		jobs = append(jobs, reindexJob{
			edge: e, oldTo: oldTo, oldKind: reindex.OldKind, newTo: e.To, kind: e.Kind,
			confidence: e.Confidence, origin: e.Origin,
			restubRoundTrip: roundTrip,
			parentRebind:    !roundTrip && concreteParentBinding(e),
		})
		stats.Resolved++
		stats.noteBound(e)
		if !roundTrip && e.FilePath != "" {
			if stats.ReboundFiles == nil {
				stats.ReboundFiles = make(map[string]struct{})
			}
			stats.ReboundFiles[e.FilePath] = struct{}{}
		}
	}
	r.applyIncrementalReindexesLocked(batch, jobs, stats)
}

func goModulePreciseLocal(modules map[string]string, importPath string, candidates []*graph.Node, callerRepo, replacementDir string) goModuleMatch {
	ownModule := modules[callerRepo]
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
		return goModuleMatch{node: exact, proven: exactCount == 1}
	}
	if fallback != nil {
		return goModuleMatch{node: fallback}
	}
	return goModuleMatch{}
}

func goModuleCandidate(modules map[string]string, importPath string, candidates []*graph.Node, callerRepo, sourceWS string, lookup CrossWorkspaceDepLookup) goModuleMatch {
	if match := goModulePreciseLocal(modules, importPath, candidates, callerRepo, ""); match.node != nil {
		return match
	}
	var match *graph.Node
	longest := 0
	ambiguous := false
	priority := -1
	for _, c := range candidates {
		if (c.Language != "" && c.Language != "go") || (c.Kind != graph.KindFunction && c.Kind != graph.KindType && c.Kind != graph.KindInterface) || goExternalTestPackage(c.FilePath, nodeGoPackage(c)) {
			continue // a package selector does not name a receiver method or an external *_test package
		}
		module := modules[c.RepoPrefix]
		if module == "" || (importPath != module && !strings.HasPrefix(importPath, module+"/")) {
			continue
		}
		wantDir := c.RepoPrefix + strings.TrimPrefix(importPath, module)
		if filePathDir(c.FilePath) != wantDir || !crossWorkspaceEligible(lookup, sourceWS, candidateWorkspaceID(c), importPath) {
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
	callerRepo := r.callerRepoPrefix(e)
	candidates, err := r.cachedFindExternNodesByName(funcName, e)
	if err != nil {
		r.logger.Warn("resolver: preserved Go selector candidate lookup failed",
			zap.String("selector", spec), zap.Error(err))
		if r.goModules[callerRepo] == "" {
			stats.Unresolved++
			return true
		}
		return false
	}
	probe := *e
	probe.To = graph.UnresolvedMarker + "extern::" + spec
	gate := r.goImportGateForEdge(&probe, importPath)
	if !r.resolveGoModuleExtern(&probe, importPath, callerRepo, gate.filterNodes(candidates), stats) {
		if r.goModules[callerRepo] == "" {
			// A package-qualified selector in a go.mod-less repo must stay
			// parked until its package declares the symbol again; falling
			// through to bare-name matching would hijack it to another package.
			stats.Unresolved++
			return true
		}
		return false
	}
	*e = probe
	return true
}

// Index module paths once per snapshot; import lookups depend only on path depth.
// Each path lists the repositories whose root go.mod declares it.
type goModulePathIndex map[string][]string

func indexGoModulePaths(modules map[string]string) goModulePathIndex {
	paths := make(goModulePathIndex, len(modules))
	for repo, module := range modules {
		if module != "" {
			paths[module] = append(paths[module], repo)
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
	dir, module := filePathDir(file.FilePath), i.modules[file.RepoPrefix]
	if module == "" || dir == i.importPath {
		return true
	}
	base, _, _ := gomodule.SplitPathVersion(module)
	rest, within := strings.CutPrefix(i.importPath, base)
	return within && !i.replaced && dir == file.RepoPrefix+rest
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
	own := i.modules[i.callerRepo]
	for module := i.paths.longest(i.importPath); module != "" && module != own; module = i.paths.longest(path.Dir(module)) {
		var match graph.FileNodeIdentity
		priority, ambiguous := -1, false
		for _, repo := range i.paths[module] {
			files := dirs[repo+strings.TrimPrefix(i.importPath, module)]
			first := slices.IndexFunc(files, func(file graph.FileNodeIdentity) bool {
				return file.RepoPrefix == repo && goImportableFile(file.FilePath)
			})
			if first < 0 || !crossWorkspaceEligible(lookup, workspace, fileCandidateWorkspaceID(files[first]), i.importPath) {
				continue
			}
			rank := 0
			if !strings.Contains(repo, "@") {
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
