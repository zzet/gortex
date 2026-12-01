package indexer

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/resolver"
)

// watcherBatchReindex is the common large-change entry point used by both the
// filesystem storm drainer and the git ref reconciler. Production MultiWatcher
// instances replace the per-indexer fallback with MultiIndexer so the exact
// mutation frontier also receives the shared resolver and derived catch-up.
type watcherBatchReindex func(paths []string) (*IndexResult, error)

// incrementalReindexPathsWithReceipt keeps the mutation receipt boundary tight:
// only the bounded parse/evict pipeline is observed. Resolution and derived
// mutations happen after the receipt has closed and therefore cannot widen the
// next incremental frontier.
func (idx *Indexer) incrementalReindexPathsWithReceipt(
	root string,
	paths []string,
	detectDeletions bool,
) (result *IndexResult, receipt *graph.MutationReceipt, batch *reparsePendingEnrichmentBatch, err error) {
	return idx.incrementalReindexPathsWithReceiptMode(root, paths, incrementalPathMode{
		detectDeletions: detectDeletions,
	})
}

func (idx *Indexer) incrementalReindexPathsWithReceiptMode(
	root string,
	paths []string,
	mode incrementalPathMode,
) (result *IndexResult, receipt *graph.MutationReceipt, batch *reparsePendingEnrichmentBatch, err error) {
	batch = &reparsePendingEnrichmentBatch{deferResolverCatchup: true, publication: mode.publication, readRepair: mode.readRepair, pointPreparation: mode.pointPreparation, relationsRead: mode.relationsRead}
	receiptStore, _ := idx.graph.(graph.MutationReceiptStore)
	if receiptStore == nil {
		result, err = idx.incrementalReindexPathsMode(root, paths, mode, batch)
		return result, nil, batch, err
	}

	owner, _ := receiptStore.(mutationFanoutOwningReceiptStore)
	var token graph.MutationReceiptToken
	if owner != nil {
		token = owner.BeginMutationReceiptOwningFanout()
	} else {
		token = receiptStore.BeginMutationReceipt()
	}
	// The receipt's fan-out axis is keyed to THIS mutation and bounded to THIS
	// batch, and both halves of that need the observation below.
	//
	// Bounded: the axis documents "every bounded derived pass that ran inside
	// this receipt's window", and this window is exactly the parse/evict batch
	// — the resolver and derived catch-up run after it closes, on purpose (see
	// the boundary note above). The observation opens and closes with the
	// window, so a pass that ran outside it contributes nothing here. The
	// mutation's own verdict, which DOES span the catch-up, is carried
	// separately by the watcher's wider window (watcher.go
	// patchGraphWithReceiptStateRawModern) and is unaffected by this.
	//
	// Keyed: the store is shared by every repository the daemon indexes, so
	// the store-wide broadcast a bounded pass emits
	// (carryAffectedByTruncationOnReceipt) cannot say which open window ran
	// it. An owning window refuses that broadcast and takes only what this
	// indexer observed, addressed by this window's own token — so a sibling
	// repository's cut can never land on this mutation's receipt.
	fanout := beginDerivedFanoutObservation(idx)
	defer func() {
		facts := fanout.closeReceiptFanoutFacts()
		if owner != nil {
			for _, fact := range facts {
				owner.RecordMutationFanoutTruncationIn(token, fact)
			}
		}
		observed := receiptStore.EndMutationReceipt(token)
		receipt = &observed
	}()
	result, err = idx.incrementalReindexPathsMode(root, paths, mode, batch)
	return result, receipt, batch, err
}

// mutationFanoutOwningReceiptStore is the OPTIONAL store capability that lets
// ONE mutation own the bounded-derived-pass axis of its own receipt.
//
// It is declared here, at the consumer, rather than widening
// graph.MutationReceiptStore: a backend that has not implemented it must keep
// satisfying that interface, or the `store.(graph.MutationReceiptStore)`
// assertion above would disable receipts entirely and trade an unattributed
// fan-out fact for a whole-graph fallback on every save. A store without the
// capability keeps the store-wide broadcast, which can name a sibling
// repository's dropped files — over-reporting the hole, never hiding one.
type mutationFanoutOwningReceiptStore interface {
	BeginMutationReceiptOwningFanout() graph.MutationReceiptToken
	RecordMutationFanoutTruncationIn(graph.MutationReceiptToken, graph.ReceiptFanoutTruncation)
}

// The daemon holds exactly one graph.Store — *store_sqlite.Store
// (serverstack openSqliteBackend) — so if that backend ever stopped satisfying
// the capability, every shipped mutation would silently fall back to the
// store-wide axis. Fail to compile instead.
var _ mutationFanoutOwningReceiptStore = (*store_sqlite.Store)(nil)

// closeReceiptFanoutFacts closes a per-Indexer fan-out observation and returns
// the RAW per-pass facts it saw, in the shape the receipt axis carries.
//
// close() is the same deregistration and seal the verdict path uses — calling
// it first is what makes reading o.facts afterwards safe, because a sealed
// window rejects every later record. The lowered verdict it returns is the
// summary a mutation CALLER reads; a receipt consumer needs the facts
// themselves (the cap, the union considered, and the file names), so this
// reads them directly instead of re-deriving them from the summary.
func (o *derivedFanoutObservation) closeReceiptFanoutFacts() []graph.ReceiptFanoutTruncation {
	if o == nil {
		return nil
	}
	o.close()
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]graph.ReceiptFanoutTruncation(nil), o.facts...)
}

// incrementalResolutionFrontier chooses the narrowest quality-safe resolver
// scope. A complete receipt is authoritative. Stores without receipt support
// can still use the successful-file DerivedInvalidationPlan emitted by the
// bounded pipeline. An incomplete receipt takes that conservative scoped
// fallback once; only a complete irrelevant receipt can prove no catch-up work.
func incrementalResolutionFrontier(
	result *IndexResult,
	receipt *graph.MutationReceipt,
) (files []string, needed bool, exact bool) {
	if result == nil {
		return nil, false, true
	}
	if receipt != nil {
		if !receipt.Complete {
			files = appendUniqueSorted(nil, result.DerivedInvalidation.Files...)
			return files, true, false
		}
		if !receipt.ResolutionRelevant {
			return nil, false, true
		}
		files = receipt.ResolutionFiles()
		if len(files) == 0 {
			files = appendUniqueSorted(nil, result.DerivedInvalidation.Files...)
			return files, true, false
		}
		return files, true, true
	}

	files = append([]string(nil), result.DerivedInvalidation.Files...)
	if len(files) == 0 {
		if result.StaleFileCount > 0 || result.DeletedFileCount > 0 {
			return nil, true, false
		}
		return nil, false, true
	}
	sort.Strings(files)
	files = compactSortedStrings(files)
	return files, true, true
}

func compactSortedStrings(values []string) []string {
	if len(values) < 2 {
		return values
	}
	write := 1
	for read := 1; read < len(values); read++ {
		if values[read] == values[write-1] {
			continue
		}
		values[write] = values[read]
		write++
	}
	return values[:write]
}

func (idx *Indexer) observeIncrementalCatchup(kind string, files []string) {
	if idx == nil || idx.incrementalCatchupHook == nil {
		return
	}
	idx.incrementalCatchupHook(kind, append([]string(nil), files...))
}

// runIncrementalResolutionCatchup owns every resolution-dependent tail for a
// deferred incremental mutation. The changed-file resolver, dataflow rewrite,
// affected-by resolver and durable fact refresh each run at most once for the
// complete batch.
func (idx *Indexer) runIncrementalResolutionCatchup(
	files []string,
	batch *reparsePendingEnrichmentBatch,
	resolveFiles func([]string),
) ([]string, bool) {
	files = appendUniqueSorted(nil, files...)
	if len(files) == 0 {
		return nil, false
	}
	idx.observeIncrementalCatchup("resolve", files)
	resolve := batch.publicationStamps().beginPatchLap(patchResolve)
	idx.resolveWithDeferredEvidence(batch, func() { resolveFiles(files) })
	resolve.end()

	// Measure this concrete follow-up block, not a gap inferred between two
	// resolver laps. The attempt's existing ordered collector rejects overlap.
	bookkeeping := batch.publicationStamps().beginPatchLap(patchBookkeeping)
	idx.observeIncrementalCatchup("dataflow", files)
	idx.materializeDataflowParamsForFiles(files)

	affected := batch.deferredAffectedPlan()
	writeRefused := idx.executeAffectedByPlan(affected)

	// Facts are rebuilt once, after both resolver frontiers are current. This
	// avoids one delete/set transaction per structural chunk and also ensures an
	// affected caller that degraded to a stub drops its stale durable fact.
	factFiles := appendUniqueSorted(files, affected.files...)
	idx.observeIncrementalCatchup("ref_facts", factFiles)
	idx.persistRefFactsForFiles(factFiles)
	bookkeeping.end()
	return factFiles, writeRefused
}

func (idx *Indexer) runIncrementalWatcherSemantic(graphPaths []string) []string {
	if idx == nil || idx.semanticMgr == nil || !idx.semanticMgr.Enabled() ||
		!idx.semanticMgr.HasProviders() || !idx.semanticMgr.EnrichesOnWatch() {
		return nil
	}
	pendingFiles, _, _ := idx.deferredEnrichScope()
	if len(pendingFiles) == 0 {
		pendingFiles = appendUniqueSorted(nil, graphPaths...)
	}
	idx.observeIncrementalCatchup("semantic", pendingFiles)
	idx.runDeferredEnrich()
	if idx.pendingEnrich.Load() {
		return pendingFiles
	}
	pending := make(map[string]bool, len(graphPaths))
	for _, graphPath := range graphPaths {
		if graphPath != "" {
			pending[graphPath] = false
		}
	}
	idx.setReparsePendingEnrichments(pending)
	return pendingFiles
}

// runIncrementalPointSemantic preserves IndexFile's exact single-save semantic
// contract. Storm and reconciliation batches use runIncrementalWatcherSemantic
// to amortize provider work; one explicit point mutation calls EnrichFile so
// in-process type providers can confirm the new edges before IndexFile returns.
func (idx *Indexer) runIncrementalPointSemantic(graphPaths []string) []string {
	if idx == nil || idx.semanticMgr == nil || !idx.semanticMgr.Enabled() ||
		!idx.semanticMgr.HasProviders() || !idx.semanticMgr.EnrichesOnWatch() {
		return nil
	}
	paths := appendUniqueSorted(nil, graphPaths...)
	if len(paths) == 0 {
		return nil
	}
	idx.observeIncrementalCatchup("semantic", paths)
	pending := make(map[string]bool, len(paths))
	for _, graphPath := range paths {
		pending[graphPath] = true
		if _, err := idx.semanticMgr.EnrichFile(idx.graph, idx.rootPath, graphPath); err != nil {
			idx.logger.Debug("indexer: exact point semantic enrichment failed",
				zap.String("file", graphPath), zap.Error(err))
			continue
		}
		pending[graphPath] = false
	}
	idx.setReparsePendingEnrichments(pending)
	return paths
}

// incrementalReindexWatcherPaths is the complete direct-Indexer coordinator used
// outside a MultiIndexer. It performs one bounded parse/evict batch, one exact
// resolver/reference-fact catch-up, semantic refresh, and the precise standalone
// derived passes. Shared-graph callers use MultiIndexer so cross-repository work
// sees every sibling registry and indexer.
func incrementalTopologyChanged(result *IndexResult) bool {
	if result == nil {
		return false
	}
	if result.DeletedFileCount > 0 || result.FullRetrack {
		return true
	}
	plan := result.DerivedInvalidation
	nonTopologyFiles := plan.InertFiles
	// Metadata refreshes preserve node and edge identity. Files is populated for
	// their exact derived frontier, so only the topology-bearing plan fields
	// below disqualify them from the no-invalidation path.
	metadataTopologyFree := plan.Flags == 0 &&
		len(plan.TypeIDs) == 0 &&
		len(plan.ContractGroups) == 0 &&
		len(plan.ContractSymbolIDs) == 0 &&
		len(plan.ContractBridgeNodeIDs) == 0 &&
		!plan.LegacyFallback
	if metadataTopologyFree {
		nonTopologyFiles += plan.MetadataOnlyFiles
	}
	return result.StaleFileCount > nonTopologyFiles
}

func (idx *Indexer) incrementalReindexWatcherPaths(root string, paths []string) (*IndexResult, error) {
	return idx.incrementalWatcherPaths(root, paths, incrementalPathMode{detectDeletions: true})
}

func (idx *Indexer) incrementalDiscoverWatcherPaths(root string, paths []string) (*IndexResult, error) {
	return idx.incrementalWatcherPaths(root, paths, incrementalPathMode{})
}

// incrementalEvictWatcherPath is the standalone already-held-lane forced
// deletion executor. Unlike incrementalPointWatcherPath it never consults disk
// presence to decide between reparse and deletion.
func (idx *Indexer) incrementalEvictWatcherPath(path string) (nodesRemoved, edgesRemoved int, err error) {
	finishTopologyMutation := reach.BeginTopologyMutation(idx.graph)
	topologyChanged := true
	defer func() { finishTopologyMutation(topologyChanged) }()

	// Captured BEFORE eviction: deleting a global-usings file (or a
	// csproj, which draws the unit boundaries) removes visibility every
	// dependent's extension bind was narrowed under.
	graphPath := idx.prefixPath(path)
	evictedGlobals := csharpVisibilityStampForNodes(idx.graph.GetFileNodes(graphPath)).globals != "" ||
		strings.HasSuffix(strings.ToLower(graphPath), ".csproj")

	eviction := idx.evictFileIncrementalRaw(path)
	result := eviction.result
	files, needed, exact := incrementalResolutionFrontier(result, nil)
	fallbackWholeRepo := needed && len(files) == 0 && !exact
	var renamedCallers []string
	if eviction.batch != nil && len(eviction.batch.renamedRequireCallers) > 0 {
		renamedCallers = filterSameRepoPaths(idx.repoPrefix, eviction.batch.renamedRequireCallers)
	}
	if !fallbackWholeRepo && len(renamedCallers) > 0 {
		files = appendUniqueSorted(files, renamedCallers...)
		needed = true
	}
	if needed && len(files) > 0 {
		_, _ = idx.runIncrementalResolutionCatchup(files, eviction.batch, func(frontier []string) {
			if idx.incrementalResolveFilesHook != nil {
				idx.incrementalResolveFilesHook(frontier)
				return
			}
			idx.resolver.ResolveFilesAndIncomingObserved(frontier, eviction.batch.publicationStamps().mutationResolveMutexObserver())
		})
	} else if fallbackWholeRepo {
		idx.observeIncrementalCatchup("resolve", nil)
		idx.ResolveAll()
		if len(renamedCallers) > 0 {
			idx.observeIncrementalCatchup("dataflow", renamedCallers)
			idx.materializeDataflowParamsForFiles(renamedCallers)
			idx.observeIncrementalCatchup("ref_facts", renamedCallers)
			idx.persistRefFactsForFiles(renamedCallers)
		}
	}
	if evictedGlobals {
		idx.reresolveCSharpGlobalUsingDependents(
			[]string{graphPath}, map[string]struct{}{graphPath: {}})
	}
	if result != nil && result.DeletedFileCount > 0 {
		idx.runIncrementalWatcherSemantic(result.DerivedInvalidation.Files)
		idx.observeIncrementalCatchup("derived", result.DerivedInvalidation.Files)
		idx.runStandaloneIncrementalDerivedPasses(result.DerivedInvalidation)
	}
	topologyChanged = incrementalTopologyChanged(result)
	return eviction.nodesRemoved, eviction.edgesRemoved, nil
}

// incrementalPointWatcherPath is the standalone, already-held-lane point
// executor. It forces the explicit path through content classification and the
// complete resolver/semantic/derived tail without re-entering a public
// coordinated API.
func (idx *Indexer) incrementalPointWatcherPath(root, path string) (*IndexResult, error) {
	return idx.incrementalPointWatcherPathObserved(root, path, nil)
}

func (idx *Indexer) incrementalPointWatcherPathObserved(root, path string, stamps *PublicationStamps) (*IndexResult, error) {
	return idx.incrementalWatcherPaths(root, []string{path}, incrementalPathMode{
		detectDeletions:    true,
		forceExplicitFiles: true,
		publication:        stamps,
	})
}

func (idx *Indexer) incrementalWatcherPaths(root string, paths []string, mode incrementalPathMode) (*IndexResult, error) {
	// The coordinator owns the repository lane before invoking this executor.
	// Take the reachability topology gate second and retain it through resolver
	// and derived catch-up so readers observe the complete old or new graph.
	gate := mode.publication.beginPatchLap(patchGateWait)
	finishTopologyMutation := reach.BeginTopologyMutation(idx.graph)
	gate.end()
	topologyChanged := true
	defer func() { finishTopologyMutation(topologyChanged) }()

	defer idx.clearAliasPass()
	result, receipt, batch, err := idx.incrementalReindexPathsWithReceiptMode(root, paths, mode)
	if err != nil {
		return result, err
	}
	files, needed, exact := incrementalResolutionFrontier(result, receipt)
	fallbackWholeRepo := needed && len(files) == 0 && !exact
	var renamedCallers []string
	if batch != nil && len(batch.renamedRequireCallers) > 0 {
		renamedCallers = filterSameRepoPaths(idx.repoPrefix, batch.renamedRequireCallers)
	}
	if !fallbackWholeRepo && len(renamedCallers) > 0 {
		files = appendUniqueSorted(files, renamedCallers...)
		needed = true
	}
	if result == nil || result.DeletedFileCount > 0 {
		batch.dropDeferredPriorBindings()
	}
	if !needed || len(files) == 0 {
		mode.publication.markSharedOptionalDisposition("patch_analysis", "resolution_catchup_not_entered")
	}
	if needed && len(files) > 0 {
		_, affectedWriteRefused := idx.runIncrementalResolutionCatchup(files, batch, func(frontier []string) {
			if idx.incrementalResolveFilesHook != nil {
				idx.incrementalResolveFilesHook(frontier)
				return
			}
			stats := idx.resolver.ResolveFilesAndIncomingObserved(frontier, batch.publicationStamps().mutationResolveMutexObserver())
			idx.observePointRebind(batch, stats)
			if stats != nil && stats.WriteRefused && result != nil && result.resolutionErr == nil {
				result.resolutionErr = resolver.ErrReindexWriteRefused
			}
		})
		if affectedWriteRefused && result != nil && result.resolutionErr == nil {
			result.resolutionErr = resolver.ErrReindexWriteRefused
		}
		names := mode.publication.beginPatchLap(patchResolve)
		if stats := idx.resolveReceiptNamePendings(receipt); stats != nil && stats.WriteRefused && result != nil && result.resolutionErr == nil {
			result.resolutionErr = resolver.ErrReindexWriteRefused
		}
		names.end()
	} else if fallbackWholeRepo {
		idx.observeIncrementalCatchup("resolve", nil)
		resolve := mode.publication.beginPatchLap(patchResolve)
		if err := idx.resolveAll(); err != nil {
			idx.logger.Error("indexer: full resolution failed", zap.Error(err))
			result.resolutionErr = err
		}
		resolve.end()
		if len(renamedCallers) > 0 {
			idx.observeIncrementalCatchup("dataflow", renamedCallers)
			idx.materializeDataflowParamsForFiles(renamedCallers)
			idx.observeIncrementalCatchup("ref_facts", renamedCallers)
			idx.persistRefFactsForFiles(renamedCallers)
		}
	}
	if mode.forceExplicitFiles || !idx.deferGlobalPasses.Load() {
		if mode.exactPointSemantic {
			idx.runIncrementalPointSemantic(result.DerivedInvalidation.Files)
		} else {
			idx.runIncrementalWatcherSemantic(result.DerivedInvalidation.Files)
		}
		if mode.onRelations != nil && len(result.FailedFiles) == 0 {
			mode.onRelations(batch.pointRebindRefused)
		}
		idx.observeIncrementalCatchup("derived", result.DerivedInvalidation.Files)
		derived := mode.publication.beginDerivedPatchLap()
		idx.runStandaloneIncrementalDerivedPassesWithPrior(result.DerivedInvalidation, result.capabilityPrior)
		derived.endDerived()
	}
	topologyChanged = incrementalTopologyChanged(result)
	return result, idx.finishAliasPass(result)
}

// resolveReceiptNamePendings rebinds pending references parked under the
// unresolved stubs of names an exact receipt recorded (evicted definitions):
// those references are reachable by name only, never by file frontier — the
// definition's file no longer declares the name, so the file-scoped incoming
// pass above cannot enumerate their stub.
func (idx *Indexer) resolveReceiptNamePendings(receipt *graph.MutationReceipt) *resolver.ResolveStats {
	if receipt == nil || !receipt.Complete || len(receipt.EvictedNames) == 0 || idx.resolver == nil {
		return nil
	}
	names := vanishedReceiptNames(idx.graph, receipt)
	if len(names) == 0 {
		return nil
	}
	return idx.resolver.ResolveIncomingForNames(names, []string{idx.repoPrefix})
}

// vanishedReceiptNames is the part of receipt.EvictedNames that no definition
// file of the receipt declares any more. A reparse evicts every node of the
// file before it re-adds them, so the receipt records every name the file
// declares — including the ones the same save re-declares. Those names are
// already covered: the definition files are in the resolution frontier, whose
// incoming leg enumerates the stub forms of every name they declare (the
// contract EvictedNames documents). Re-resolving them by name again re-attempted
// every reference parked on them (thousands for a widely used file, 1.7 s per
// save) and bypassed the incoming leg's declaration evidence. Only a name the
// definition files no longer declare is reachable by name alone.
func vanishedReceiptNames(g graph.Store, receipt *graph.MutationReceipt) []string {
	if receipt == nil || len(receipt.EvictedNames) == 0 {
		return nil
	}
	if g == nil || len(receipt.DefinitionFiles) == 0 {
		return receipt.EvictedNames
	}
	declared := make(map[string]struct{})
	for _, nodes := range g.GetFileNodesByPaths(receipt.DefinitionFiles) {
		for _, node := range nodes {
			if node == nil {
				continue
			}
			names, exact := graph.ReceiptNamesForEvictedSymbol(node.Kind, node.Name, node.QualName)
			if !exact {
				continue
			}
			for _, name := range names {
				declared[name] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(receipt.EvictedNames))
	for _, name := range receipt.EvictedNames {
		if _, still := declared[name]; !still {
			out = append(out, name)
		}
	}
	return out
}

// reindexExplicitMutationPaths preserves forced point-read semantics for the
// complete admitted set, with one lane-owned resolver/derived tail.
func (w *Watcher) reindexExplicitMutationPaths(paths []string, admitted ...map[string]uint64) (*IndexResult, DerivedFanoutCompleteness, error) {
	frontier := w.mutationTierFrontier(paths)
	if len(admitted) > 0 {
		frontier = admitted[0]
	}
	return w.reindexMutationPaths(paths, true, frontier)
}

func (w *Watcher) reindexMutationPaths(paths []string, force bool, frontier map[string]uint64) (*IndexResult, DerivedFanoutCompleteness, error) {
	return w.reindexMutationPathsObserved(paths, force, frontier, nil)
}

func (w *Watcher) reindexMutationPathsObserved(paths []string, force bool, frontier map[string]uint64, stamps *PublicationStamps) (*IndexResult, DerivedFanoutCompleteness, error) {
	var result *IndexResult
	var fanout DerivedFanoutCompleteness
	ctx, cancel := w.mutationLaneContext()
	defer cancel()
	if stamps != nil {
		stamps.markDirectSharedOwnerEntry()
		ctx = context.WithValue(ctx, publicationStampsKey{}, stamps)
	}
	err := w.indexer.coordinateRepositoryMutation(ctx, OutputEntryWatcherPatchGraph, func() error {
		idx := w.currentMutationIndexer()
		if idx == nil {
			return errWatcherIndexerMissing
		}
		observation := beginDerivedFanoutObservation(idx)
		defer observation.close()
		if !force && idx.deferGlobalPasses.Load() {
			w.markDeferredMutationTiers(frontier)
		}
		mode := incrementalPathMode{detectDeletions: true, forceExplicitFiles: force, publication: stamps,
			onRelations: func(bool) { w.markRelationsFrontier(frontier) }}
		var err error
		stamps.switchAttemptControlAt(patchExecutorControl, markPointPublication(ctx, PublicationPatchExecutionStarted))
		if owner := idx.repositoryMutationOwner; owner != nil && idx.repoPrefix != "" {
			result, err = owner.incrementalReindexRepoRawMode(idx.repoPrefix, paths, mode)
		} else {
			result, err = idx.incrementalWatcherPaths(idx.rootPath, paths, mode)
		}
		stamps.switchAttemptControlAt(patchAttemptFinalize, markPointPublication(ctx, PublicationPatchExecutionFinished))
		measured := observation.close()
		if err == nil {
			fanout = measured
		}
		return err
	})
	return result, fanout, err
}

func (w *Watcher) reindexStormPaths(paths []string, admitted ...map[string]uint64) (*IndexResult, error) {
	result, _, err := w.reindexStormPathsObserved(paths, admitted...)
	return result, err
}

func (w *Watcher) reindexStormPathsObserved(paths []string, admitted ...map[string]uint64) (*IndexResult, DerivedFanoutCompleteness, error) {
	if w.batchReindex != nil && (w.indexer == nil || w.indexer.repositoryMutationOwner == nil) {
		result, err := w.batchReindex(paths)
		return result, DerivedFanoutCompleteness{}, err
	}
	if w.indexer == nil || w.indexer.rootPath == "" {
		return nil, DerivedFanoutCompleteness{}, fmt.Errorf("watcher: index root is not initialized")
	}
	frontier := w.mutationTierFrontier(paths)
	if len(admitted) > 0 {
		frontier = admitted[0]
	}
	return w.reindexMutationPaths(paths, false, frontier)
}

func (gw *GitWatcher) reindexChangedPaths(paths []string) (*IndexResult, error) {
	if gw.batchReindex != nil {
		return gw.batchReindex(paths)
	}
	if gw.indexer == nil {
		return nil, fmt.Errorf("git-watcher: indexer is not initialized")
	}
	return gw.indexer.IncrementalReindexPaths(gw.repoPath, paths)
}

// resolveIncrementalRepoMutation runs one same-repo pass and one coordinated
// cross-repo outgoing-plus-incoming pass for a complete receipt frontier or,
// when the store cannot certify its eviction shape, the indexer's conservative
// successful-file frontier. A whole-graph fallback is reserved for the
// exceptional case where neither source yields any safe scope.
// It returns the files where passes may have rebound edges, or nil when a
// name-based or whole-graph pass may have changed edges outside that frontier.
func (mi *MultiIndexer) resolveIncrementalRepoMutation(
	repoPrefix string,
	result *IndexResult,
	receipt *graph.MutationReceipt,
	batch *reparsePendingEnrichmentBatch,
) []string {
	return mi.resolveIncrementalRepoMutationMode(repoPrefix, result, receipt, batch, false)
}

func filterSameRepoPaths(repoPrefix string, paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	if repoPrefix == "" {
		return appendUniqueSorted(nil, paths...)
	}
	var out []string
	for _, p := range paths {
		if p != "" && graph.RepoPrefixOfID(p) == repoPrefix {
			out = append(out, p)
		}
	}
	return appendUniqueSorted(nil, out...)
}

func excludeForeignPaths(repoPrefix string, paths []string, foreignGroups ...[]string) []string {
	if repoPrefix == "" || len(paths) == 0 {
		return paths
	}
	var foreignSet map[string]struct{}
	for _, group := range foreignGroups {
		for _, f := range group {
			if f != "" && graph.RepoPrefixOfID(f) != repoPrefix {
				if foreignSet == nil {
					foreignSet = make(map[string]struct{})
				}
				foreignSet[f] = struct{}{}
			}
		}
	}
	if len(foreignSet) == 0 {
		return paths
	}
	var out []string
	for i, p := range paths {
		if _, drop := foreignSet[p]; drop {
			if out == nil {
				out = make([]string, 0, len(paths)-1)
				out = append(out, paths[:i]...)
			}
			continue
		}
		if out != nil {
			out = append(out, p)
		}
	}
	if out == nil {
		return paths
	}
	return out
}

func (mi *MultiIndexer) resolveIncrementalRepoMutationMode(
	repoPrefix string,
	result *IndexResult,
	receipt *graph.MutationReceipt,
	batch *reparsePendingEnrichmentBatch,
	exactPointSemantic bool,
) []string {
	files, needed, exact := incrementalResolutionFrontier(result, receipt)
	fallbackWholeRepo := needed && len(files) == 0 && !exact
	wide := false
	if result == nil || result.DeletedFileCount > 0 {
		batch.dropDeferredPriorBindings()
	}
	var crossRepoFiles []string
	if len(files) > 0 {
		crossRepoFiles = appendUniqueSorted(crossRepoFiles, files...)
	}
	var sameRepoRenamed, foreignRepoRenamed []string
	if batch != nil {
		if len(batch.npmConsumerFiles) > 0 {
			crossRepoFiles = appendUniqueSorted(crossRepoFiles, batch.npmConsumerFiles...)
		}
		if len(batch.renamedRequireCallers) > 0 {
			crossRepoFiles = appendUniqueSorted(crossRepoFiles, batch.renamedRequireCallers...)
			for _, f := range batch.renamedRequireCallers {
				if f == "" {
					continue
				}
				if repoPrefix == "" || graph.RepoPrefixOfID(f) == repoPrefix {
					sameRepoRenamed = append(sameRepoRenamed, f)
				} else {
					foreignRepoRenamed = append(foreignRepoRenamed, f)
				}
			}
			if len(sameRepoRenamed) > 0 {
				sameRepoRenamed = appendUniqueSorted(nil, sameRepoRenamed...)
			}
			if len(foreignRepoRenamed) > 0 {
				foreignRepoRenamed = appendUniqueSorted(nil, foreignRepoRenamed...)
			}
		}
	}
	if result != nil && len(result.DerivedInvalidation.Files) > 0 {
		crossRepoFiles = appendUniqueSorted(crossRepoFiles, result.DerivedInvalidation.Files...)
	}
	var foreignAffected []string
	if batch != nil && repoPrefix != "" {
		if len(files) > 0 {
			files = excludeForeignPaths(repoPrefix, files, batch.npmConsumerFiles, batch.renamedRequireCallers)
		}
		foreignAffected = batch.takeForeignDeferredAffected(repoPrefix, batch.npmConsumerFiles, batch.renamedRequireCallers)
	}
	if !fallbackWholeRepo && len(sameRepoRenamed) > 0 {
		files = appendUniqueSorted(files, sameRepoRenamed...)
		needed = true
	}
	idx := mi.GetIndexer(repoPrefix)
	if !needed || len(files) == 0 || idx == nil {
		batch.publicationStamps().markSharedOptionalDisposition("patch_analysis", "resolution_catchup_not_entered")
	}
	if needed && len(files) > 0 && idx != nil {
		resolvedFiles, affectedWriteRefused := idx.runIncrementalResolutionCatchup(files, batch, func(frontier []string) {
			if idx.incrementalResolveFilesHook != nil {
				idx.incrementalResolveFilesHook(frontier)
				return
			}
			stats := mi.runMasterResolveFilesObserved(frontier, false, idx.resolver, batch.publicationStamps().mutationResolveMutexObserver())
			idx.observePointRebind(batch, stats)
			if stats != nil && stats.WriteRefused && result != nil && result.resolutionErr == nil {
				result.resolutionErr = resolver.ErrReindexWriteRefused
			}
		})
		if affectedWriteRefused && result != nil && result.resolutionErr == nil {
			result.resolutionErr = resolver.ErrReindexWriteRefused
		}
		if len(resolvedFiles) > 0 {
			crossRepoFiles = appendUniqueSorted(crossRepoFiles, resolvedFiles...)
		}
	} else if needed && len(files) > 0 {
		resolve := batch.publicationStamps().beginPatchLap(patchResolve)
		if stats := mi.runMasterResolveFilesObserved(files, false, nil, batch.publicationStamps().mutationResolveMutexObserver()); stats != nil && stats.WriteRefused && result != nil && result.resolutionErr == nil {
			result.resolutionErr = resolver.ErrReindexWriteRefused
		}
		resolve.end()
	} else if fallbackWholeRepo {
		wide = true
		scope := map[string]struct{}{repoPrefix: {}}
		if repoPrefix == "" {
			scope = nil
		}
		resolve := batch.publicationStamps().beginPatchLap(patchResolve)
		if err := mi.runMasterResolve(scope, false); err != nil && result != nil && result.resolutionErr == nil {
			result.resolutionErr = err
		}
		resolve.end()
		// No scoped frontier survived. Refresh any known files without adding a
		// second graph-wide dataflow or durable-fact scan.
		if idx != nil && (result != nil || len(sameRepoRenamed) > 0) {
			var known []string
			if result != nil && len(result.DerivedInvalidation.Files) > 0 {
				known = appendUniqueSorted(known, result.DerivedInvalidation.Files...)
			}
			if len(sameRepoRenamed) > 0 {
				known = appendUniqueSorted(known, sameRepoRenamed...)
			}
			if len(known) > 0 {
				crossRepoFiles = appendUniqueSorted(crossRepoFiles, known...)
				idx.observeIncrementalCatchup("dataflow", known)
				idx.materializeDataflowParamsForFiles(known)
				idx.observeIncrementalCatchup("ref_facts", known)
				idx.persistRefFactsForFiles(known)
			}
		}
	}
	if needed && !fallbackWholeRepo && receipt != nil && receipt.Complete && len(receipt.EvictedNames) > 0 {
		names := batch.publicationStamps().beginPatchLap(patchResolve)
		vanished := vanishedReceiptNames(mi.graph, receipt)
		wide = wide || len(vanished) > 0
		if stats := mi.runMasterResolveNames(vanished); stats != nil && stats.WriteRefused && result != nil && result.resolutionErr == nil {
			result.resolutionErr = resolver.ErrReindexWriteRefused
		}
		names.end()
	}

	var semanticFiles []string
	if idx != nil && result != nil {
		if exactPointSemantic {
			semanticFiles = idx.runIncrementalPointSemantic(result.DerivedInvalidation.Files)
		} else {
			semanticFiles = idx.runIncrementalWatcherSemantic(result.DerivedInvalidation.Files)
		}
		if len(semanticFiles) > 0 {
			crossRepoFiles = appendUniqueSorted(crossRepoFiles, semanticFiles...)
		}
	}
	if needed || len(semanticFiles) > 0 || (batch != nil && (len(batch.npmConsumerFiles) > 0 || len(batch.renamedRequireCallers) > 0)) {
		if idx != nil {
			idx.observeIncrementalCatchup("cross_repo", crossRepoFiles)
		}
		cross := batch.publicationStamps().beginPatchLap(patchResolve)
		if len(crossRepoFiles) > 0 {
			if stats := mi.runCrossRepoResolveMutationFrontiersObserved(crossRepoFiles, crossRepoFiles, crossRepoFiles, batch.publicationStamps().mutationResolveMutexObserver()); stats != nil && stats.WriteRefused && result != nil && result.resolutionErr == nil {
				result.resolutionErr = resolver.ErrReindexWriteRefused
			}
		} else {
			wide = true
			if err := mi.runCrossRepoResolveContext(context.Background(), false); err != nil {
				mi.logger.Error("cross-repo resolve", zap.Error(err))
				if result != nil && result.resolutionErr == nil {
					result.resolutionErr = err
				}
			}
		}
		cross.end()
		var foreignPostCrossRepo []string
		if len(foreignRepoRenamed) > 0 {
			foreignPostCrossRepo = appendUniqueSorted(foreignPostCrossRepo, foreignRepoRenamed...)
		}
		if len(foreignAffected) > 0 {
			foreignPostCrossRepo = appendUniqueSorted(foreignPostCrossRepo, foreignAffected...)
		}
		if batch != nil && result != nil && result.DeletedFileCount > 0 && repoPrefix != "" && len(batch.npmConsumerFiles) > 0 {
			var deletedForeignConsumers []string
			for _, f := range batch.npmConsumerFiles {
				if f != "" && graph.RepoPrefixOfID(f) != repoPrefix {
					deletedForeignConsumers = append(deletedForeignConsumers, f)
				}
			}
			if len(deletedForeignConsumers) > 0 {
				foreignPostCrossRepo = appendUniqueSorted(foreignPostCrossRepo, deletedForeignConsumers...)
			}
		}
		if len(foreignPostCrossRepo) > 0 {
			materializeDataflowParamsForFilesInGraph(mi.graph, foreignPostCrossRepo)
			byOwner := make(map[string][]string)
			var owners []string
			for _, f := range foreignPostCrossRepo {
				owner := graph.RepoPrefixOfID(f)
				if _, exists := byOwner[owner]; !exists {
					owners = append(owners, owner)
				}
				byOwner[owner] = append(byOwner[owner], f)
			}
			sort.Strings(owners)
			for _, owner := range owners {
				persistRefFactsForFilesInGraph(mi.graph, owner, byOwner[owner], mi.logger)
			}
		}
	}
	if wide {
		return nil
	}
	return crossRepoFiles
}
