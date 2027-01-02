package indexer

import (
	"maps"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// stagePriorDeclarations is the incoming leg's declaration evidence for one
// structural batch: every staged file's declaration surface as it was before
// the batch evicted it. A stage whose C# using-stamp changed carries none —
// its declarations may bind differently for every dependent even when they
// are textually identical, so its keys keep the exhaustive reverse leg. A new file
// has an empty surface whatever it imports: none of its declarations was there.
func stagePriorDeclarations(stages []*incrementalBatchStage) map[string]resolver.DeclarationSurface {
	prior := make(map[string]resolver.DeclarationSurface, len(stages))
	for _, stage := range stages {
		if stage == nil || stage.graphPath == "" || stage.result == nil {
			continue
		}
		if len(stage.priorNodes) > 0 && csharpVisibilityStampForNodes(stage.priorNodes) != csharpVisibilityStampForNodes(stage.result.Nodes) {
			continue
		}
		prior[stage.graphPath] = resolver.DeclarationSurfaceOf(stage.priorNodes)
	}
	return prior
}

// recordDeferredResolverEvidence files one structural chunk's pre-eviction
// resolver evidence for the deferred catch-up: the declaration surfaces the
// incoming leg compares against and the prior-unresolved out-edges the
// forward leg skips — the same two facts the non-deferred commit hands the
// resolver directly (SetPriorDeclarations / SetIncrementalSkip). A path
// already recorded keeps its FIRST surface: nothing resolved it in between,
// so the catch-up must compare against the state its parked references were
// last attempted against, not an intermediate one. enabled is the
// repository resolver's evidence-scoping choice (Resolver.EvidenceScoping);
// with it off nothing is recorded and the catch-up keeps the exhaustive legs.
// files names every staged file, including an empty pending set or an omitted
// declaration surface, so later retries cannot manufacture first evidence.
func (b *reparsePendingEnrichmentBatch) recordDeferredResolverEvidence(
	enabled bool,
	files []string,
	prior map[string]resolver.DeclarationSurface,
	priorPending []*graph.Edge,
) {
	if b == nil || !enabled {
		return
	}
	// Like declarations, pending references must describe the first surface.
	// A retry may see unresolved rows written by an earlier structural chunk
	// whose deferred resolver has not run; those are not historical verdicts.
	for _, edge := range priorPending {
		if edge != nil {
			if _, recorded := b.deferredResolverFiles[edge.FilePath]; recorded {
				continue
			}
		}
		b.deferredPriorPending = append(b.deferredPriorPending, edge)
	}
	if len(prior) > 0 && b.deferredPriorDeclarations == nil {
		b.deferredPriorDeclarations = make(map[string]resolver.DeclarationSurface, len(prior))
	}
	for path, surface := range prior {
		if _, recorded := b.deferredResolverFiles[path]; recorded {
			continue
		}
		if _, recorded := b.deferredPriorDeclarations[path]; !recorded {
			b.deferredPriorDeclarations[path] = surface
		}
	}
	if b.deferredResolverFiles == nil {
		b.deferredResolverFiles = make(map[string]struct{}, len(files))
	}
	for _, path := range files {
		b.deferredResolverFiles[path] = struct{}{}
	}
}

// recordDeferredCarryOverFiles files the unchanged re-export readers of one
// structural chunk. Like the other evidence, a path recorded by an earlier
// chunk keeps that chunk's verdict, so call it before
// recordDeferredResolverEvidence records the chunk's files. A carry-over the
// chunk reads with other bytes (chunk lists every file it read) is no
// carry-over any more: its declarations may have changed.
func (b *reparsePendingEnrichmentBatch) recordDeferredCarryOverFiles(enabled bool, paths, chunk []string) {
	if b == nil || !enabled {
		return
	}
	carry := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		carry[path] = struct{}{}
	}
	for _, path := range chunk {
		if _, same := carry[path]; !same {
			delete(b.deferredCarryOverFiles, path)
		}
	}
	for _, path := range paths {
		if _, recorded := b.deferredResolverFiles[path]; recorded {
			continue
		}
		if b.deferredCarryOverFiles == nil {
			b.deferredCarryOverFiles = make(map[string]struct{}, len(paths))
		}
		b.deferredCarryOverFiles[path] = struct{}{}
	}
}

// takeDeferredCarryOverFiles hands the recorded carry-over files to one
// catch-up and forgets them.
func (b *reparsePendingEnrichmentBatch) takeDeferredCarryOverFiles() []string {
	if b == nil || len(b.deferredCarryOverFiles) == 0 {
		return nil
	}
	paths := slices.Sorted(maps.Keys(b.deferredCarryOverFiles))
	b.deferredCarryOverFiles = nil
	return paths
}

// noteDeletedNames keeps the names that a Rust file declared which the batch deletes.
// In other languages the name alone can decide: an open call would go to the last method
// that has it, and would stay there after the file is back.
func (b *reparsePendingEnrichmentBatch) noteDeletedNames(graphPath string, nodes []*graph.Node) {
	if b == nil || !strings.HasSuffix(graphPath, ".rs") {
		return
	}
	names := make(resolver.DeclarationSurface)
	for _, n := range nodes {
		if n != nil && n.Name != "" && graph.IsReferenceableSymbol(n.Kind) {
			for _, key := range graph.UnresolvedNameCandidateIDs(n) {
				names[key] = ""
			}
		}
	}
	if len(names) == 0 {
		return
	}
	if b.deletedNames == nil {
		b.deletedNames = make(map[string]resolver.DeclarationSurface)
	}
	b.deletedNames[graphPath] = names
}

// withDeletedNames adds the names of the deleted Rust files to the evidence of the files that
// are read again. One of those may declare such a name too, for something else and just as
// before. Then only this evidence tells the incoming leg that the name has lost a
// declaration, and the name pass leaves the name to that leg (vanishedReceiptNames). A
// file that has come back has evidence of its own. Without any, no name is skipped.
func (b *reparsePendingEnrichmentBatch) withDeletedNames(prior map[string]resolver.DeclarationSurface) map[string]resolver.DeclarationSurface {
	if b == nil || len(prior) == 0 {
		return prior
	}
	for path, names := range b.deletedNames {
		if _, back := prior[path]; !back {
			prior[path] = names
		}
	}
	return prior
}

// reopenAddedNames drops references with these names from the recorded evidence
// if an earlier body of one of the files recorded any. A body that joins a
// waiting catch-up keeps the first evidence of its file, but the links it drops
// are its own (addedDeclarations.dropReuse), and nothing may keep those open.
func (b *reparsePendingEnrichmentBatch) reopenAddedNames(files []string, added map[string][]goTypeKey) {
	if b == nil || !slices.ContainsFunc(files, func(file string) bool {
		_, recorded := b.deferredResolverFiles[file]
		return recorded
	}) {
		return
	}
	b.deferredPriorPending = pendingWithoutAddedNames(b.deferredPriorPending, added)
}

// reopenFiles drops what earlier bodies of these files recorded as open. A body
// whose references all have to be looked up again, for example because its
// imports changed, may not be kept from it by a body that it joined.
func (b *reparsePendingEnrichmentBatch) reopenFiles(files []string) {
	if b == nil {
		return
	}
	files = slices.DeleteFunc(files, func(file string) bool {
		_, recorded := b.deferredResolverFiles[file]
		return !recorded
	})
	if len(files) == 0 {
		return
	}
	b.deferredPriorPending = slices.DeleteFunc(b.deferredPriorPending, func(e *graph.Edge) bool {
		return e == nil || slices.Contains(files, e.FilePath)
	})
}

// recordDeferredPriorBindings files one structural chunk's carried bindings
// for the deferred catch-up (edit_delta_prior_bindings.go).
func (b *reparsePendingEnrichmentBatch) recordDeferredPriorBindings(bindings map[string]resolver.PriorBinding) {
	if b == nil || len(bindings) == 0 {
		return
	}
	if b.deferredPriorBindings == nil {
		b.deferredPriorBindings = make(map[string]resolver.PriorBinding, len(bindings))
	}
	for key, binding := range bindings {
		b.deferredPriorBindings[key] = binding
	}
}

// dropDeferredPriorBindings forgets the carried bindings: a batch that
// deletes files removes candidates the carry did not account for.
func (b *reparsePendingEnrichmentBatch) dropDeferredPriorBindings() {
	if b != nil {
		b.deferredPriorBindings = nil
	}
}

// takeDeferredResolverEvidence hands the recorded evidence to exactly one
// catch-up and forgets it, so no later resolve can compare against it.
func (b *reparsePendingEnrichmentBatch) takeDeferredResolverEvidence() (map[string]resolver.DeclarationSurface, []*graph.Edge) {
	if b == nil {
		return nil, nil
	}
	prior, pending := b.withDeletedNames(b.deferredPriorDeclarations), b.deferredPriorPending
	pending = pendingWithoutAddedNames(pending, b.pythonReexportAdded)
	b.deferredPriorDeclarations, b.deferredPriorPending, b.deletedNames = nil, nil, nil
	b.pythonReexportAdded = nil
	b.deferredResolverFiles = nil
	if len(prior) == 0 {
		prior = nil
	}
	if len(pending) == 0 {
		pending = nil
	}
	return prior, pending
}

// recordPriorParentBindings remembers the first concrete parent surface of a
// structurally re-parsed child. The prior view has already loaded these edges:
// do not query the graph again merely to decide whether hierarchy reuse is safe.
func (b *reparsePendingEnrichmentBatch) recordPriorParentBindings(stages []*incrementalBatchStage, view incrementalPriorView) {
	if b == nil {
		return
	}
	for _, stage := range stages {
		if _, recorded := b.deferredResolverFiles[stage.graphPath]; recorded {
			continue
		}
		fresh := stage.probe.derived
		if !fresh.complete() {
			fresh = storedDerivedFingerprints(stage.result.Nodes)
		}
		if !stage.storedDerived.complete() || !fresh.complete() || stage.storedDerived.hierarchy == "" || stage.storedDerived.hierarchy != fresh.hierarchy {
			continue
		}
		var children map[string]bool
		for _, edge := range stage.result.Edges {
			if resolver.DeclaredParentEdge(edge) && edge.FilePath == stage.graphPath {
				if children == nil {
					children = make(map[string]bool)
				}
				children[edge.From] = true
			}
		}
		for _, n := range stage.result.Nodes {
			if n == nil || !children[n.ID] {
				continue
			}
			if _, recorded := b.priorParentBindings[n.ID]; recorded {
				continue
			}
			if b.priorParentBindings == nil {
				b.priorParentBindings = make(map[string]resolver.PriorParentBinding)
			}
			binding := resolver.PriorParentBinding{
				File: stage.graphPath, Targets: resolver.ParentTargets(view.outByNode[n.ID], stage.graphPath),
				CSharp: strings.EqualFold(n.Language, "csharp"),
			}
			if owner := resolver.PartialParentOwner(view.nodesByID[n.ID]); owner != "" {
				binding.CanonicalID = owner
				edges := view.outByNode[owner]
				if extra, loaded := view.partialParentOutByNode[owner]; loaded {
					edges = extra
				}
				binding.CanonicalTargets = resolver.ParentTargets(edges, "")
				binding.Targets = resolver.ParentTargets(edges, stage.graphPath)
			}
			b.priorParentBindings[n.ID] = binding
		}
	}
}

// resolveWithDeferredEvidence runs the deferred catch-up's file resolve with
// the evidence the batch recorded installed on the resolver, and only that
// resolve: the affected-by and name passes that follow resolve OTHER files and
// get the exhaustive legs.
func (idx *Indexer) resolveWithDeferredEvidence(batch *reparsePendingEnrichmentBatch, resolve func()) {
	var bindings map[string]resolver.PriorBinding
	if idx != nil && idx.resolver != nil && batch != nil && len(batch.priorParentBindings) > 0 {
		idx.resolver.SetPriorParentBindings(batch.priorParentBindings)
		defer idx.resolver.SetPriorParentBindings(nil)
	}
	if idx != nil && idx.resolver != nil && batch != nil && len(batch.priorCSharpPartials) > 0 {
		idx.resolver.SetPriorCSharpPartials(batch.priorCSharpPartials)
		defer idx.resolver.SetPriorCSharpPartials(nil)
	}
	if batch != nil {
		bindings, batch.deferredPriorBindings = batch.deferredPriorBindings, nil
	}
	if idx != nil && idx.resolver != nil && len(bindings) > 0 {
		idx.resolver.SetPriorBindings(bindings)
		defer idx.resolver.SetPriorBindings(nil)
	}
	carryOver := batch.takeDeferredCarryOverFiles()
	prior, priorPending := batch.takeDeferredResolverEvidence()
	if idx == nil || idx.resolver == nil || (prior == nil && priorPending == nil) {
		resolve()
		return
	}
	idx.resolver.SetPriorDeclarations(prior)
	idx.resolver.SetIncrementalSkip(priorPending)
	idx.resolver.SetCarryOverFiles(carryOver)
	defer func() {
		idx.resolver.SetPriorDeclarations(nil)
		idx.resolver.SetIncrementalSkip(nil)
		idx.resolver.SetCarryOverFiles(nil)
	}()
	resolve()
}

// logResolvePass records the whole-pass resolver cost of one index pass. The
// per-repository resolver logs nothing of its own (its logger is a no-op), so
// without this line a working-tree build's resolution time is visible only in
// a CPU profile. One record per pass, never per edge.
func (idx *Indexer) logResolvePass(stats *resolver.ResolveStats, elapsed time.Duration) {
	if idx == nil || idx.logger == nil {
		return
	}
	fields := []zap.Field{
		zap.String("repo", idx.repoPrefix),
		zap.Duration("elapsed", elapsed),
	}
	if stats != nil {
		fields = append(fields,
			zap.Int("resolved", stats.Resolved),
			zap.Int("unresolved", stats.Unresolved),
			zap.Int("external", stats.External),
			zap.Int("pending_scanned", stats.PendingBefore),
			zap.Int("pending_admitted", stats.PendingAfter))
	}
	idx.logger.Info("indexer: resolve pass", fields...)
}
