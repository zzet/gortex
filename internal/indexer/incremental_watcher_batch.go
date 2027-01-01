package indexer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/resolver"
)

const (
	maxOpportunisticRetryFiles       = 16
	opportunisticRetryResolveTimeout = 50 * time.Millisecond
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
	batch = &reparsePendingEnrichmentBatch{pointPublicationTarget: mode.pointPublicationTarget, deferResolverCatchup: true, publication: mode.publication, readRepair: mode.readRepair, sourceEditReads: mode.sourceEditReads, pointPreparation: mode.pointPreparation, relationsRead: mode.relationsRead, overtaken: mode.overtaken}
	if p := mode.reconcilePublication; p != nil {
		p.idx = idx
		batch.reconcilePublication = p
	}
	batch.takeCarriedEvidence(mode.carried)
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
	canCertify bool,
	resolveFiles func([]string) *resolver.ResolveStats,
) ([]string, bool) {
	steps, out := idx.incrementalResolutionCatchupSteps(files, batch, canCertify, false, resolveFiles)
	for _, step := range steps {
		step()
	}
	return out.factFiles, out.refused
}

// resolutionCatchupOutcome is what the catch-up steps leave for the rest of
// the tail; it is complete once the last step has run.
type resolutionCatchupOutcome struct {
	factFiles []string
	refused   bool
	// rebound are the files, other than the caught-up ones, whose references
	// the resolver bound. The dataflow step moves their arguments and results
	// to the callee's parameters, and the facts step writes their facts too; a
	// refusal before it adds them to factFiles, because the retry sees the
	// references as bound and must be told whose facts are still to write.
	rebound []string
	// restored are the files whose waiting references bound back to the same
	// declaration they previously held (a restub round trip). They are kept
	// separate from rebound so dataflow/ref-facts/retry behavior is unchanged,
	// while semantic Go Use refresh still runs on them.
	restored []string
}

// openBookkeepingLap returns the end of the batch's bookkeeping lap, opening
// it if needed. One lap covers the affected-by and ref-fact stages when they
// share a hold; parkCatchup ends it when they do not.
func (b *reparsePendingEnrichmentBatch) openBookkeepingLap() func() {
	if b == nil {
		return func() {}
	}
	if b.endBookkeeping == nil {
		lap := b.publicationStamps().beginPatchLap(patchBookkeeping)
		b.endBookkeeping = func() {
			b.endBookkeeping = nil
			lap.end()
		}
	}
	return b.endBookkeeping
}

// incrementalResolutionCatchupSteps is runIncrementalResolutionCatchup cut at
// its stage boundaries, so a watcher hold can release the repository lane
// between two of them (catchup_carry.go). splitAffected also cuts the
// affected-by stage, for work that runs in such holds: a pass over one file
// costs its own index preparation, which buys nothing where no hold can end.
func (idx *Indexer) incrementalResolutionCatchupSteps(
	files []string,
	batch *reparsePendingEnrichmentBatch,
	canCertify bool,
	splitAffected bool,
	resolveFiles func([]string) *resolver.ResolveStats,
) ([]func(), *resolutionCatchupOutcome) {
	out := &resolutionCatchupOutcome{}
	files = appendUniqueSorted(nil, files...)
	if len(files) == 0 {
		return nil, out
	}
	// The apply completed the affected set before its catch-up was planned.
	affected := batch.deferredAffectedPlan()
	added := batch.takeAddedDeclarations()
	resolveRefused := false
	resolveStep := func() {
		inStructuralReplaceWindow("resolverCatchup", files)
		idx.observeIncrementalCatchup("resolve", files)
		resolve := batch.publicationStamps().beginPatchLap(patchResolve)
		idx.resolveWithDeferredEvidence(batch, func() {
			stats := resolveFiles(files)
			batch.retainUncertainParentBindings(files, stats)
			out.rebound = idx.reboundFactFiles(stats)
			out.restored = idx.restoredFactFiles(stats)
			batch.recordResolveStats(stats)
			if stats != nil && (stats.WriteRefused || len(stats.DroppedFiles) > 0) {
				out.refused = true
			}
			var partialNames []string
			if batch != nil {
				partialNames, batch.rebindPartialNames = batch.rebindPartialNames, nil
			}
			if stats != nil && len(stats.RebindPartialNames) > 0 {
				partialNames = appendUniqueSorted(partialNames, stats.RebindPartialNames...)
			}
			if len(partialNames) > 0 && idx.resolver != nil {
				nameStats := idx.resolver.ResolveIncomingForNames(partialNames, []string{idx.repoPrefix})
				batch.recordResolveStats(nameStats)
				out.rebound = appendUniqueSorted(out.rebound, idx.reboundFactFiles(nameStats)...)
				out.restored = appendUniqueSorted(out.restored, idx.restoredFactFiles(nameStats)...)
				if nameStats != nil && (nameStats.WriteRefused || len(nameStats.DroppedFiles) > 0) {
					out.refused = true
				}
			}
			if batch != nil && len(batch.phpDeletionDispatchFiles) > 0 && (stats == nil || !stats.WriteRefused) {
				idx.dispatchDeletionImporterPHPFiles(batch.phpDeletionDispatchFiles)
				batch.phpDeletionDispatchFiles = nil
			}
		})
		resolve.end()
		resolveRefused = out.refused
		out.factFiles = appendUniqueSorted(files, affected.files...)
		if out.refused {
			out.factFiles = appendUniqueSorted(out.factFiles, out.rebound...)
		}
	}
	steps := []func(){resolveStep}
	affectedStep := func(run func()) {
		steps = append(steps, func() {
			if resolveRefused {
				return
			}
			// Measure this concrete follow-up block, not a gap inferred between two
			// resolver laps. The attempt's existing ordered collector rejects overlap.
			batch.openBookkeepingLap()
			run()
		})
	}
	changedDataflow := func() {
		idx.observeIncrementalCatchup("dataflow", files)
		idx.materializeDataflowParamsForFiles(appendUniqueSorted(files, out.rebound...))
	}
	record := func(stats *resolver.ResolveStats) {
		batch.recordResolveStats(stats)
		out.refused = stats != nil && (stats.WriteRefused || len(stats.DroppedFiles) > 0)
	}
	if splitAffected && len(affected.files) > 0 {
		for i, group := range affectedHolds(affected.files) {
			affectedStep(func() {
				if i == 0 {
					changedDataflow()
				}
				// After a refusal the retry owns every affected file (factFiles).
				if !out.refused {
					record(idx.rebindAffectedFiles(group))
				}
			})
		}
		affectedStep(func() { idx.synthesizeAffectedExternalCalls(affected.files) })
	} else {
		affectedStep(func() {
			changedDataflow()
			record(idx.executeAffectedByPlan(affected))
		})
	}
	if len(added) > 0 {
		// After the affected set, in a step of its own: the references are
		// parked and decided again in it, so no reader sees them open.
		affectedStep(func() {
			if out.refused {
				return // the old targets stay
			}
			taken := make(map[string]struct{}, len(affected.files))
			for _, f := range affected.files {
				taken[f] = struct{}{}
			}
			rebound, stats := idx.rebindIntroducedNames(added, files, taken, batch)
			// The retry, if any, resolves these files' open references.
			out.factFiles = appendUniqueSorted(out.factFiles, rebound...)
			out.rebound = appendUniqueSorted(out.rebound, rebound...)
			out.rebound = appendUniqueSorted(out.rebound, idx.reboundFactFiles(stats)...)
			out.restored = appendUniqueSorted(out.restored, idx.restoredFactFiles(stats)...)
			record(stats)
		})
	}
	factsStep := func() {
		if resolveRefused {
			return
		}
		// Facts are rebuilt once, after both resolver frontiers are current. This
		// avoids one delete/set transaction per structural chunk and also ensures an
		// affected caller that degraded to a stub drops its stale durable fact.
		endBookkeeping := batch.openBookkeepingLap()
		persisted := appendUniqueSorted(out.factFiles, out.rebound...)
		idx.observeIncrementalCatchup("ref_facts", persisted)
		if !idx.persistRefFactsAndCertify(persisted, batch, canCertify && !out.refused) {
			idx.persistRefFactsForFiles(persisted)
		}
		endBookkeeping()
	}
	return append(steps, factsStep), out
}

// affectedHolds groups the affected files so that resolving the groups one
// after the other binds what resolving them together does. The rules for Go
// read no edge another file's pass writes, so each Go file stands alone. Those
// for other languages do (inherited PHP methods, re-exported JS names, C#
// usings, Rust modules), so their files share one group.
func affectedHolds(files []string) [][]string {
	var groups [][]string
	var together []string
	for _, file := range files {
		if strings.HasSuffix(file, ".go") {
			groups = append(groups, []string{file})
		} else {
			together = append(together, file)
		}
	}
	if len(together) > 0 {
		groups = append(groups, together)
	}
	return groups
}

// persistRefFactsAndCertify refreshes the ref facts and certifies the
// batch's resolution inputs in one transaction when canCertify (the caller
// knows no later pass of this catch-up rebinds) and certifiesAtRefFacts
// hold. On success finishResolutionPass sees the inputs already applied and
// writes no digest of its own. It reports whether it wrote the facts.
func (idx *Indexer) persistRefFactsAndCertify(factFiles []string, batch *reparsePendingEnrichmentBatch, canCertify bool) bool {
	if !canCertify {
		return false
	}
	certFiles := uniqueSortedRefFactPaths(factFiles)
	if len(certFiles) == 0 {
		return false
	}
	store, ok := idx.certifiesAtRefFacts(batch)
	if !ok {
		return false
	}
	if err := store.ReplaceRefFactsForFilesAndCertify(idx.repoPrefix, certFiles, batch.resolution.inputs.digest); err != nil {
		// Nothing was written; the ordinary refresh and stamp run instead.
		idx.logger.Debug("ref-facts: certify fold failed", zap.Error(err))
		return false
	}
	idx.appliedResolution.Store(batch.resolution.inputs)
	return true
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

func (idx *Indexer) refreshGoUses(files []string, requireWatchEnrich bool) []string {
	if idx == nil || idx.semanticMgr == nil || !idx.semanticMgr.Enabled() ||
		!idx.semanticMgr.HasProviders() || (requireWatchEnrich && !idx.semanticMgr.EnrichesOnWatch()) {
		return nil
	}
	paths := appendUniqueSorted(nil, files...)
	if len(paths) == 0 {
		return nil
	}
	fence := idx.deferredEnrichFence()
	if fence.Withdrawn() {
		return nil
	}
	idx.observeIncrementalCatchup("semantic", paths)
	failed := false
	if _, err := idx.semanticMgr.RefreshFileUsesWithin(fence.Context(), idx.graph, idx.repoPrefix, idx.rootPath, "go", paths); err != nil {
		idx.logger.Debug("indexer: rebound Go semantic Use refresh failed",
			zap.Strings("files", paths), zap.Error(err))
		failed = true
	}
	pending := make(map[string]bool, len(paths))
	for _, graphPath := range paths {
		pending[graphPath] = failed
	}
	idx.setReparsePendingEnrichments(pending)
	return paths
}

func (idx *Indexer) refreshReboundGoUses(reboundFiles []string) []string {
	return idx.refreshGoUses(reboundFiles, true)
}

func (idx *Indexer) refreshRestoredGoUses(restoredFiles []string) []string {
	return idx.refreshGoUses(restoredFiles, false)
}

func excludeGraphPaths(paths, excluded []string) []string {
	if len(paths) == 0 || len(excluded) == 0 {
		return paths
	}
	drop := make(map[string]struct{}, len(excluded))
	for _, p := range excluded {
		drop[p] = struct{}{}
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, ok := drop[p]; !ok {
			out = append(out, p)
		}
	}
	return out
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
	if result.retriedResolution {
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

	if idx.finishParkedCatchup() {
		defer func() { topologyChanged = true }()
	}
	eviction := idx.evictFileIncrementalRaw(path)
	eviction.batch.dropPriorJSForwarders()
	result := eviction.result
	if result.mutationErr != nil {
		return 0, 0, result.mutationErr
	}
	files, needed, exact := incrementalResolutionFrontier(result, nil)
	fallbackWholeRepo := needed && len(files) == 0 && !exact
	var renamedCallers []string
	if eviction.batch != nil && len(eviction.batch.renamedRequireCallers) > 0 {
		renamedCallers = filterSameRepoPaths(idx.repoPrefix, eviction.batch.renamedRequireCallers)
	}
	if !fallbackWholeRepo {
		if eviction.batch != nil && len(eviction.batch.bindingCallers) > 0 {
			files = appendUniqueSorted(files, eviction.batch.bindingCallers...)
			needed = true
		}
		if len(renamedCallers) > 0 {
			files = appendUniqueSorted(files, renamedCallers...)
			needed = true
		}
	}
	resolutionRefused := false
	retryFull := false
	var factFiles []string
	if needed && !fallbackWholeRepo && len(files) > 0 {
		var affectedWriteRefused bool
		factFiles, affectedWriteRefused = idx.runIncrementalResolutionCatchup(files, eviction.batch, false, func(frontier []string) *resolver.ResolveStats {
			if idx.incrementalResolveFilesHook != nil {
				return idx.incrementalResolveFilesHook(frontier)
			}
			return idx.resolver.ResolveFilesAndIncomingObserved(frontier, eviction.batch.publicationStamps().mutationResolveMutexObserver())
		})
		if affectedWriteRefused {
			resolutionRefused = true
		}
	} else if fallbackWholeRepo {
		idx.observeIncrementalCatchup("resolve", nil)
		resolveErr := idx.resolveAll()
		if resolveErr != nil {
			idx.logger.Error("indexer: full resolution failed", zap.Error(resolveErr))
			eviction.batch.recordCatchupErr(resolveErr)
			if errors.Is(resolveErr, resolver.ErrReindexWriteRefused) {
				resolutionRefused = true
				retryFull = true
			}
		}
		if resolveErr == nil {
			var known []string
			if eviction.batch != nil && len(eviction.batch.bindingCallers) > 0 {
				known = appendUniqueSorted(known, eviction.batch.bindingCallers...)
			}
			if len(renamedCallers) > 0 {
				known = appendUniqueSorted(known, renamedCallers...)
			}
			if len(known) > 0 {
				idx.observeIncrementalCatchup("dataflow", known)
				idx.materializeDataflowParamsForFiles(known)
				idx.observeIncrementalCatchup("ref_facts", known)
				idx.persistRefFactsForFiles(known)
			}
		}
	}
	if result != nil {
		eviction.batch.includeParentRebinds(&result.DerivedInvalidation)
	}
	if resolutionRefused {
		retrySaveFiles := appendUniqueSorted(files, factFiles...)
		var derived DerivedInvalidationPlan
		if result != nil {
			derived = result.DerivedInvalidation
		}
		idx.recordPendingResolutionRetry(retrySaveFiles, retryFull || !exact || len(retrySaveFiles) == 0, derived)
		if eviction.batch != nil && len(eviction.batch.resolution.dropped) == 0 {
			eviction.batch.resolution.retryScoped = true
		}
	}
	if evictedGlobals {
		idx.reresolveCSharpGlobalUsingDependents(
			[]string{graphPath}, map[string]struct{}{graphPath: {}}, eviction.batch)
	}
	if !resolutionRefused {
		idx.retireUnreferencedStdlibStubs()
	}
	eviction.batch.resolution.alwaysSuppressRefusal = true
	if err := idx.finishResolutionPass(eviction.batch.resolution); err != nil {
		return eviction.nodesRemoved, eviction.edgesRemoved, err
	}
	if result != nil && result.DeletedFileCount > 0 {
		if !resolutionRefused {
			idx.runIncrementalWatcherSemantic(result.DerivedInvalidation.Files)
		}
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

func cloneDerivedInvalidationPlan(p DerivedInvalidationPlan) DerivedInvalidationPlan {
	out := p
	if len(p.Files) > 0 {
		out.Files = append([]string(nil), p.Files...)
	}
	if len(p.TypeIDs) > 0 {
		out.TypeIDs = append([]string(nil), p.TypeIDs...)
	}
	if len(p.ContractGroups) > 0 {
		out.ContractGroups = append([]ContractGroupFrontier(nil), p.ContractGroups...)
	}
	if len(p.ContractSymbolIDs) > 0 {
		out.ContractSymbolIDs = append([]string(nil), p.ContractSymbolIDs...)
	}
	if len(p.ContractBridgeNodeIDs) > 0 {
		out.ContractBridgeNodeIDs = append([]string(nil), p.ContractBridgeNodeIDs...)
	}
	if len(p.HierarchyUnchanged) > 0 {
		out.HierarchyUnchanged = append([]string(nil), p.HierarchyUnchanged...)
	}
	if len(p.structuralFiles) > 0 {
		out.structuralFiles = append([]string(nil), p.structuralFiles...)
	}
	out.callerFiles = append([]string(nil), p.callerFiles...)
	return out
}

func pruneDerivedFiles(p DerivedInvalidationPlan, resolved []string) DerivedInvalidationPlan {
	out := cloneDerivedInvalidationPlan(p)
	if len(resolved) == 0 || (len(out.Files) == 0 && len(out.structuralFiles) == 0) {
		return out
	}
	drop := make(map[string]struct{}, len(resolved))
	for _, f := range resolved {
		drop[f] = struct{}{}
	}
	if len(out.Files) > 0 {
		kept := make([]string, 0, len(out.Files))
		for _, f := range out.Files {
			if _, ok := drop[f]; !ok {
				kept = append(kept, f)
			}
		}
		out.Files = kept
	}
	if len(out.structuralFiles) > 0 {
		kept := make([]string, 0, len(out.structuralFiles))
		for _, f := range out.structuralFiles {
			if _, ok := drop[f]; !ok {
				kept = append(kept, f)
			}
		}
		out.structuralFiles = kept
	}
	out.callerFiles = filesExcept(out.callerFiles, resolved)
	return out
}

func mergeDerivedNonFiles(dst *DerivedInvalidationPlan, src DerivedInvalidationPlan) {
	if dst == nil {
		return
	}
	nonFiles := src
	nonFiles.Files = nil
	nonFiles.structuralFiles, nonFiles.callerFiles = nil, nil
	nonFiles.InertFiles = 0
	nonFiles.BodyOnlyFiles = 0
	nonFiles.MetadataOnlyFiles = 0
	nonFiles.HierarchyUnchanged = nil
	dst.Merge(nonFiles)
}

func (idx *Indexer) partitionCarriedRetryFiles(
	carried []string,
	ownFiles []string,
	batch *reparsePendingEnrichmentBatch,
) (ownRetry []string, otherRetry []string) {
	if len(carried) == 0 {
		return nil, nil
	}
	if batch != nil && batch.requestedFullRoot {
		return append([]string(nil), carried...), nil
	}
	ownSet := make(map[string]struct{}, len(ownFiles))
	for _, f := range ownFiles {
		ownSet[f] = struct{}{}
	}
	var scopeRels map[string]bool
	if batch != nil {
		scopeRels = batch.requestedScopeRels
	}
	for _, gp := range carried {
		if _, ok := ownSet[gp]; ok {
			ownRetry = append(ownRetry, gp)
			continue
		}
		if idx != nil && len(scopeRels) > 0 {
			if rel, owned := idx.graphPathRelKey(gp); owned && relPathInScope(rel, scopeRels) {
				ownRetry = append(ownRetry, gp)
				continue
			}
		}
		otherRetry = append(otherRetry, gp)
	}
	return ownRetry, otherRetry
}

func (idx *Indexer) excludeFailedGraphPaths(graphPaths []string, failedAbs []string) []string {
	if len(graphPaths) == 0 || len(failedAbs) == 0 || idx == nil {
		return graphPaths
	}
	failedGraph := make(map[string]struct{}, len(failedAbs))
	for _, p := range failedAbs {
		if p == "" {
			continue
		}
		failedGraph[idx.prefixPath(idx.relKey(p))] = struct{}{}
		failedGraph[filepath.ToSlash(p)] = struct{}{}
	}
	out := make([]string, 0, len(graphPaths))
	for _, gp := range graphPaths {
		if _, failed := failedGraph[gp]; !failed {
			out = append(out, gp)
		}
	}
	return out
}

func (idx *Indexer) recordPendingResolutionRetry(files []string, full bool, derived DerivedInvalidationPlan) {
	if idx == nil {
		return
	}
	refusals := idx.pendingResolutionRefusals.Add(1)
	idx.pendingResolutionMu.Lock()
	if full {
		idx.pendingResolutionFull = true
	}
	if len(files) > 0 {
		if idx.pendingResolutionFiles == nil {
			idx.pendingResolutionFiles = make(map[string]struct{}, len(files))
		}
		for _, f := range files {
			if f != "" {
				idx.pendingResolutionFiles[f] = struct{}{}
			}
		}
	}
	// Carry the derived-pass invalidation flags/frontiers without inflating
	// non-topology file counters on the retry pass.
	derived.InertFiles = 0
	derived.BodyOnlyFiles = 0
	derived.MetadataOnlyFiles = 0
	derived.HierarchyUnchanged = nil
	idx.pendingResolutionDerived.Merge(derived)
	queuedFiles := len(idx.pendingResolutionFiles)
	queuedFull := idx.pendingResolutionFull
	idx.pendingResolutionMu.Unlock()
	if idx.logger != nil {
		idx.logger.Warn("indexer: queued pending resolution retry after refused write",
			zap.String("repo", idx.repoPrefix),
			zap.Int("queued_files", queuedFiles),
			zap.Bool("full", queuedFull),
			zap.Uint64("refusals", refusals))
	}
}

func (idx *Indexer) takePendingResolutionRetry() ([]string, bool, DerivedInvalidationPlan) {
	if idx == nil {
		return nil, false, DerivedInvalidationPlan{}
	}
	idx.pendingResolutionMu.Lock()
	defer idx.pendingResolutionMu.Unlock()
	full := idx.pendingResolutionFull
	idx.pendingResolutionFull = false
	derived := idx.pendingResolutionDerived
	idx.pendingResolutionDerived = DerivedInvalidationPlan{}
	if len(idx.pendingResolutionFiles) == 0 {
		return nil, full, derived
	}
	files := make([]string, 0, len(idx.pendingResolutionFiles))
	for f := range idx.pendingResolutionFiles {
		files = append(files, f)
	}
	sort.Strings(files)
	idx.pendingResolutionFiles = nil
	return files, full, derived
}

func (idx *Indexer) hasPendingResolutionRetry() bool {
	if idx == nil {
		return false
	}
	idx.pendingResolutionMu.Lock()
	defer idx.pendingResolutionMu.Unlock()
	return idx.pendingResolutionFull || len(idx.pendingResolutionFiles) > 0
}

// owesResolution reports whether the repository's resolution is not complete: a
// retry is queued, or passes left parked references in the incoming backlog. The
// backlog alone holds back only the certificate. Every catch-up goes on with it,
// also one that was parked, so it needs no retry of its own.
func (idx *Indexer) owesResolution() bool {
	return idx.hasPendingResolutionRetry() || idx.resolver.OwesIncoming()
}

func (idx *Indexer) incrementalWatcherPaths(root string, paths []string, mode incrementalPathMode) (*IndexResult, error) {
	// The coordinator owns the repository lane before invoking this executor.
	// Take the reachability topology gate second and retain it through resolver
	// and derived catch-up so readers observe the complete old or new graph.
	gate := mode.publication.beginPatchLap(patchGateWait)
	finishTopologyMutation := reach.BeginTopologyMutation(idx.graph)
	gate.end()
	topology := &catchupTopology{unknown: true}
	defer func() { finishTopologyMutation(topology.changed || topology.unknown) }()

	result, err := idx.applyAndRunCatchup(root, paths, mode, topology, idx.startStandaloneCatchup)
	if err != nil {
		return result, err
	}
	return result, nil
}

// startStandaloneCatchup plans the complete resolver, semantic and derived
// tail of one applied mutation for an Indexer outside a MultiIndexer.
func (idx *Indexer) startStandaloneCatchup(work *catchupWork) *catchupRun {
	result, receipt, batch, mode := work.result, work.receipt, work.batch, &work.mode
	run := &catchupRun{work: work}
	step := func(fn func()) { run.steps = append(run.steps, fn) }
	files, needed, exact := incrementalResolutionFrontier(result, receipt)
	fallbackWholeRepo := needed && len(files) == 0 && !exact
	var renamedCallers []string
	if batch != nil && len(batch.renamedRequireCallers) > 0 {
		renamedCallers = filterSameRepoPaths(idx.repoPrefix, batch.renamedRequireCallers)
	}
	var carriedRetryFiles []string
	var ownRetryFiles []string
	var otherRetryFiles []string
	var retryDerivedCopy DerivedInvalidationPlan
	hadCarriedRetry := false
	carriedRetryFull := false
	if retryFiles, retryFull, retryDerived := idx.takePendingResolutionRetry(); retryFull || len(retryFiles) > 0 {
		hadCarriedRetry = true
		carriedRetryFull = retryFull
		carriedRetryFiles = retryFiles
		retryDerivedCopy = cloneDerivedInvalidationPlan(retryDerived)
		if retryFull || fallbackWholeRepo {
			if result != nil {
				result.retriedResolution = true
				result.DerivedInvalidation.Merge(retryDerivedCopy)
				result.joinRetryFiles(retryFiles)
			}
			needed = true
			exact = false
			files = nil
		} else if idx.hasUncertifiedInputChange() {
			ownRetryFiles = append([]string(nil), retryFiles...)
			if result != nil {
				result.retriedResolution = true
				result.DerivedInvalidation.Merge(retryDerivedCopy)
				result.joinRetryFiles(retryFiles)
			}
			files = appendUniqueSorted(files, retryFiles...)
			needed = true
		} else {
			ownRetryFiles, otherRetryFiles = idx.partitionCarriedRetryFiles(retryFiles, files, batch)
			if len(ownRetryFiles) > 0 {
				if result != nil {
					result.retriedResolution = true
					if len(otherRetryFiles) == 0 {
						result.DerivedInvalidation.Merge(retryDerivedCopy)
					} else {
						mergeDerivedNonFiles(&result.DerivedInvalidation, retryDerivedCopy)
					}
					result.joinRetryFiles(ownRetryFiles)
				}
				files = appendUniqueSorted(files, ownRetryFiles...)
				needed = true
			}
		}
	}
	fallbackWholeRepo = fallbackWholeRepo || carriedRetryFull
	if fallbackWholeRepo {
		// The full resolver bypasses the scoped old-target comparison. Keep
		// only this batch's recorded parent surfaces, including if the fence
		// fails and the widened resolution has to be retried later.
		batch.retainParentBindingsForInference(nil, true)
		if result != nil {
			batch.includeParentRebinds(&result.DerivedInvalidation)
		}
	}
	if !fallbackWholeRepo {
		if batch != nil && len(batch.bindingCallers) > 0 {
			files = appendUniqueSorted(files, batch.bindingCallers...)
			needed = true
		}
		if len(renamedCallers) > 0 {
			files = appendUniqueSorted(files, renamedCallers...)
			needed = true
		}
	}
	// Every reparse of this mutation has run; the catch-up re-binds the
	// forwarding edges these stood in for.
	batch.dropPriorJSForwarders()
	if result == nil || result.DeletedFileCount > 0 {
		batch.dropDeferredPriorBindings()
	}
	if !needed || len(files) == 0 {
		mode.publication.markSharedOptionalDisposition("patch_analysis", "resolution_catchup_not_entered")
	}
	syncBatchErr := func() {
		if result == nil || result.resolutionErr != nil || batch == nil {
			return
		}
		if batch.resolutionWriteRefused() {
			if batch.resolution.catchupErr != nil {
				result.resolutionErr = batch.resolution.catchupErr
			} else {
				result.resolutionErr = resolver.ErrReindexWriteRefused
			}
		} else if batch.resolution.catchupErr != nil {
			result.resolutionErr = batch.resolution.catchupErr
		}
	}
	syncBatchErr()
	// The catch-up's resolver frontier does not add or remove declarations,
	// so the vanished names are read once, here.
	var vanished []string
	if needed && !fallbackWholeRepo && receipt != nil && receipt.Complete && len(receipt.EvictedNames) > 0 {
		vanished = vanishedReceiptNames(idx.graph, receipt)
	}
	catchupRuns := (needed && (fallbackWholeRepo || len(files) > 0)) || len(otherRetryFiles) > 0
	if catchupRuns && catchupNeedsFence(batch, hadCarriedRetry, fallbackWholeRepo, files, len(vanished)) {
		if err := idx.ensureResolutionFenced(batch); err != nil {
			// No resolver write runs unfenced. The taken retry and this
			// save's frontier wait for the next mutation.
			batch.recordCatchupErr(err)
			syncBatchErr()
			retryDerived := retryDerivedCopy
			if result != nil {
				retryDerived = cloneDerivedInvalidationPlan(result.DerivedInvalidation)
				retryDerived.Merge(retryDerivedCopy)
			}
			idx.recordPendingResolutionRetry(appendUniqueSorted(appendUniqueSorted(nil, files...), carriedRetryFiles...),
				!exact || fallbackWholeRepo || carriedRetryFull || len(vanished) > 0, retryDerived)
			needed, fallbackWholeRepo = false, false
			ownRetryFiles, otherRetryFiles = nil, nil
		}
	}
	namesWriteRefused := false
	caught := &resolutionCatchupOutcome{}
	afterCatchup := func() {}
	if needed && !fallbackWholeRepo && len(files) > 0 {
		canCertify := len(vanished) == 0 && len(otherRetryFiles) == 0 && !hadCarriedRetry &&
			(result == nil || (result.resolutionErr == nil && len(result.FailedFiles) == 0)) && !idx.semanticRunsOnWatch()
		var steps []func()
		steps, caught = idx.incrementalResolutionCatchupSteps(files, batch, canCertify, len(work.bodies) > 0, func(frontier []string) *resolver.ResolveStats {
			if idx.incrementalResolveFilesHook != nil {
				return idx.incrementalResolveFilesHook(frontier)
			}
			stats := idx.resolver.ResolveFilesAndIncomingObserved(frontier, batch.publicationStamps().mutationResolveMutexObserver())
			idx.observePointRebind(batch, stats)
			return stats
		})
		run.steps = append(run.steps, steps...)
		afterCatchup = func() {
			if caught.refused && result != nil && result.resolutionErr == nil {
				result.resolutionErr = resolver.ErrReindexWriteRefused
			}
			syncBatchErr()
			if result != nil && result.resolutionErr != nil {
				if len(vanished) > 0 {
					namesWriteRefused = true
				}
			} else {
				names := mode.publication.beginPatchLap(patchResolve)
				nameStats := idx.resolveReceiptNames(vanished)
				batch.recordResolveStats(nameStats)
				idx.catchUpReboundFiles(nameStats)
				if nameStats != nil && (nameStats.WriteRefused || len(nameStats.DroppedFiles) > 0) {
					namesWriteRefused = true
				}
				names.end()
				syncBatchErr()
			}
		}
	} else if fallbackWholeRepo {
		idx.observeIncrementalCatchup("resolve", nil)
		resolve := mode.publication.beginPatchLap(patchResolve)
		if err := idx.resolveAll(); err != nil {
			idx.logger.Error("indexer: full resolution failed", zap.Error(err))
			batch.recordCatchupErr(err)
		}
		resolve.end()
		syncBatchErr()
		if result == nil || result.resolutionErr == nil {
			var known []string
			if batch != nil && len(batch.bindingCallers) > 0 {
				known = appendUniqueSorted(known, batch.bindingCallers...)
			}
			if len(renamedCallers) > 0 {
				known = appendUniqueSorted(known, renamedCallers...)
			}
			if len(known) > 0 {
				idx.observeIncrementalCatchup("dataflow", known)
				idx.materializeDataflowParamsForFiles(known)
				idx.observeIncrementalCatchup("ref_facts", known)
				idx.persistRefFactsForFiles(known)
			}
		}
	}
	var repairedFiles []string
	repairedAll := false
	step(func() {
		afterCatchup()
		if result == nil || result.resolutionErr == nil {
			if carriedRetryFull || (hadCarriedRetry && fallbackWholeRepo) {
				repairedAll = true
			} else if len(ownRetryFiles) > 0 {
				var failedAbs []string
				if result != nil {
					failedAbs = result.FailedFiles
				}
				repairedFiles = appendUniqueSorted(repairedFiles, idx.excludeFailedGraphPaths(ownRetryFiles, failedAbs)...)
			}
		}
		if result != nil {
			batch.includeParentRebinds(&result.DerivedInvalidation)
		}
		if result != nil && errors.Is(result.resolutionErr, resolver.ErrReindexWriteRefused) {
			result.ResolutionWriteRefused = true
			retrySaveFiles := appendUniqueSorted(appendUniqueSorted(files, caught.factFiles...), carriedRetryFiles...)
			retryDerivedSave := cloneDerivedInvalidationPlan(result.DerivedInvalidation)
			if hadCarriedRetry {
				retryDerivedSave.Merge(retryDerivedCopy)
			}
			idx.recordPendingResolutionRetry(retrySaveFiles, !exact || len(retrySaveFiles) == 0 || namesWriteRefused, retryDerivedSave)
			if batch != nil && len(batch.resolution.dropped) == 0 {
				batch.resolution.retryScoped = true
			}
		}
		if (result == nil || result.resolutionErr == nil) && len(otherRetryFiles) > 0 {
			limit := len(otherRetryFiles)
			if limit > maxOpportunisticRetryFiles {
				limit = maxOpportunisticRetryFiles
			}
			selectedOther := otherRetryFiles[:limit]
			overflow := otherRetryFiles[limit:]
			otherRefused := false
			idx.observeIncrementalCatchup("resolve", selectedOther)
			if idx.incrementalResolveFilesHook != nil {
				if stats := idx.incrementalResolveFilesHook(selectedOther); stats != nil {
					batch.recordParentRebinds(stats)
					otherRefused = stats.WriteRefused || len(stats.DroppedFiles) > 0
				}
			} else if stats := idx.resolver.ResolveFilesAndIncomingObservedWithTimeout(selectedOther, nil, opportunisticRetryResolveTimeout); stats != nil {
				batch.recordParentRebinds(stats)
				otherRefused = stats.WriteRefused || len(stats.DroppedFiles) > 0
			}
			if otherRefused {
				pruned := pruneDerivedFiles(retryDerivedCopy, ownRetryFiles)
				idx.recordPendingResolutionRetry(otherRetryFiles, false, pruned)
			} else {
				idx.observeIncrementalCatchup("dataflow", selectedOther)
				idx.materializeDataflowParamsForFiles(selectedOther)
				idx.observeIncrementalCatchup("ref_facts", selectedOther)
				idx.persistRefFactsForFiles(selectedOther)
				repairedFiles = appendUniqueSorted(repairedFiles, selectedOther...)
				if result != nil {
					result.retriedResolution = true
					if len(overflow) == 0 {
						result.DerivedInvalidation.Merge(cloneDerivedInvalidationPlan(retryDerivedCopy))
					} else {
						result.DerivedInvalidation.Merge(pruneDerivedFiles(retryDerivedCopy, overflow))
					}
					result.joinRetryFiles(selectedOther)
				}
				if len(overflow) > 0 {
					pruned := pruneDerivedFiles(retryDerivedCopy, appendUniqueSorted(ownRetryFiles, selectedOther...))
					idx.recordPendingResolutionRetry(overflow, false, pruned)
				}
			}
		}
		if result == nil || result.resolutionErr == nil {
			idx.retireUnreferencedStdlibStubs()
		}
	})
	step(func() {
		if mode.forceExplicitFiles || !idx.deferGlobalPasses.Load() {
			if result == nil || result.resolutionErr == nil {
				var semanticTargets []string
				if result != nil {
					semanticTargets = result.DerivedInvalidation.Files
				}
				restoredGo := reboundGoFiles(caught.restored)
				useRefreshFiles := restoredGo
				if idx.semanticMgr != nil && idx.semanticMgr.EnrichesOnWatch() {
					useRefreshFiles = appendUniqueSorted(reboundGoFiles(caught.rebound), restoredGo...)
				}
				ordinaryTargets := excludeGraphPaths(semanticTargets, useRefreshFiles)
				if mode.exactPointSemantic {
					idx.runIncrementalPointSemantic(ordinaryTargets)
					if len(useRefreshFiles) > 0 {
						idx.refreshRestoredGoUses(useRefreshFiles)
					}
				} else {
					if repairedAll {
						if len(ordinaryTargets) > 0 {
							idx.markPendingEnrichFiles(ordinaryTargets)
						} else if len(useRefreshFiles) == 0 {
							idx.markPendingEnrichFull()
						}
					} else if len(repairedFiles) > 0 {
						idx.markPendingEnrichFiles(excludeGraphPaths(repairedFiles, useRefreshFiles))
					}
					if len(ordinaryTargets) > 0 || len(useRefreshFiles) == 0 {
						idx.runIncrementalWatcherSemantic(ordinaryTargets)
					}
					if len(useRefreshFiles) > 0 {
						idx.refreshRestoredGoUses(useRefreshFiles)
					}
				}
			}
			batch.includeParentRebinds(&result.DerivedInvalidation)
			work.publishRelations()
			idx.observeIncrementalCatchup("derived", result.DerivedInvalidation.Files)
			result.derivedWAL = mode.runDerivedPatchLap(idx.graph, func() {
				idx.runStandaloneIncrementalDerivedPassesWithPrior(result.DerivedInvalidation, result.capabilityPrior)
			})
			if mode.onRepairedFiles != nil && (result == nil || result.resolutionErr == nil) && (repairedAll || len(repairedFiles) > 0) {
				mode.onRepairedFiles(idx.absPathsForGraphPaths(repairedFiles), repairedAll)
			}
		}
	})
	run.finish = func() error {
		run.topologyChanged = incrementalTopologyChanged(result)
		return idx.finishCatchupResolution(work)
	}
	return run
}

// resolveReceiptNames rebinds pending references parked under the
// unresolved stubs of names an exact receipt recorded as evicted and
// vanishedReceiptNames found no longer declared: those references are
// reachable by name only, never by file frontier, so the file-scoped
// incoming pass cannot enumerate their stub.
func (idx *Indexer) resolveReceiptNames(names []string) *resolver.ResolveStats {
	if len(names) == 0 || idx.resolver == nil {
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

// mutationSetHasCurrentToolTicket reports whether an MCP edit ticket waits on
// any path of frontier whose generation is still current, at or below that
// generation (a superseded edit ticket is completed by the newer patch).
func (w *Watcher) mutationSetHasCurrentToolTicket(frontier map[string]uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for path, generation := range frontier {
		if generation != 0 && w.pendingGeneration[path] == generation && w.toolWaiterAtOrBelowLocked(path, generation) {
			return true
		}
	}
	return false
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
	if force && w.mutationSetHasCurrentToolTicket(frontier) {
		// An edit waits on this explicit set: it queues for the repository
		// lane ahead of background work.
		ctx = withInteractiveRepositoryLane(ctx)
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
		mode := incrementalPathMode{detectDeletions: true, forceExplicitFiles: force, returnResolutionRefusal: true, publication: stamps,
			onRelations: func(refused bool) {
				if !refused {
					w.markRelationsFrontier(frontier)
				}
			},
			onRepairedFiles: w.markRepairedFailedPaths,
		}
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
// It returns the files where passes may have rebound edges, or nil when they may
// have changed edges anywhere: a pass went over the whole graph, or could not
// name its files. Outside the save's own files and those that refer to them,
// these are the files of the references that waited for one of its names, and
// that the pass over its files or the one over vanished names bound.
func (mi *MultiIndexer) resolveIncrementalRepoMutation(
	repoPrefix string,
	result *IndexResult,
	receipt *graph.MutationReceipt,
	batch *reparsePendingEnrichmentBatch,
) []string {
	frontier, _, _ := mi.resolveIncrementalRepoMutationMode(repoPrefix, result, receipt, batch, false)
	return frontier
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
) (crossRepoFrontier []string, repairedFiles []string, repairedAll bool) {
	tail := mi.planIncrementalRepoResolution(repoPrefix, result, receipt, batch, exactPointSemantic, false)
	for _, step := range tail.steps {
		step()
	}
	return tail.crossRepoFrontier, tail.repairedFiles, tail.repairedAll
}

// repoResolutionTail is one mutation's resolver tail, planned and cut at its
// stage boundaries. The results are complete once every step has run.
type repoResolutionTail struct {
	steps             []func()
	crossRepoFrontier []string
	repairedFiles     []string
	repairedAll       bool
}

// planIncrementalRepoResolution consumes the mutation's receipt, evidence and
// any pending retry, and returns the resolver stages that remain. The steps
// must run in order, under the repository lane and its topology gate.
func (mi *MultiIndexer) planIncrementalRepoResolution(
	repoPrefix string,
	result *IndexResult,
	receipt *graph.MutationReceipt,
	batch *reparsePendingEnrichmentBatch,
	exactPointSemantic bool,
	splitAffected bool,
) *repoResolutionTail {
	tail := &repoResolutionTail{}
	step := func(fn func()) { tail.steps = append(tail.steps, fn) }
	files, needed, exact := incrementalResolutionFrontier(result, receipt)
	fallbackWholeRepo := needed && len(files) == 0 && !exact
	// wide reports that the pass reached beyond its file frontier (the return
	// value). retryWide is narrower: only a carried full retry escalates the
	// cross-repo pass to the whole graph. Vanished receipt names widen the
	// master resolve but keep the cross-repo pass scoped, as on main.
	wide, retryWide := false, false
	// boundFiles are the files of the waiting references that passes bound to
	// something outside the files they resolved. They join the return value.
	var boundFiles []string
	noteBound := func(stats *resolver.ResolveStats) {
		files, complete := stats.BoundFiles()
		boundFiles = appendUniqueSorted(boundFiles, files...)
		wide = wide || !complete
	}
	namesWriteRefused, wholeGraphRun := false, false
	ownCrossRepoFiles := appendUniqueSorted(nil, files...)
	var sameRepoRenamed, foreignRepoRenamed []string
	if batch != nil {
		if len(batch.npmConsumerFiles) > 0 {
			ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, batch.npmConsumerFiles...)
		}
		if len(batch.bindingCallers) > 0 {
			ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, batch.bindingCallers...)
		}
		if len(batch.renamedRequireCallers) > 0 {
			ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, batch.renamedRequireCallers...)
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
		ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, result.DerivedInvalidation.Files...)
	}
	var foreignAffected []string
	if batch != nil && repoPrefix != "" {
		if len(files) > 0 {
			files = excludeForeignPaths(repoPrefix, files, batch.npmConsumerFiles, batch.renamedRequireCallers)
		}
		foreignAffected = batch.takeForeignDeferredAffected(repoPrefix, batch.npmConsumerFiles, batch.renamedRequireCallers)
	}
	var carriedRetryFiles []string
	var ownRetryFiles []string
	var otherRetryFiles []string
	var retryDerivedCopy DerivedInvalidationPlan
	hadCarriedRetry := false
	carriedRetryFull := false
	idx := mi.GetIndexer(repoPrefix)
	if idx != nil {
		if retryFiles, retryFull, retryDerived := idx.takePendingResolutionRetry(); retryFull || len(retryFiles) > 0 {
			hadCarriedRetry = true
			carriedRetryFull = retryFull
			carriedRetryFiles = retryFiles
			retryDerivedCopy = cloneDerivedInvalidationPlan(retryDerived)
			if retryFull || fallbackWholeRepo {
				if result != nil {
					result.retriedResolution = true
					result.DerivedInvalidation.Merge(retryDerivedCopy)
					result.joinRetryFiles(retryFiles)
				}
				needed = true
				exact = false
				files = nil
				if retryFull {
					wide, retryWide = true, true
				}
			} else if idx.hasUncertifiedInputChange() {
				ownRetryFiles = append([]string(nil), retryFiles...)
				if result != nil {
					result.retriedResolution = true
					result.DerivedInvalidation.Merge(retryDerivedCopy)
					result.joinRetryFiles(retryFiles)
				}
				files = appendUniqueSorted(files, retryFiles...)
				ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, retryFiles...)
				if result != nil {
					ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, result.DerivedInvalidation.Files...)
				}
				needed = true
			} else {
				ownRetryFiles, otherRetryFiles = idx.partitionCarriedRetryFiles(retryFiles, files, batch)
				if len(ownRetryFiles) > 0 {
					if result != nil {
						result.retriedResolution = true
						if len(otherRetryFiles) == 0 {
							result.DerivedInvalidation.Merge(retryDerivedCopy)
						} else {
							mergeDerivedNonFiles(&result.DerivedInvalidation, retryDerivedCopy)
						}
						result.joinRetryFiles(ownRetryFiles)
					}
					files = appendUniqueSorted(files, ownRetryFiles...)
					ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, ownRetryFiles...)
					if len(otherRetryFiles) == 0 && result != nil {
						ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, result.DerivedInvalidation.Files...)
					}
					needed = true
				}
			}
		}
	}
	fallbackWholeRepo = fallbackWholeRepo || carriedRetryFull
	if fallbackWholeRepo {
		// The full resolver bypasses the scoped old-target comparison. Keep
		// only this batch's recorded parent surfaces, including if the fence
		// fails and the widened resolution has to be retried later.
		batch.retainParentBindingsForInference(nil, true)
		if result != nil {
			batch.includeParentRebinds(&result.DerivedInvalidation)
		}
	}
	if !fallbackWholeRepo {
		if batch != nil && len(batch.bindingCallers) > 0 {
			files = appendUniqueSorted(files, batch.bindingCallers...)
			needed = true
		}
		if len(sameRepoRenamed) > 0 {
			files = appendUniqueSorted(files, sameRepoRenamed...)
			needed = true
		}
	}
	// Every reparse of this mutation has run; the catch-up re-binds the
	// forwarding edges these stood in for.
	batch.dropPriorJSForwarders()
	if result == nil || result.DeletedFileCount > 0 {
		batch.dropDeferredPriorBindings()
	}
	if !needed || len(files) == 0 || idx == nil {
		batch.publicationStamps().markSharedOptionalDisposition("patch_analysis", "resolution_catchup_not_entered")
	}
	syncBatchErr := func() {
		if result == nil || result.resolutionErr != nil || batch == nil {
			return
		}
		if batch.resolutionWriteRefused() {
			if batch.resolution.catchupErr != nil {
				result.resolutionErr = batch.resolution.catchupErr
			} else {
				result.resolutionErr = resolver.ErrReindexWriteRefused
			}
		} else if batch.resolution.catchupErr != nil {
			result.resolutionErr = batch.resolution.catchupErr
		}
	}
	var reboundSemanticFiles []string
	var restoredSemanticFiles []string
	recordStats := func(stats *resolver.ResolveStats) {
		if stats == nil {
			return
		}
		batch.recordResolveStats(stats)
		if idx != nil {
			reboundSemanticFiles = appendUniqueSorted(reboundSemanticFiles, reboundGoFiles(idx.reboundFactFiles(stats))...)
			restoredSemanticFiles = appendUniqueSorted(restoredSemanticFiles, reboundGoFiles(idx.restoredFactFiles(stats))...)
		}
		if (stats.WriteRefused || len(stats.DroppedFiles) > 0) && result != nil && result.resolutionErr == nil {
			result.resolutionErr = resolver.ErrReindexWriteRefused
		}
	}
	recordErr := func(err error) {
		if err == nil {
			return
		}
		batch.recordCatchupErr(err)
		if result != nil && result.resolutionErr == nil {
			result.resolutionErr = err
		}
	}
	syncBatchErr()
	// Read once: the master resolve below adds and removes no declarations.
	var vanished []string
	if needed && !fallbackWholeRepo && receipt != nil && receipt.Complete && len(receipt.EvictedNames) > 0 {
		vanished = vanishedReceiptNames(mi.graph, receipt)
	}
	// Evicting an existing file can already require resolution. Restoring
	// go.mod can add just a file node with no master work, yet rebind
	// unchanged callers. Module paths and replacements advance the snapshot
	// generation, but comments and require versions do not.
	crossRuns := needed || (batch != nil && (len(batch.npmConsumerFiles) > 0 || len(batch.renamedRequireCallers) > 0)) ||
		(touchesGoModule(ownCrossRepoFiles) && mi.goModuleRetry.NeedsPass(mi.goModuleSnapshotView().generation))
	fenceFailed := false
	if idx != nil {
		frontier := files
		if crossRuns {
			frontier = appendUniqueSorted(appendUniqueSorted(nil, files...), ownCrossRepoFiles...)
		}
		catchupRuns := crossRuns || len(otherRetryFiles) > 0
		if catchupRuns && catchupNeedsFence(batch, hadCarriedRetry, fallbackWholeRepo, frontier, len(vanished)) {
			if err := idx.ensureResolutionFenced(batch); err != nil {
				// No resolver write runs unfenced; the master, names,
				// semantic and cross-repo passes below all skip.
				fenceFailed = true
				recordErr(err)
				retryDerived := retryDerivedCopy
				if result != nil {
					retryDerived = cloneDerivedInvalidationPlan(result.DerivedInvalidation)
					retryDerived.Merge(retryDerivedCopy)
				}
				idx.recordPendingResolutionRetry(appendUniqueSorted(appendUniqueSorted(nil, files...), carriedRetryFiles...),
					!exact || fallbackWholeRepo || carriedRetryFull || len(vanished) > 0, retryDerived)
				needed, fallbackWholeRepo = false, false
				ownRetryFiles, otherRetryFiles, vanished = nil, nil, nil
			}
		}
	}
	afterCatchup := func() {}
	// incomingEvidence spares the cross-repo pass the references that wait on
	// names whose declarations did not change. It holds only if the pass over the
	// mutated files was the first to attempt what this mutation unlinked.
	var incomingEvidence *resolver.IncomingEvidence
	if needed && !fallbackWholeRepo && len(files) > 0 && idx != nil {
		// A single-repo workspace has no sibling for cross_repo to bind, so
		// its ref facts are the last binding write and may certify.
		canCertify := mi.canCertifySingleRepoAtRefFacts() && len(vanished) == 0 && len(otherRetryFiles) == 0 && !hadCarriedRetry &&
			(batch == nil || (len(batch.npmConsumerFiles) == 0 && len(batch.renamedRequireCallers) == 0)) &&
			(result == nil || (result.resolutionErr == nil && len(result.FailedFiles) == 0)) && !idx.semanticRunsOnWatch()
		steps, caught := idx.incrementalResolutionCatchupSteps(files, batch, canCertify, splitAffected, func(frontier []string) *resolver.ResolveStats {
			if idx.incrementalResolveFilesHook != nil {
				return idx.incrementalResolveFilesHook(frontier)
			}
			stats := mi.runMasterResolveFilesForRepoObserved(repoPrefix, frontier, false, idx.resolver, batch.publicationStamps().mutationResolveMutexObserver())
			if exact && !hadCarriedRetry && len(vanished) == 0 && batch != nil && !batch.csharpDependentsResolved {
				incomingEvidence = stats.IncomingEvidence()
			}
			noteBound(stats)
			idx.observePointRebind(batch, stats)
			if stats != nil && (stats.WriteRefused || len(stats.DroppedFiles) > 0) && result != nil && result.resolutionErr == nil {
				result.resolutionErr = resolver.ErrReindexWriteRefused
			}
			return stats
		})
		tail.steps = append(tail.steps, steps...)
		afterCatchup = func() {
			if caught.refused && result != nil && result.resolutionErr == nil {
				result.resolutionErr = resolver.ErrReindexWriteRefused
			}
			syncBatchErr()
			if len(caught.factFiles) > 0 {
				ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, caught.factFiles...)
			}
			if extra := reboundGoFiles(caught.rebound); len(extra) > 0 {
				reboundSemanticFiles = appendUniqueSorted(reboundSemanticFiles, extra...)
			}
			if extra := reboundGoFiles(caught.restored); len(extra) > 0 {
				restoredSemanticFiles = appendUniqueSorted(restoredSemanticFiles, extra...)
			}
		}
	} else if needed && !fallbackWholeRepo && len(files) > 0 {
		resolve := batch.publicationStamps().beginPatchLap(patchResolve)
		stats := mi.runMasterResolveFilesForRepoObserved(repoPrefix, files, false, nil, batch.publicationStamps().mutationResolveMutexObserver())
		noteBound(stats)
		recordStats(stats)
		resolve.end()
		syncBatchErr()
	} else if fallbackWholeRepo {
		wide = true
		wholeGraphRun = true
		scope := map[string]struct{}{repoPrefix: {}}
		if repoPrefix == "" {
			scope = nil
		}
		resolve := batch.publicationStamps().beginPatchLap(patchResolve)
		if err := mi.runMasterResolveHookedContext(context.Background(), scope, false, nil); err != nil {
			mi.logger.Error("indexer: full resolution failed", zap.Error(err))
			recordErr(err)
		}
		resolve.end()
		syncBatchErr()
		// No scoped frontier survived. Refresh any known files without adding a
		// second graph-wide dataflow or durable-fact scan.
		if idx != nil && (result == nil || result.resolutionErr == nil) && (result != nil || len(sameRepoRenamed) > 0 || (batch != nil && len(batch.bindingCallers) > 0) || len(carriedRetryFiles) > 0) {
			var known []string
			if result != nil && len(result.DerivedInvalidation.Files) > 0 {
				known = appendUniqueSorted(known, result.DerivedInvalidation.Files...)
			}
			if len(carriedRetryFiles) > 0 {
				known = appendUniqueSorted(known, carriedRetryFiles...)
			}
			if batch != nil && len(batch.bindingCallers) > 0 {
				known = appendUniqueSorted(known, batch.bindingCallers...)
			}
			if len(sameRepoRenamed) > 0 {
				known = appendUniqueSorted(known, sameRepoRenamed...)
			}
			if len(known) > 0 {
				ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, known...)
				idx.observeIncrementalCatchup("dataflow", known)
				idx.materializeDataflowParamsForFiles(known)
				idx.observeIncrementalCatchup("ref_facts", known)
				idx.persistRefFactsForFiles(known)
			}
		}
	}
	step(func() {
		afterCatchup()
		if len(vanished) > 0 {
			if result != nil && result.resolutionErr != nil {
				wide, namesWriteRefused = true, true
			} else {
				names := batch.publicationStamps().beginPatchLap(patchResolve)
				nameStats := mi.runMasterResolveNamesForRepo(repoPrefix, vanished)
				noteBound(nameStats)
				recordStats(nameStats)
				if idx != nil {
					idx.catchUpReboundFiles(nameStats)
				}
				if nameStats != nil && (nameStats.WriteRefused || len(nameStats.DroppedFiles) > 0) {
					namesWriteRefused = true
				}
				names.end()
				syncBatchErr()
			}
		}

		masterFailed := fenceFailed || (result != nil && result.resolutionErr != nil)
		var semanticFiles []string
		if !masterFailed && idx != nil && result != nil {
			useRefreshFiles := restoredSemanticFiles
			if idx.semanticMgr != nil && idx.semanticMgr.EnrichesOnWatch() {
				useRefreshFiles = appendUniqueSorted(appendUniqueSorted(nil, reboundSemanticFiles...), restoredSemanticFiles...)
			}
			ordinaryTargets := excludeGraphPaths(result.DerivedInvalidation.Files, useRefreshFiles)
			if exactPointSemantic {
				semanticFiles = idx.runIncrementalPointSemantic(ordinaryTargets)
				if len(useRefreshFiles) > 0 {
					semanticFiles = appendUniqueSorted(semanticFiles, idx.refreshRestoredGoUses(useRefreshFiles)...)
				}
			} else {
				if carriedRetryFull || (hadCarriedRetry && fallbackWholeRepo) {
					if len(ordinaryTargets) > 0 {
						idx.markPendingEnrichFiles(ordinaryTargets)
					} else if len(useRefreshFiles) == 0 {
						idx.markPendingEnrichFull()
					}
				} else if len(ownRetryFiles) > 0 {
					idx.markPendingEnrichFiles(ordinaryTargets)
				}
				if len(ordinaryTargets) > 0 || len(useRefreshFiles) == 0 {
					semanticFiles = idx.runIncrementalWatcherSemantic(ordinaryTargets)
				}
				if len(useRefreshFiles) > 0 {
					semanticFiles = appendUniqueSorted(semanticFiles, idx.refreshRestoredGoUses(useRefreshFiles)...)
				}
			}
			if len(semanticFiles) > 0 {
				ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, semanticFiles...)
			}
		}
		if !masterFailed && (crossRuns || len(semanticFiles) > 0) {
			if idx != nil {
				idx.observeIncrementalCatchup("cross_repo", ownCrossRepoFiles)
			}
			cross := batch.publicationStamps().beginPatchLap(patchResolve)
			if !retryWide && len(ownCrossRepoFiles) > 0 {
				if stats := mi.runCrossRepoResolveForRepo(repoPrefix, incomingEvidence, ownCrossRepoFiles, batch.publicationStamps().mutationResolveMutexObserver(), 0); stats != nil && stats.WriteRefused {
					recordErr(resolver.ErrReindexWriteRefused)
				}
			} else {
				wide = true
				wholeGraphRun = true
				if idx != nil {
					idx.observeIncrementalCatchup("cross_repo_graph", nil)
				}
				if err := mi.runCrossRepoResolveContext(context.Background(), false); err != nil {
					mi.logger.Error("cross-repo resolve", zap.Error(err))
					recordErr(err)
				}
			}
			cross.end()
			syncBatchErr()
			if result == nil || result.resolutionErr == nil {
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
					_ = materializeDataflowParamsForFilesInGraph(context.Background(), mi.graph, foreignPostCrossRepo)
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
		}
	})
	step(func() {
		if result == nil || result.resolutionErr == nil {
			if carriedRetryFull || (hadCarriedRetry && fallbackWholeRepo) {
				tail.repairedAll = true
			} else if len(ownRetryFiles) > 0 && idx != nil {
				var failedAbs []string
				if result != nil {
					failedAbs = result.FailedFiles
				}
				tail.repairedFiles = appendUniqueSorted(tail.repairedFiles, idx.excludeFailedGraphPaths(ownRetryFiles, failedAbs)...)
			}
		}
		if result != nil {
			batch.includeParentRebinds(&result.DerivedInvalidation)
		}
		if result != nil && errors.Is(result.resolutionErr, resolver.ErrReindexWriteRefused) {
			result.ResolutionWriteRefused = true
			if idx != nil {
				retrySaveFiles := appendUniqueSorted(appendUniqueSorted(files, ownCrossRepoFiles...), carriedRetryFiles...)
				retryDerivedSave := cloneDerivedInvalidationPlan(result.DerivedInvalidation)
				if hadCarriedRetry {
					retryDerivedSave.Merge(retryDerivedCopy)
				}
				retryFullFlag := !exact || retryWide || namesWriteRefused || wholeGraphRun || len(retrySaveFiles) == 0
				idx.recordPendingResolutionRetry(retrySaveFiles, retryFullFlag, retryDerivedSave)
				if batch != nil && len(batch.resolution.dropped) == 0 {
					batch.resolution.retryScoped = true
				}
			}
		}
		if idx != nil && (result == nil || result.resolutionErr == nil) && len(otherRetryFiles) > 0 {
			limit := len(otherRetryFiles)
			if limit > maxOpportunisticRetryFiles {
				limit = maxOpportunisticRetryFiles
			}
			selectedOther := otherRetryFiles[:limit]
			overflow := otherRetryFiles[limit:]
			otherRefused := false
			idx.observeIncrementalCatchup("resolve", selectedOther)
			if idx.incrementalResolveFilesHook != nil {
				if stats := idx.incrementalResolveFilesHook(selectedOther); stats != nil {
					batch.recordParentRebinds(stats)
					otherRefused = stats.WriteRefused || len(stats.DroppedFiles) > 0
				}
			} else {
				stats := mi.runMasterResolveFilesForRepoObservedWithTimeout(repoPrefix, selectedOther, false, nil, nil, opportunisticRetryResolveTimeout)
				noteBound(stats)
				batch.recordParentRebinds(stats)
				otherRefused = stats != nil && (stats.WriteRefused || len(stats.DroppedFiles) > 0)
			}
			var otherSemanticFiles []string
			if !otherRefused {
				idx.observeIncrementalCatchup("dataflow", selectedOther)
				idx.materializeDataflowParamsForFiles(selectedOther)
				idx.observeIncrementalCatchup("ref_facts", selectedOther)
				idx.persistRefFactsForFiles(selectedOther)
				idx.markPendingEnrichFiles(selectedOther)
				otherSemanticFiles = idx.runIncrementalWatcherSemantic(selectedOther)
				otherCrossFiles := appendUniqueSorted(selectedOther, otherSemanticFiles...)
				idx.observeIncrementalCatchup("cross_repo", otherCrossFiles)
				if stats := mi.runCrossRepoResolveForRepo(repoPrefix, nil, otherCrossFiles, nil, opportunisticRetryResolveTimeout); stats != nil && stats.WriteRefused {
					otherRefused = true
				}
			}
			// Also after a refusal: the pass over these files may have written before it.
			ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, selectedOther...)
			ownCrossRepoFiles = appendUniqueSorted(ownCrossRepoFiles, otherSemanticFiles...)
			if otherRefused {
				pruned := pruneDerivedFiles(retryDerivedCopy, ownRetryFiles)
				idx.recordPendingResolutionRetry(otherRetryFiles, false, pruned)
			} else {
				tail.repairedFiles = appendUniqueSorted(tail.repairedFiles, selectedOther...)
				if result != nil {
					result.retriedResolution = true
					if len(overflow) == 0 {
						result.DerivedInvalidation.Merge(cloneDerivedInvalidationPlan(retryDerivedCopy))
					} else {
						result.DerivedInvalidation.Merge(pruneDerivedFiles(retryDerivedCopy, overflow))
					}
					result.joinRetryFiles(selectedOther)
				}
				if len(overflow) > 0 {
					pruned := pruneDerivedFiles(retryDerivedCopy, appendUniqueSorted(ownRetryFiles, selectedOther...))
					idx.recordPendingResolutionRetry(overflow, false, pruned)
				}
			}
		}
		if idx != nil && (result == nil || result.resolutionErr == nil) {
			// After the same-repo and cross-repo passes have bound the edit's
			// references.
			idx.retireUnreferencedStdlibStubs()
		}
		if !wide {
			tail.crossRepoFrontier = appendUniqueSorted(ownCrossRepoFiles, boundFiles...)
		}
	})
	return tail
}
