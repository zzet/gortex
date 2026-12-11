package indexer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// Durable work-outstanding records (graph.RepoWorkStore) are what lets a
// restart tell a repository whose replacement or deferred passes were cut
// short from one that is current. The indexer writes them at three points:
//
//   - beginRepoReplacement, before the first destructive write of a
//     whole-repository replacement of generation zero;
//   - the publish at the end of that replacement (index_state.go), which ends
//     the re-track record and records the passes a batch index deferred, in
//     the freshness row's transaction;
//   - clearDeferredPass, as each deferred pass completes.
//
// ReconcileRepoCtx reads them at boot and picks the recovery route
// (markerRouteAtBoot).
//
// What the publish does not cover, and why that is safe. Several steps run
// after it: the direct path's symbol FTS populate and the final mtime
// replace, the failure ledger, the contract-journal acceptance, and the alias
// digest stamped by indexCtxRaw's outermost defer. A kill there leaves no
// record and a current freshness row. Symbol FTS keeps its own durable
// pending sentinel, which the warm reconcile repairs, and a missing alias
// digest routes the restart through the full-root incremental pass, so
// neither needs a record.

// afterRepoWorkBegun is a test observation point: it runs after the re-track
// record is durable, before the first destructive write. Production leaves it
// nil.
var afterRepoWorkBegun func(prefix, phase string)

// publishRetryBackoff is the wait before each retry of a refused publish.
// Tests shorten it.
var publishRetryBackoff = []time.Duration{50 * time.Millisecond, 200 * time.Millisecond, 500 * time.Millisecond}

// repoWorkStoreFor returns the work-outstanding capability of target when the
// records apply: a durable store, pinned to generation zero, written for a
// prefixed repository. Derived generations are rebuilt from their catalog,
// never resumed, and the empty prefix keys the workspace record.
func (idx *Indexer) repoWorkStoreFor(target graph.Store) graph.RepoWorkStore {
	if idx == nil || target == nil || idx.repoPrefix == "" {
		return nil
	}
	if derivedGenerationTarget(target) {
		return nil
	}
	ws, _ := target.(graph.RepoWorkStore)
	return ws
}

type replacementIndexKey struct{}

// withReplacementIndex marks ctx as driving a replacement of a repository the
// store already holds, so the re-track record is written with the replace
// phase even when no freshness row is left to prove it.
func withReplacementIndex(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, replacementIndexKey{}, true)
}

func isReplacementIndex(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(replacementIndexKey{}).(bool)
	return marked
}

// replacementPhase decides how a restart must recover this replacement. A
// repository the store has published before is being replaced and may be
// left partly evicted, so it re-tracks; one it never published is a first
// index, which a restart resumes from the mtimes it recorded.
func (idx *Indexer) replacementPhase(ctx context.Context, ws graph.RepoWorkStore, target graph.Store) string {
	if isReplacementIndex(ctx) {
		return graph.RetrackPhaseReplace
	}
	if row, ok := graph.FindRepoWork(ws.RepoWork(idx.repoPrefix), graph.RepoWorkRetrack); ok &&
		row.Phase == graph.RetrackPhaseReplace {
		return graph.RetrackPhaseReplace
	}
	if reader, ok := target.(graph.RepoIndexStateReader); ok {
		if _, found, err := reader.GetRepoIndexState(idx.repoPrefix); err == nil && found {
			return graph.RetrackPhaseReplace
		}
	}
	return graph.RetrackPhaseFirstIndex
}

// beginRepoReplacement writes the re-track record before the first
// destructive write of a whole-repository replacement of generation zero. Both
// replacement entries call it: indexRepoRaw before it evicts, and indexCtxRaw
// before its branches split (shadow, direct, streaming), which may be before
// the admission wait. A second call for the same replacement keeps the first
// call's start time, recovery count and replace phase.
//
// A store that cannot record the start fails the index here, before anything
// was replaced: going on would leave a kill in the window undetectable.
func (idx *Indexer) beginRepoReplacement(ctx context.Context, target graph.Store) error {
	ws := idx.repoWorkStoreFor(target)
	if ws == nil {
		return nil
	}
	phase := idx.replacementPhase(ctx, ws, target)
	if err := ws.BeginRepoWork(graph.RepoWork{
		RepoPrefix: idx.repoPrefix,
		Kind:       graph.RepoWorkRetrack,
		Phase:      phase,
	}); err != nil {
		return fmt.Errorf("indexer: record re-track start for %s: %w", idx.repoPrefix, err)
	}
	if hook := afterRepoWorkBegun; hook != nil {
		hook(idx.repoPrefix, phase)
	}
	return nil
}

// semanticEnrichmentConfigured reports whether a deferred enrichment pass
// would do anything for this repository. An enrich bit for a repository
// without providers would never be cleared.
func (idx *Indexer) semanticEnrichmentConfigured() bool {
	return idx.semanticMgr != nil && idx.semanticMgr.Enabled() && idx.semanticMgr.HasProviders()
}

// deferredPassesForPublish names the passes a batch (warmup) full index
// leaves for later: the resolve the multi-repository driver runs once for all
// repositories, the contract pass of the registry held in memory, and the
// semantic enrichment armed for the repository. A non-batch index runs its
// passes inline and owes none.
func (idx *Indexer) deferredPassesForPublish(filesIndexed bool) []string {
	if !idx.deferResolve.Load() {
		return nil
	}
	passes := []string{graph.DeferredPassResolve}
	if idx.pendingContractReg != nil {
		passes = append(passes, graph.DeferredPassContracts)
	}
	if filesIndexed && idx.semanticEnrichmentConfigured() {
		passes = append(passes, graph.DeferredPassEnrich)
	}
	return passes
}

// repoIndexPublisher is the publish half of graph.RepoWorkStore.
type repoIndexPublisher interface {
	PublishRepoIndexState(state graph.RepoIndexState, deferredPasses []string) error
}

// publishRepoIndexStateRetrying publishes, retrying a refused write a few
// times with a short wait. A publish that never lands is returned rather than
// logged: without it the re-track record stays, and the next start would pay
// a full re-track for a repository that indexed fine. A cancelled context
// stops the retries.
func publishRepoIndexStateRetrying(ctx context.Context, p repoIndexPublisher, st graph.RepoIndexState, deferred []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	err := p.PublishRepoIndexState(st, deferred)
	for _, wait := range publishRetryBackoff {
		if err == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(err, ctxErr)
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return errors.Join(err, ctx.Err())
			case <-timer.C:
			}
		}
		err = p.PublishRepoIndexState(st, deferred)
	}
	return err
}

// clearDeferredPass removes pass from this repository's deferred-passes
// record once the pass completed. It reads the mirror first, so a repository
// that owes nothing pays no write.
func (idx *Indexer) clearDeferredPass(pass string) {
	ws := idx.repoWorkStoreFor(idx.graph)
	if ws == nil {
		return
	}
	row, ok := graph.FindRepoWork(ws.RepoWork(idx.repoPrefix), graph.RepoWorkDeferredPasses)
	if !ok || !row.HasPass(pass) {
		return
	}
	if err := ws.ClearRepoWorkPasses(idx.repoPrefix, graph.RepoWorkDeferredPasses, pass); err != nil {
		// The bit stays, so the next start re-runs the pass: the safe side.
		idx.logger.Warn("indexer: clear deferred pass record failed",
			zap.String("repo", idx.repoPrefix), zap.String("pass", pass), zap.Error(err))
	}
}

// clearDeferredPassFor clears pass for every repository in scope, or for
// every repository owing it when scope is empty (a whole-graph pass).
func (mi *MultiIndexer) clearDeferredPassFor(scope map[string]struct{}, pass string) {
	if mi == nil || mi.graph == nil || derivedGenerationTarget(mi.graph) {
		return
	}
	ws, ok := mi.graph.(graph.RepoWorkStore)
	if !ok {
		return
	}
	for _, row := range ws.AllRepoWork() {
		if row.Kind != graph.RepoWorkDeferredPasses || !row.HasPass(pass) {
			continue
		}
		if len(scope) > 0 {
			if _, in := scope[row.RepoPrefix]; !in {
				continue
			}
		}
		if err := ws.ClearRepoWorkPasses(row.RepoPrefix, graph.RepoWorkDeferredPasses, pass); err != nil {
			mi.logger.Warn("indexer: clear deferred pass record failed",
				zap.String("repo", row.RepoPrefix), zap.String("pass", pass), zap.Error(err))
		}
	}
}

// outstandingDeferredPasses returns this repository's deferred-passes record
// when automatic recovery from it has not stopped.
func (idx *Indexer) outstandingDeferredPasses() (graph.RepoWork, bool) {
	ws := idx.repoWorkStoreFor(idx.graph)
	if ws == nil {
		return graph.RepoWork{}, false
	}
	row, ok := graph.FindRepoWork(ws.RepoWork(idx.repoPrefix), graph.RepoWorkDeferredPasses)
	if !ok || row.RecoveryExhausted() {
		return graph.RepoWork{}, false
	}
	return row, true
}
