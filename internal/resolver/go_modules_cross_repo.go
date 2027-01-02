package resolver

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

func (cr *CrossRepoResolver) SetGoModules(modules map[string]string) {
	cr.goModules = maps.Clone(modules)
	cr.goModulePaths, cr.goModuleRepos = indexGoModulePaths(modules), indexGoModuleRepos(modules)
}

func (cr *CrossRepoResolver) resolveGoExtern(e *graph.Edge, spec string, stats *CrossRepoStats) (demotedGoFile string) {
	sep := strings.LastIndex(spec, "::")
	if sep < 0 || !strings.HasSuffix(e.FilePath, ".go") {
		stats.Unresolved++
		return ""
	}
	caller := cr.callerRepoPrefix(e)
	if caller == "" {
		caller = cr.goModuleRepos.recording(e)
	}
	match := cr.goModuleVersion(e, spec[:sep], cr.cachedFindNodesByName(spec[sep+2:]), caller, cr.callerWorkspaceID(e))
	if match.open {
		stats.Unresolved++
		return ""
	}
	if match.node == nil {
		if isStdlibLike(spec[:sep]) && !trackedGoImport(cr.goModulePaths, spec[:sep]) {
			e.To = graph.StubID(caller, graph.StubKindStdlib, spec[:sep], spec[sep+2:])
		} else {
			e.To = "dep::" + spec
			if e.Meta != nil && e.Meta["go_import"] != nil && e.FilePath != "" {
				demotedGoFile = e.FilePath
			}
		}
		if e.Meta != nil {
			e.Meta = maps.Clone(e.Meta)
		}
		graph.RestoreRestubProvenance(e)
		delete(e.Meta, "go_import")
		delete(e.Meta, "npm_import")
		stats.Unresolved++
		return demotedGoFile
	}
	if e.Meta != nil {
		e.Meta = maps.Clone(e.Meta)
	}
	bindGoModuleEdge(e, match.node, match.proven, caller, cr.goModules[caller], cr.goModuleReplacements)
	stats.Resolved++
	if e.CrossRepo {
		stats.CrossRepoEdges++
		stats.ByRepo[match.node.RepoPrefix]++
	}
	return ""
}

// GoModuleDepRetry remembers the last completed legacy-terminal sweep for a
// store's module/config revision. MultiIndexer shares it across pass objects.
type GoModuleDepRetry struct {
	mu           sync.Mutex
	modules      map[string]string
	replacements map[string][]GoModuleReplacement
	revision     uint64
	complete     bool
	pending      map[graph.EdgeIdentity]*graph.Edge
}

func (cr *CrossRepoResolver) SetGoModuleDepRetry(state *GoModuleDepRetry, revision uint64) {
	cr.goModuleRetry, cr.goModuleRevision = state, revision
}

// retryGoModuleDeps visits only external terminals, filters by tracked module
// identity, and bounds mutation batches. Symbol lookup is memoized per batch.
func (cr *CrossRepoResolver) retryGoModuleDeps(ctx context.Context, stats *CrossRepoStats) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(cr.goModules) == 0 && cr.goModuleRetry == nil {
		return nil
	}
	if cr.goModuleRetry == nil {
		cr.goModuleRetry = &GoModuleDepRetry{}
	}
	state := cr.goModuleRetry
	state.mu.Lock()
	previous := maps.Clone(state.modules)
	seedBindings := !state.complete
	if seedBindings && len(cr.goModules) == 0 {
		seedBindings = false
		for _, repo := range cr.knownRepoPrefixes() {
			if len(graph.ReadRepoFilePaths(cr.graph, repo, "", []string{"go"}, nil)) > 0 {
				seedBindings = true // persisted bindings survive removal of every go.mod
				break
			}
		}
	}
	changedReplacements := !maps.EqualFunc(state.replacements, cr.goModuleReplacements, slices.Equal[[]GoModuleReplacement])
	state.mu.Unlock()
	if seedBindings || (changedReplacements && len(cr.goModules) > 0) || !maps.Equal(previous, cr.goModules) {
		if seedBindings || changedReplacements {
			previous = nil
		}
		if err := cr.recheckGoModuleBindings(ctx, previous, stats); err != nil {
			return err
		}
	}
	state.mu.Lock()
	pending := state.pending
	state.pending = nil
	state.mu.Unlock()
	var deferred []*graph.Edge
	for _, edge := range pending {
		deferred = append(deferred, edge)
		if len(deferred) == externalCallMutationChunk {
			cr.resolveGoModuleEdgesLocked(deferred, stats)
			deferred = deferred[:0]
		}
	}
	cr.resolveGoModuleEdgesLocked(deferred, stats)
	state.mu.Lock()
	defer state.mu.Unlock()
	if len(cr.goModules) == 0 {
		state.modules, state.revision, state.complete = maps.Clone(cr.goModules), cr.goModuleRevision, true
		state.replacements = maps.Clone(cr.goModuleReplacements)
		return nil
	}
	if state.complete && state.revision == cr.goModuleRevision && maps.Equal(state.modules, cr.goModules) && !changedReplacements {
		return nil
	}
	var batch []graph.EdgeReindex
	originals := make(map[graph.EdgeIdentity]*graph.Edge)
	restoreByPtr := make(map[*graph.Edge]graph.Edge)
	names := make(map[string][]*graph.Node)
	imports := make(map[string]bool)
	admitted := make(map[[3]string]bool)
	repos := make(map[string]goModuleRepoFacts)
	flush := func() {
		if len(batch) > 0 {
			if !cr.applyGoModuleReindexes(batch, stats) {
				cr.logger.Warn("Go module terminal batch dropped; queued for a later module pass")
				cr.noteGoModuleRefusalLocked(batch)
				if cr.passReindexMaxWait > 0 && stats != nil {
					stats.WriteRefused = true
				}
				for _, row := range batch {
					if orig, ok := restoreByPtr[row.Edge]; ok {
						*row.Edge = orig
					}
				}
				if state.pending == nil {
					state.pending = make(map[graph.EdgeIdentity]*graph.Edge)
				}
				maps.Copy(state.pending, originals)
			}
			batch = nil
			clear(originals)
			clear(restoreByPtr)
		}
		clear(names)
		clear(imports)
		clear(admitted)
	}
	collect := externalCallCandidateEdges(cr.graph)
	collect(func(row externalCallCandidate) bool {
		if ctx.Err() != nil {
			return false
		}
		e := row.edge
		if resolutionExempt(e) || !strings.HasSuffix(e.FilePath, ".go") {
			return true
		}
		spec := goModuleEdgeSpec(e)
		sep := strings.LastIndex(spec, "::")
		if sep < 0 {
			return true
		}
		importPath := spec[:sep]
		tracked, known := imports[importPath]
		if !known {
			tracked = trackedGoImport(cr.goModulePaths, importPath)
			imports[importPath] = tracked
		}
		if len(imports) >= externalCallMutationChunk {
			flush()
		}
		if !tracked {
			return true
		}
		source := row.source
		if source == nil {
			source = cr.graph.GetNode(e.From)
		}
		caller := ""
		if source != nil {
			caller = source.RepoPrefix
		}
		if caller == "" {
			caller = cr.goModuleRepos.recording(e)
		}
		key := [3]string{importPath, caller, candidateWorkspaceID(source)}
		admits, known := admitted[key]
		if !known {
			admits = cr.goModuleTrackedPackageAdmits(importPath, source, repos)
			admitted[key] = admits
		}
		if admits {
			cr.noteGoModuleSourceFile(e)
		}
		name := spec[sep+2:]
		candidates, ok := names[name]
		if !ok {
			candidates = cr.graph.FindNodesByName(name)
			names[name] = candidates
		}
		match := cr.goModuleVersion(e, spec[:sep], candidates, caller, candidateWorkspaceID(source))
		if match.node != nil {
			original := *e
			original.Meta = maps.Clone(e.Meta)
			originals[graph.EdgeIdentityFor(e)] = &original
			restored := original
			restored.Meta = maps.Clone(e.Meta)
			restoreByPtr[e] = restored
			oldTo := e.To
			bindGoModuleEdge(e, match.node, match.proven, caller, cr.goModules[caller], cr.goModuleReplacements)
			delete(e.Meta, "external_call")
			delete(e.Meta, "go_extern_target")
			batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
			stats.Resolved++
			if e.CrossRepo {
				stats.CrossRepoEdges++
				stats.ByRepo[match.node.RepoPrefix]++
			}
		}
		if len(batch) >= externalCallMutationChunk || len(names) >= externalCallMutationChunk {
			flush()
		}
		return true
	})
	flush()
	if err := ctx.Err(); err != nil {
		return err
	}
	state.modules, state.revision, state.complete = maps.Clone(cr.goModules), cr.goModuleRevision, true
	state.replacements = maps.Clone(cr.goModuleReplacements)
	return nil
}

// goModuleIncomingEdges probes only package-qualified placeholders owned by the
// changed Go definitions. Bare-name frontier keys cannot find these imports.
func (cr *CrossRepoResolver) goModuleIncomingEdges(nodesByFile map[string][]*graph.Node, definitionFiles []string) []*graph.Edge {
	edges, fact, err := cr.goModuleIncomingEdgesBounded(nodesByFile, definitionFiles, nil)
	logIncomingAdmissionRefusal(cr.logger, "go_module_incoming", fact.Keys, fact, err)
	return edges
}

func (cr *CrossRepoResolver) goModuleIncomingEdgesBounded(nodesByFile map[string][]*graph.Node, definitionFiles []string, budget *graph.IncomingSourceBudget) ([]*graph.Edge, graph.IncomingSourceAdmission, error) {
	if len(cr.goModules) == 0 {
		return nil, graph.IncomingSourceAdmission{}, nil
	}
	keys := make(map[string]struct{})
	providers := make(map[string][]*graph.Node)
	synthetic := make(map[string][]*graph.Node)
	for _, file := range definitionFiles {
		for _, n := range nodesByFile[file] {
			if n == nil || n.Language != "go" || n.Name == "" || (n.Kind != graph.KindFunction && n.Kind != graph.KindType && n.Kind != graph.KindInterface) {
				continue
			}
			dir := filePathDir(n.FilePath)
			folder, module := goModuleOf(cr.goModules, n.RepoPrefix, dir)
			if module == "" || (dir != n.RepoPrefix && !strings.HasPrefix(dir, n.RepoPrefix+"/")) {
				continue
			}
			spec := module + strings.TrimPrefix(dir, folder) + "::" + n.Name
			providers[spec] = append(providers[spec], n)
			keys[graph.UnresolvedMarker+"extern::"+spec] = struct{}{}
			keys["dep::"+spec] = struct{}{}
			terminal := externalCallPrefix + "dep::" + module + strings.TrimPrefix(dir, folder)
			synthetic[terminal] = append(synthetic[terminal], n)
		}
	}
	var ids []string
	for key := range keys {
		ids = append(ids, key)
	}
	for key := range synthetic {
		ids = append(ids, key)
	}
	var edges []*graph.Edge
	sources := make(map[string]*graph.Node)
	var incomingByID map[string][]*graph.Edge
	var fact graph.IncomingSourceAdmission
	if budget == nil {
		incomingByID = cr.graph.GetInEdgesByNodeIDs(ids)
	} else {
		var err error
		incomingByID, fact, err = graph.AdmitIncomingRowsBounded(context.Background(), cr.graph.GetInEdgesByNodeIDs, ids, budget)
		if err != nil {
			return nil, fact, err
		}
	}
	sourceOf := func(id string) *graph.Node {
		source, known := sources[id]
		if !known {
			source = cr.cachedGetNode(id)
			sources[id] = source
		}
		return source
	}
	for _, incoming := range incomingByID {
		for _, e := range incoming {
			if strings.HasPrefix(e.To, externalCallPrefix) {
				importPath := strings.TrimPrefix(e.To, externalCallPrefix+"dep::")
				if cr.goModuleProvidersAdmit(importPath, sourceOf(e.From), synthetic[e.To]) {
					cr.noteGoModuleSourceFile(e)
				}
				target, _ := e.Meta["go_extern_target"].(string)
				if _, wanted := keys[target]; !wanted {
					continue
				}
			}
			spec := goModuleEdgeSpec(e)
			sep := strings.LastIndex(spec, "::")
			if sep < 0 {
				continue
			}
			source := sourceOf(e.From)
			for _, provider := range providers[spec] {
				if crossWorkspaceEligible(cr.crossWorkspaceLookup, candidateWorkspaceID(source), candidateWorkspaceID(provider), spec[:sep]) {
					edges = append(edges, e)
					break
				}
			}
		}
	}
	return edges, fact, nil
}

// applyGoModuleReindexes never publishes derived work for a dropped batch.
func (cr *CrossRepoResolver) applyGoModuleReindexes(batch []graph.EdgeReindex, stats *CrossRepoStats) bool {
	if len(batch) == 0 {
		return true
	}
	if !cr.applyReindexEdges(batch) {
		return false
	}
	cr.removeRetargetedGoModuleParallels(batch)
	DetectCrossRepoEdgesForReindexes(cr.graph, batch)
	if !cr.moveGoModuleSources(batch) {
		cr.noteGoModuleRefusalLocked(batch)
		if stats != nil {
			stats.WriteRefused = true
		}
	}
	for _, row := range batch {
		cr.noteRetargetedCall(row.Edge)
		cr.noteDemotedGoModuleCall(row.Edge)
	}
	return true
}

// moveGoModuleSources moves the dataflow edges that wait for the references in
// batch. A refused write is kept for a retry and reported as false.
//
// Provider restubs park returned-value sources on the bare symbol, while the
// call retains its package-qualified import, even as a terminal. Those of a
// replaced repository wait on the import, and on dep:: while it is untracked.
func (cr *CrossRepoResolver) moveGoModuleSources(batch []graph.EdgeReindex) bool {
	sourceReindexes := slices.Clone(batch)
	for _, row := range batch {
		if isSyntheticResolveTarget(row.Edge.To) {
			continue
		}
		spec := goModuleEdgeSpec(row.Edge)
		sep := strings.LastIndex(spec, "::")
		if sep < 0 {
			continue
		}
		var waiting []string
		if row.Edge.Kind == graph.EdgeCalls {
			waiting = append(waiting, graph.UnresolvedMarker+spec[sep+2:])
		}
		// A reference on a terminal can have left its sources on the way there.
		if !graph.IsUnresolvedTarget(row.OldTo) {
			waiting = append(waiting, graph.UnresolvedMarker+"extern::"+spec, "dep::"+spec)
		}
		for _, from := range waiting {
			if from != row.OldTo {
				sourceReindexes = append(sourceReindexes, graph.EdgeReindex{Edge: row.Edge, OldTo: from})
			}
		}
	}
	if cr.goModuleWaiting != nil {
		cr.goModuleWaiting.noteRetargeted(batch)
	}
	if _, ok := reconcilePlaceholderSourcesWithWindow(cr.graph, cr.goModuleWaiting, sourceReindexes, cr.passReindexMaxWait); !ok {
		cr.placeholderSrcIdx.retainRepoints(repointsFromReindexes(sourceReindexes, cr.inMemoryRepoForEdge))
		return false
	}
	return true
}

// ResolveDeferredGoModuleEdges needs no directory, dependency or whole-repo frontier.
// Each bounded batch releases the shared resolve lock before the next one starts.
func (cr *CrossRepoResolver) ResolveDeferredGoModuleEdges(edges []*graph.Edge) error {
	_, err := cr.ResolveDeferredGoModuleEdgesChanged(edges)
	return err
}

// ResolveDeferredGoModuleEdgesChanged resolves deferred Go module edges and
// reports whether any edge was rebound or demoted. Best-effort callers rely on
// refused batches staying queued for retry while committed work finalizes.
func (cr *CrossRepoResolver) ResolveDeferredGoModuleEdgesChanged(edges []*graph.Edge) (bool, error) {
	res, err := cr.ResolveDeferredGoModuleEdgesForScope(edges, "")
	return res.Mutated, err
}

// ResolveDeferredGoModuleEdgesForScope resolves deferred Go module edges and
// returns a repository-scoped outcome (committed, refused, still owed) without
// aborting early on refused batches.
func (cr *CrossRepoResolver) ResolveDeferredGoModuleEdgesForScope(edges []*graph.Edge, scopeRepo string) (GoModulePassResult, error) {
	stats := &CrossRepoStats{ByRepo: make(map[string]int)}
	tracker := cr.newGoModuleScopeTracker(scopeRepo)
	// Binding lib.Get() in lib.Do(lib.Get()) replaces the source of the argument
	// edge into lib.Do. A later batch would not find that edge any more, so a
	// batch never splits the edges of one line.
	byLine := func(a, b *graph.Edge) int {
		return cmp.Or(strings.Compare(a.FilePath, b.FilePath), cmp.Compare(a.Line, b.Line))
	}
	slices.SortFunc(edges, byLine)
	// Each batch looks up the dataflow edges that wait at its lines by source and
	// line, which also reads those of all other files. For more than one batch,
	// list them once instead.
	var waiting *placeholderSourceIndex
	if len(edges) > externalCallMutationChunk {
		waiting = &placeholderSourceIndex{}
	}
	for start, end := 0, 0; start < len(edges); start = end {
		end = min(start+externalCallMutationChunk, len(edges))
		for end < len(edges) && byLine(edges[end-1], edges[end]) == 0 {
			end++
		}
		cr.mu.Lock()
		prev := cr.goModuleScope
		cr.goModuleScope = tracker
		cr.goModuleWaiting = waiting
		cr.resolveGoModuleEdgesLocked(edges[start:end], stats)
		cr.goModuleWaiting = nil
		cr.goModuleScope = prev
		cr.mu.Unlock()
	}
	return GoModulePassResult{
		Mutated:         stats.Mutated(),
		Refused:         tracker.refused || stats.WriteRefused,
		RefusedForScope: tracker.refusedForScope,
		StillOwed:       cr.goModuleRetry.HasPendingForScope(scopeRepo, tracker.modules...),
	}, nil
}

// ResolveDeferredGoModuleEdgeIdentities refetches only current exact rows.
// The shared lookup retains its optional-finder and wrapper fallback checks.
func (cr *CrossRepoResolver) ResolveDeferredGoModuleEdgeIdentities(identities []graph.EdgeIdentity) error {
	for start := 0; start < len(identities); start += 512 {
		page := identities[start:min(start+512, len(identities))]
		current := findFrameworkEdgesByIdentities(cr.graph, page)
		edges := make([]*graph.Edge, 0, len(current))
		for _, edge := range current {
			edges = append(edges, edge)
		}
		if err := cr.ResolveDeferredGoModuleEdges(edges); err != nil {
			return err
		}
	}
	return nil
}

func goModuleEdgeSpec(e *graph.Edge) string {
	if spec, ok := e.Meta["go_import"].(string); ok && spec != "" {
		return spec
	}
	target := e.To
	if strings.HasPrefix(target, externalCallPrefix) {
		target, _ = e.Meta["go_extern_target"].(string)
	}
	switch {
	case strings.HasPrefix(graph.UnresolvedName(target), "extern::"):
		return strings.TrimPrefix(graph.UnresolvedName(target), "extern::")
	case strings.HasPrefix(target, "dep::"):
		return strings.TrimPrefix(target, "dep::")
	case graph.IsStdlibStub(target):
		return graph.StubRest(target)
	default:
		return ""
	}
}

func (cr *CrossRepoResolver) resolveGoModuleEdgesLocked(edges []*graph.Edge, stats *CrossRepoStats) {
	var batch []graph.EdgeReindex
	names := make(map[[2]string][]*graph.Node)
	sources := make(map[string]*graph.Node)
	targetRepos := make(map[string]string)
	originals := make(map[graph.EdgeIdentity]*graph.Edge)
	for _, e := range edges {
		if e == nil || resolutionExempt(e) || !strings.HasSuffix(e.FilePath, ".go") {
			continue
		}
		spec := goModuleEdgeSpec(e)
		sep := strings.LastIndex(spec, "::")
		if sep < 0 {
			continue
		}
		cr.noteGoModuleSourceFile(e)
		source, known := sources[e.From]
		if !known {
			source = cr.cachedGetNode(e.From)
			sources[e.From] = source
		}
		caller := ""
		if source != nil {
			caller = source.RepoPrefix
		}
		if caller == "" {
			caller = cr.goModuleRepos.recording(e)
		}
		key := [2]string{spec[sep+2:], caller}
		candidates, known := names[key]
		if !known {
			candidates = cr.cachedFindNodesByName(key[0])
			names[key] = candidates
		}
		match := cr.goModuleVersion(e, spec[:sep], candidates, caller, candidateWorkspaceID(source))
		copy := *e
		copy.Meta = maps.Clone(e.Meta)
		if match.node != nil {
			targetRepos[match.node.ID] = match.node.RepoPrefix
			bindGoModuleEdge(&copy, match.node, match.proven, caller, cr.goModules[caller], cr.goModuleReplacements)
		} else {
			if !graph.IsUnresolvedTarget(e.To) && e.Meta["go_import"] == nil {
				continue
			}
			copy.CrossRepo, copy.Confidence, copy.ConfidenceLabel, copy.Origin, copy.Tier = false, 0, "", "", ""
			if match.open {
				copy.To = graph.UnresolvedMarker + "extern::" + spec
			} else if isStdlibLike(spec[:sep]) && !trackedGoImport(cr.goModulePaths, spec[:sep]) {
				copy.To = graph.StubID(caller, graph.StubKindStdlib, spec[:sep], spec[sep+2:])
			} else {
				copy.To = "dep::" + spec
				cr.noteDemotedGoModuleCall(&copy)
			}
			graph.RestoreRestubProvenance(&copy)
			delete(copy.Meta, "go_import")
			delete(copy.Meta, "npm_import")
		}
		if copy.To == e.To {
			continue
		}
		original := *e
		original.Meta = maps.Clone(e.Meta)
		originals[graph.EdgeIdentityFor(e)] = &original
		delete(copy.Meta, "external_call")
		delete(copy.Meta, "go_extern_target")
		batch = append(batch, graph.EdgeReindex{Edge: &copy, OldTo: e.To, RefreshIdentity: true, OldFilePath: e.FilePath, OldLine: e.Line})
	}
	batch = cr.filterLiveReindex(batch)
	if !cr.applyGoModuleReindexes(batch, stats) {
		cr.logger.Warn("Go module rebind batch dropped; queued for a later module pass")
		cr.noteGoModuleRefusalLocked(batch)
		if cr.passReindexMaxWait > 0 && stats != nil {
			stats.WriteRefused = true
		}
		if cr.goModuleRetry == nil {
			cr.goModuleRetry = &GoModuleDepRetry{}
		}
		cr.goModuleRetry.mu.Lock()
		if cr.goModuleRetry.pending == nil {
			cr.goModuleRetry.pending = make(map[graph.EdgeIdentity]*graph.Edge)
		}
		maps.Copy(cr.goModuleRetry.pending, originals)
		cr.goModuleRetry.mu.Unlock()
		return
	}
	if stats == nil {
		return
	}
	if len(batch) > 0 {
		stats.mutated = true
	}
	for _, row := range batch {
		if isSyntheticResolveTarget(row.Edge.To) {
			stats.Unresolved++
			continue
		}
		stats.Resolved++
		if row.Edge.CrossRepo {
			stats.CrossRepoEdges++
			stats.ByRepo[targetRepos[row.Edge.To]]++
		}
	}
}

// RetryGoModuleDeps is the revision-keyed migration used after publishing a module.
func (cr *CrossRepoResolver) RetryGoModuleDeps(ctx context.Context) error {
	_, err := cr.RetryGoModuleDepsChanged(ctx)
	return err
}

// RetryGoModuleDepsChanged runs RetryGoModuleDeps and reports whether any edge
// changed. Best-effort callers retain refused batches in GoModuleDepRetry
// without turning them into an early error.
func (cr *CrossRepoResolver) RetryGoModuleDepsChanged(ctx context.Context) (bool, error) {
	res, err := cr.RetryGoModuleDepsForScope(ctx, "")
	return res.Mutated, err
}

// RetryGoModuleDepsForScope runs RetryGoModuleDeps and returns a
// repository-scoped outcome (committed, refused, still owed) without aborting
// best-effort work for other repositories.
func (cr *CrossRepoResolver) RetryGoModuleDepsForScope(ctx context.Context, scopeRepo string) (GoModulePassResult, error) {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	stats := &CrossRepoStats{ByRepo: make(map[string]int)}
	tracker := cr.newGoModuleScopeTracker(scopeRepo)
	prev := cr.goModuleScope
	cr.goModuleScope = tracker
	err := cr.retryGoModuleDeps(ctx, stats)
	cr.goModuleScope = prev
	return GoModulePassResult{
		Mutated:         stats.Mutated(),
		Refused:         tracker.refused || stats.WriteRefused,
		RefusedForScope: tracker.refusedForScope,
		StillOwed:       cr.goModuleRetry.HasPendingForScope(scopeRepo, tracker.modules...),
	}, err
}

// ResolveGoModuleIncomingForRepo probes exact targets for the provider's definitions.
// Reindexing has no changed-symbol receipt, so stream only its definition IDs and
// hydrate at most one batch; never load the repository's nodes or edges as a set.
func (cr *CrossRepoResolver) ResolveGoModuleIncomingForRepo(repo string) error {
	_, err := cr.ResolveGoModuleIncomingForRepoChanged(repo)
	return err
}

// ResolveGoModuleIncomingForRepoChanged probes exact targets for repo's
// definitions and reports whether any incoming edge changed.
func (cr *CrossRepoResolver) ResolveGoModuleIncomingForRepoChanged(repo string) (bool, error) {
	res, err := cr.ResolveGoModuleIncomingForScope(repo)
	return res.Mutated, err
}

// ResolveGoModuleIncomingForScope probes exact targets for repo's definitions
// and returns a repository-scoped outcome (committed, refused, still owed).
func (cr *CrossRepoResolver) ResolveGoModuleIncomingForScope(repo string) (GoModulePassResult, error) {
	var total GoModulePassResult
	declared := goModulesIn(cr.goModules, repo)
	if len(declared) == 0 {
		return total, nil
	}
	var ids []string
	flush := func() error {
		nodes := cr.graph.GetNodesByIDs(ids)
		byFile := make(map[string][]*graph.Node)
		var files []string
		for _, n := range nodes {
			if n == nil {
				continue
			}
			if _, exists := byFile[n.FilePath]; !exists {
				files = append(files, n.FilePath)
			}
			byFile[n.FilePath] = append(byFile[n.FilePath], n)
		}
		edges := cr.goModuleIncomingEdges(byFile, files)
		ids = ids[:0]
		batchRes, err := cr.ResolveDeferredGoModuleEdgesForScope(edges, repo)
		total.Merge(batchRes)
		return err
	}
	for n := range graph.RepoNodeIdentitiesSeq(cr.graph, []string{repo}, graph.KindFunction, graph.KindType, graph.KindInterface) {
		ids = append(ids, n.ID)
		if len(ids) == externalCallMutationChunk {
			if err := flush(); err != nil {
				return total, err
			}
		}
	}
	if len(ids) > 0 {
		if err := flush(); err != nil {
			return total, err
		}
	}
	total.StillOwed = cr.goModuleRetry.HasPendingForScope(repo, declared...)
	return total, nil
}

// Re-check only marked incoming calls into providers affected by identity edits.
// The compact definition stream avoids loading a whole repo's nodes or edges.
func (cr *CrossRepoResolver) recheckGoModuleBindings(ctx context.Context, previous map[string]string, stats *CrossRepoStats) error {
	changed := make(map[string]bool)
	for folder, module := range previous {
		if cr.goModules[folder] != module {
			changed[module] = true
			changed[cr.goModules[folder]] = true
		}
	}
	for folder, module := range cr.goModules {
		if previous[folder] != module {
			changed[module] = true
			changed[previous[folder]] = true
		}
	}
	var repos []string
	if previous == nil {
		repos = cr.knownRepoPrefixes()
	}
	for folder, module := range previous {
		for path := range changed {
			if path != "" && (module == path || strings.HasPrefix(path, module+"/") || strings.HasPrefix(module, path+"/")) {
				if repo, _, _ := strings.Cut(folder, "/"); !slices.Contains(repos, repo) {
					repos = append(repos, repo)
				}
				break
			}
		}
	}
	if len(repos) == 0 {
		return ctx.Err()
	}
	var ids []string
	flush := func() {
		var edges []*graph.Edge
		for _, incoming := range cr.graph.GetInEdgesByNodeIDs(ids) {
			for _, e := range incoming {
				if e.Meta["go_import"] == nil || resolutionExempt(e) {
					continue
				}
				edges = append(edges, e)
				if len(edges) == externalCallMutationChunk {
					cr.resolveGoModuleEdgesLocked(edges, stats)
					edges = edges[:0]
				}
			}
		}
		cr.resolveGoModuleEdgesLocked(edges, stats)
		ids = ids[:0]
	}
	for n := range graph.RepoNodeIdentitiesSeq(cr.graph, repos, graph.KindFunction, graph.KindType, graph.KindInterface) {
		if err := ctx.Err(); err != nil {
			return err
		}
		ids = append(ids, n.ID)
		if len(ids) == externalCallMutationChunk {
			flush()
		}
	}
	if len(ids) > 0 {
		flush()
	}
	return ctx.Err()
}

// SetGoModuleReplacements supplies caller-local replacement restrictions.
func (cr *CrossRepoResolver) SetGoModuleReplacements(replacements map[string][]GoModuleReplacement) {
	cr.goModuleReplacements = replacements
}

func (cr *CrossRepoResolver) goModuleCandidate(importPath string, candidates []*graph.Node, caller, workspace string) goModuleMatch {
	replacement, replaced := goModuleReplacementFor(cr.goModuleReplacements, caller, importPath)
	if match := goModulePreciseLocal(cr.goModules, cr.goModulePaths, importPath, candidates, caller, replacement.Directory); match.node != nil {
		return match
	}
	if replaced {
		return goModuleMatch{}
	}
	return goModuleCandidate(cr.goModules, cr.goModulePaths, importPath, candidates, caller, workspace, cr.crossWorkspaceLookup)
}

// goModuleVersion is goModuleCandidate for the reference e, with the version of
// the function that it means.
func (cr *CrossRepoResolver) goModuleVersion(e *graph.Edge, importPath string, candidates []*graph.Node, caller, workspace string) goModuleMatch {
	match := cr.goModuleCandidate(importPath, candidates, caller, workspace)
	if match.node == nil {
		return match
	}
	return match.version(cr.goVersionFor(e, match.node, candidates))
}

// A module-map demotion does not evict either file, so its old parallel survives
// ordinary eviction cleanup. Edge identity includes the caller file and line.
func (cr *CrossRepoResolver) removeRetargetedGoModuleParallels(batch []graph.EdgeReindex) {
	var sites []graph.EdgeSite
	for _, row := range batch {
		if goModuleEdgeSpec(row.Edge) == "" || row.OldTo == row.Edge.To {
			continue
		}
		if kind, ok := graph.CrossRepoKindFor(row.Edge.Kind); ok {
			sites = append(sites, graph.EdgeSite{From: row.Edge.From, Line: row.Edge.Line, Kind: kind})
		}
	}
	if len(sites) == 0 {
		return
	}
	candidates := cr.graph.GetEdgeCandidates(nil, sites)
	var obsolete []*graph.Edge
	for _, row := range batch {
		e := row.Edge
		kind, ok := graph.CrossRepoKindFor(e.Kind)
		if !ok || goModuleEdgeSpec(e) == "" || row.OldTo == e.To {
			continue
		}
		for _, parallel := range candidates.Site(e.From, e.Line, kind) {
			if parallel.To == row.OldTo && parallel.FilePath == e.FilePath {
				obsolete = append(obsolete, parallel)
			}
		}
	}
	graph.RemoveEdgesExact(cr.graph, obsolete)
}

// resolveGoExtern also runs in parallel pass workers; cr.mu alone does not
// serialize their demotion records.
func (cr *CrossRepoResolver) noteDemotedGoModuleCall(e *graph.Edge) {
	if !strings.HasPrefix(e.To, "dep::") || e.Meta["go_import"] == nil || e.FilePath == "" {
		return
	}
	cr.noteDemotedGoModuleFile(e.FilePath)
}

func (cr *CrossRepoResolver) noteDemotedGoModuleFile(file string) {
	if file == "" {
		return
	}
	cr.goModuleDemotedMu.Lock()
	defer cr.goModuleDemotedMu.Unlock()
	if cr.goModuleDemotedFiles == nil {
		cr.goModuleDemotedFiles = make(map[string]struct{})
	}
	cr.goModuleDemotedFiles[file] = struct{}{}
}

// TakeDemotedGoModuleCallFiles drains caller files after the resolve lock is
// released, so the indexer can synthesize external calls using caller config.
func (cr *CrossRepoResolver) TakeDemotedGoModuleCallFiles() []string {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	cr.goModuleDemotedMu.Lock()
	defer cr.goModuleDemotedMu.Unlock()
	files := make([]string, 0, len(cr.goModuleDemotedFiles))
	for file := range cr.goModuleDemotedFiles {
		files = append(files, file)
	}
	cr.goModuleDemotedFiles = nil
	slices.Sort(files)
	return files
}

// goModuleProvidersAdmit reports whether a caller could bind anything these
// providers declare under importPath. A caller whose workspace every provider
// refuses cannot regain a converged call, so its source is not re-read. A
// replace can still bind in the caller's own checkout, so it always admits.
func (cr *CrossRepoResolver) goModuleProvidersAdmit(importPath string, source *graph.Node, providers []*graph.Node) bool {
	if source == nil {
		return true
	}
	if _, replaced := goModuleReplacementFor(cr.goModuleReplacements, source.RepoPrefix, importPath); replaced {
		return true
	}
	for _, provider := range providers {
		if crossWorkspaceEligible(cr.crossWorkspaceLookup, candidateWorkspaceID(source), candidateWorkspaceID(provider), importPath) {
			return true
		}
	}
	return false
}

// goModuleRepoFacts is what the terminal sweep knows about one repository: a
// Go file node that carries its workspace, and the directories it indexes Go
// files in.
type goModuleRepoFacts struct {
	node *graph.Node
	dirs map[string]struct{}
}

func (cr *CrossRepoResolver) goModuleRepoFacts(repo string, repos map[string]goModuleRepoFacts) goModuleRepoFacts {
	if facts, known := repos[repo]; known {
		return facts
	}
	facts := goModuleRepoFacts{dirs: make(map[string]struct{})}
	for _, file := range graph.ReadRepoFilePaths(cr.graph, repo, "", []string{"go"}, nil) {
		facts.dirs[filePathDir(file)] = struct{}{}
		if facts.node == nil {
			facts.node = cr.graph.GetNode(file)
		}
	}
	repos[repo] = facts
	return facts
}

// goModuleTrackedPackageAdmits is goModuleProvidersAdmit for the sweep, which
// has no provider definitions at hand. A call binds only into a package
// directory that a repository declaring the module indexes and whose workspace
// admits the caller, or into a precise copy in the caller's own repository
// (a vendored package).
func (cr *CrossRepoResolver) goModuleTrackedPackageAdmits(importPath string, source *graph.Node, repos map[string]goModuleRepoFacts) bool {
	if source == nil {
		return true
	}
	for dir := range cr.goModuleRepoFacts(source.RepoPrefix, repos).dirs {
		if dir == importPath || strings.HasSuffix(dir, "/"+importPath) {
			return true
		}
	}
	for folder, module := range cr.goModules {
		if module == "" || (importPath != module && !strings.HasPrefix(importPath, module+"/")) {
			continue
		}
		repo, _, _ := strings.Cut(folder, "/")
		facts := cr.goModuleRepoFacts(repo, repos)
		if _, indexed := facts.dirs[folder+strings.TrimPrefix(importPath, module)]; indexed && facts.node != nil &&
			cr.goModuleProvidersAdmit(importPath, source, []*graph.Node{facts.node}) {
			return true
		}
	}
	return false
}

// Package terminals collapse calls at one site. Re-extract those caller files
// when revisiting a tracked package, not just the one surviving symbol.
func (cr *CrossRepoResolver) noteGoModuleSourceFile(e *graph.Edge) {
	if !strings.HasPrefix(e.To, externalCallPrefix) || !strings.HasSuffix(e.FilePath, ".go") {
		return
	}
	if cr.goModuleSourceFiles == nil {
		cr.goModuleSourceFiles = make(map[string]struct{})
	}
	cr.goModuleSourceFiles[e.FilePath] = struct{}{}
	if cr.goModuleSourceSites == nil {
		cr.goModuleSourceSites = make(map[graph.EdgeSite]map[string]struct{})
	}
	site := graph.EdgeSite{From: e.From, Line: e.Line, Kind: e.Kind}
	if cr.goModuleSourceSites[site] == nil {
		cr.goModuleSourceSites[site] = make(map[string]struct{})
	}
	cr.goModuleSourceSites[site][e.To] = struct{}{}
}

func (cr *CrossRepoResolver) TakeGoModuleSourceFiles() []string {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	files := slices.Sorted(maps.Keys(cr.goModuleSourceFiles))
	cr.goModuleSourceFiles = nil
	return files
}

// GoModuleCallSpec returns the qualified package/symbol identity consumed by
// source recovery, or empty for other extractor edges.
func GoModuleCallSpec(e *graph.Edge) string {
	if e == nil || e.Kind != graph.EdgeCalls {
		return ""
	}
	spec := goModuleEdgeSpec(e)
	if strings.LastIndex(spec, "::") < 0 {
		return ""
	}
	return spec
}

// RestoreGoModuleSourceCalls restores calls lost by package-terminal convergence.
// Missing calls at the same package/site return to the external-call tail.
func (cr *CrossRepoResolver) RestoreGoModuleSourceCalls(edges []*graph.Edge) {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	var added []graph.EdgeReindex
	names := make(map[string][]*graph.Node)
	sources := make(map[string]*graph.Node)
	identities := make(map[string]map[graph.EdgeIdentity]struct{})
	for _, e := range edges {
		spec := GoModuleCallSpec(e)
		sep := strings.LastIndex(spec, "::")
		if sep < 0 {
			continue
		}
		source, known := sources[e.From]
		if !known {
			source = cr.graph.GetNode(e.From)
			sources[e.From] = source
		}
		if source == nil {
			continue
		}
		name := spec[sep+2:]
		candidates, known := names[name]
		if !known {
			candidates = cr.graph.FindNodesByName(name)
			names[name] = candidates
		}
		match := cr.goModuleVersion(e, spec[:sep], candidates, source.RepoPrefix, candidateWorkspaceID(source))
		if match.open {
			continue
		}
		terminal := externalCallPrefix + "dep::" + spec[:sep]
		if match.node == nil {
			site := graph.EdgeSite{From: e.From, Line: e.Line, Kind: e.Kind}
			if _, affected := cr.goModuleSourceSites[site][terminal]; !affected {
				continue
			}
			e.To = "dep::" + spec
		} else {
			bindGoModuleEdge(e, match.node, match.proven, source.RepoPrefix, cr.goModules[source.RepoPrefix], cr.goModuleReplacements)
		}
		live := identities[e.From]
		if live == nil {
			live = make(map[graph.EdgeIdentity]struct{})
			for _, edge := range cr.graph.GetOutEdges(e.From) {
				live[graph.EdgeIdentityFor(edge)] = struct{}{}
			}
			identities[e.From] = live
		}
		identity := graph.EdgeIdentityFor(e)
		if _, exists := live[identity]; exists {
			continue
		}
		if match.node == nil {
			terminalID := identity
			terminalID.To = terminal
			if _, exists := live[terminalID]; exists {
				continue
			}
		}
		live[identity] = struct{}{}
		if match.node == nil {
			demoted := *e
			demoted.Meta = maps.Clone(e.Meta)
			if demoted.Meta == nil {
				demoted.Meta = make(map[string]any)
			}
			demoted.Meta["go_import"] = spec
			cr.noteDemotedGoModuleCall(&demoted)
		}
		cr.graph.AddEdge(e)
		added = append(added, graph.EdgeReindex{Edge: e})
		cr.noteRetargetedCall(e)
	}
	DetectCrossRepoEdgesForReindexes(cr.graph, added)
	cr.moveGoModuleSources(added)
}

// Invalidate schedules the module tail after a topology change without replacing
// the shared state (and its mutex) while other passes can still reference it.
func (state *GoModuleDepRetry) Invalidate() {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.complete = false
}

// NeedsPass reports whether this revision still needs a sweep or has
// dropped writes to retry.
func (state *GoModuleDepRetry) NeedsPass(revision uint64) bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	return !state.complete || state.revision != revision || len(state.pending) > 0
}

// HasPending reports whether any dropped Go module reindex batch is still
// queued for a later module retry pass.
func (state *GoModuleDepRetry) HasPending() bool {
	if state == nil {
		return false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return len(state.pending) > 0
}

// HasPendingForScope reports whether any dropped Go module reindex batch still
// queued for retry belongs to scopeRepo (as consumer, target, or provider of
// one of scopeModules). Unrelated repositories' owed work returns false.
func (state *GoModuleDepRetry) HasPendingForScope(scopeRepo string, scopeModules ...string) bool {
	if state == nil || scopeRepo == "" {
		return false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	for _, e := range state.pending {
		if edgeBelongsToGoModuleScope(e, "", scopeRepo, scopeModules) {
			return true
		}
	}
	return false
}

// GoModulePassResult reports the outcome of a Go module follow-up pass scoped
// to one repository without forcing best-effort callers to abort early on a
// refused batch.
type GoModulePassResult struct {
	Mutated         bool // at least one edge committed or finalized
	Refused         bool // at least one write in this pass was refused
	RefusedForScope bool // at least one refused write affected the target repository
	StillOwed       bool // queued Go-module retry work remains for the target repository
}

// Merge folds another pass result into r.
func (r *GoModulePassResult) Merge(other GoModulePassResult) {
	r.Mutated = r.Mutated || other.Mutated
	r.Refused = r.Refused || other.Refused
	r.RefusedForScope = r.RefusedForScope || other.RefusedForScope
	r.StillOwed = r.StillOwed || other.StillOwed
}

type goModuleScopeTracker struct {
	repo            string
	modules         []string
	refused         bool
	refusedForScope bool
}

func (cr *CrossRepoResolver) newGoModuleScopeTracker(scopeRepo string) *goModuleScopeTracker {
	return &goModuleScopeTracker{
		repo:    scopeRepo,
		modules: goModulesIn(cr.goModules, scopeRepo),
	}
}

func (cr *CrossRepoResolver) noteGoModuleRefusalLocked(batch []graph.EdgeReindex) {
	if cr.goModuleScope == nil {
		return
	}
	cr.goModuleScope.refused = true
	if batchBelongsToGoModuleScope(batch, cr.goModuleScope.repo, cr.goModuleScope.modules) {
		cr.goModuleScope.refusedForScope = true
	}
}

func goModuleSpecMatchesModule(spec, modulePath string) bool {
	if spec == "" || modulePath == "" {
		return false
	}
	pkg := spec
	if sep := strings.LastIndex(spec, "::"); sep >= 0 {
		pkg = spec[:sep]
	}
	return pkg == modulePath || strings.HasPrefix(pkg, modulePath+"/")
}

func edgeBelongsToGoModuleScope(e *graph.Edge, oldTo, scopeRepo string, scopeModules []string) bool {
	if e == nil || scopeRepo == "" {
		return false
	}
	if graph.RepoPrefixOfID(e.FilePath) == scopeRepo ||
		graph.RepoPrefixOfID(e.From) == scopeRepo ||
		graph.RepoPrefixOfID(e.To) == scopeRepo ||
		(oldTo != "" && graph.RepoPrefixOfID(oldTo) == scopeRepo) {
		return true
	}
	return slices.ContainsFunc(scopeModules, func(module string) bool {
		return goModuleSpecMatchesModule(goModuleEdgeSpec(e), module)
	})
}

func batchBelongsToGoModuleScope(batch []graph.EdgeReindex, scopeRepo string, scopeModules []string) bool {
	if scopeRepo == "" {
		return false
	}
	for _, row := range batch {
		if edgeBelongsToGoModuleScope(row.Edge, row.OldTo, scopeRepo, scopeModules) {
			return true
		}
	}
	return false
}
