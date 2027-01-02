package indexer

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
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
// unset. Atomic, so a stray indexing goroutine from another test never races
// the test that sets it.
var afterRepoWorkBegun atomic.Pointer[func(prefix, phase string)]

// defaultPublishRetryBackoff is the wait before each retry of a refused
// publish; publishRetryBackoff holds a test override.
var defaultPublishRetryBackoff = []time.Duration{50 * time.Millisecond, 200 * time.Millisecond, 500 * time.Millisecond}

var publishRetryBackoff atomic.Pointer[[]time.Duration]

func publishRetryWaits() []time.Duration {
	if waits := publishRetryBackoff.Load(); waits != nil {
		return *waits
	}
	return defaultPublishRetryBackoff
}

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
	if hook := afterRepoWorkBegun.Load(); hook != nil {
		(*hook)(idx.repoPrefix, phase)
	}
	return nil
}

// retrackRecordHeld reports whether this repository already has a re-track
// record in target.
func (idx *Indexer) retrackRecordHeld(target graph.Store) bool {
	ws := idx.repoWorkStoreFor(target)
	if ws == nil {
		return false
	}
	_, ok := graph.FindRepoWork(ws.RepoWork(idx.repoPrefix), graph.RepoWorkRetrack)
	return ok
}

// abandonRepoReplacement withdraws the re-track record a replacement wrote
// when it stopped before its first destructive write. A failure to withdraw
// leaves the record, so the next start re-tracks: the safe side.
func (idx *Indexer) abandonRepoReplacement(target graph.Store) {
	ws := idx.repoWorkStoreFor(target)
	if ws == nil {
		return
	}
	if err := ws.EndRepoWork(idx.repoPrefix, graph.RepoWorkRetrack); err != nil {
		idx.logger.Warn("indexer: withdraw re-track record failed",
			zap.String("repo", idx.repoPrefix), zap.Error(err))
	}
}

// resetRecoveryAttempts starts the automatic-recovery bound over for this
// repository. Called when an explicit request (index_repository, or a track
// the daemon did not start on its own) begins a full index.
func (idx *Indexer) resetRecoveryAttempts(target graph.Store) {
	ws := idx.repoWorkStoreFor(target)
	if ws == nil {
		return
	}
	if err := ws.ResetRepoWorkAttempts(idx.repoPrefix); err != nil {
		idx.logger.Warn("indexer: reset recovery attempts failed",
			zap.String("repo", idx.repoPrefix), zap.Error(err))
	}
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
	if filesIndexed && idx.semanticProvidersPresent() {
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
	for _, wait := range publishRetryWaits() {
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

// oweFullEnrich records that this repository owes the whole-repository
// semantic pass, beside whatever the record already names, and reports whether
// it added that. The pass clears the record when it completes, so a start that
// is stopped before then leaves it for the next one.
func (idx *Indexer) oweFullEnrich() (added bool, err error) {
	ws := idx.repoWorkStoreFor(idx.graph)
	if ws == nil {
		return false, nil
	}
	idx.catchup.recordMu.Lock()
	defer idx.catchup.recordMu.Unlock()
	row, _ := graph.FindRepoWork(ws.RepoWork(idx.repoPrefix), graph.RepoWorkDeferredPasses)
	if row.HasPass(graph.DeferredPassEnrich) {
		return false, nil
	}
	if err := ws.BeginRepoWork(graph.RepoWork{
		RepoPrefix: idx.repoPrefix,
		Kind:       graph.RepoWorkDeferredPasses,
		Passes:     append(append([]string(nil), row.Passes...), graph.DeferredPassEnrich),
	}); err != nil {
		return false, fmt.Errorf("indexer: record owed enrichment for %s: %w", idx.repoPrefix, err)
	}
	return true, nil
}

type startupPassesKey struct{}

// WithStartupPasses marks ctx for the reconciles of a startup, which leave the
// resolve of the files they replace to passes that run once every repository is
// loaded. owe records durably that the repository needs those passes. A
// reconcile calls it before it replaces or deletes its first file, and changes
// nothing when it fails: stopped in between, the next start would find the
// files current and their references unresolved.
func WithStartupPasses(ctx context.Context, owe func(repoPrefix string) error) context.Context {
	return context.WithValue(ctx, startupPassesKey{}, owe)
}

// startupPassesOf is what WithStartupPasses put into ctx, nil without it.
func startupPassesOf(ctx context.Context) func(repoPrefix string) error {
	owe, _ := ctx.Value(startupPassesKey{}).(func(repoPrefix string) error)
	return owe
}

// owesFullEnrich reports whether this repository's durable record owes the
// whole-repository semantic pass.
func (idx *Indexer) owesFullEnrich() bool {
	row, ok := idx.outstandingDeferredPasses()
	return ok && row.HasPass(graph.DeferredPassEnrich)
}

// deferredPassOwners lists the repositories in scope (every repository when
// scope is empty, a whole-graph pass) whose deferred-passes record owes pass.
// A pass snapshots it before it starts, so a record published while it runs
// keeps its bit.
func (mi *MultiIndexer) deferredPassOwners(scope map[string]struct{}, pass string) []string {
	if mi == nil || mi.graph == nil || derivedGenerationTarget(mi.graph) {
		return nil
	}
	ws, ok := mi.graph.(graph.RepoWorkStore)
	if !ok {
		return nil
	}
	var owners []string
	for _, row := range ws.AllRepoWork() {
		if row.Kind != graph.RepoWorkDeferredPasses || !row.HasPass(pass) {
			continue
		}
		if len(scope) > 0 {
			if _, in := scope[row.RepoPrefix]; !in {
				continue
			}
		}
		owners = append(owners, row.RepoPrefix)
	}
	return owners
}

// clearDeferredPassFor clears pass for the repositories deferredPassOwners
// listed before the pass ran.
func (mi *MultiIndexer) clearDeferredPassFor(owners []string, pass string) {
	if len(owners) == 0 {
		return
	}
	ws, ok := mi.graph.(graph.RepoWorkStore)
	if !ok {
		return
	}
	for _, prefix := range owners {
		clear := func() {
			if err := ws.ClearRepoWorkPasses(prefix, graph.RepoWorkDeferredPasses, pass); err != nil {
				mi.logger.Warn("indexer: clear deferred pass record failed",
					zap.String("repo", prefix), zap.String("pass", pass), zap.Error(err))
			}
		}
		if idx := mi.GetIndexer(prefix); idx != nil && pass == graph.DeferredPassResolve {
			idx.keepCatchupRecord(clear)
			continue
		}
		clear()
	}
}

// SettleContractBitsOnGracefulStop runs when a startup stops gracefully
// before its deferred passes finished. It drops the contracts bit of every
// tracked repository whose contract attachment the asynchronous contract core
// builds, and returns how many it dropped.
//
// The core resumes attachment from its journal, but only Go manifests have
// read receipts that force a refresh. Keep the module census pending without
// forcing a re-parse. Legacy repositories still need the contracts bit because
// their registry lived only in memory.
func (mi *MultiIndexer) SettleContractBitsOnGracefulStop() int {
	if mi == nil || mi.graph == nil || derivedGenerationTarget(mi.graph) || mi.contractCoreRuntime.Load() == nil {
		return 0
	}
	ws, ok := mi.graph.(graph.RepoWorkStore)
	if !ok {
		return 0
	}
	mi.mu.RLock()
	tracked := make(map[string]struct{}, len(mi.indexers))
	for prefix := range mi.indexers {
		tracked[prefix] = struct{}{}
	}
	mi.mu.RUnlock()
	settled := 0
	for _, row := range ws.AllRepoWork() {
		if row.Kind != graph.RepoWorkDeferredPasses || !row.HasPass(graph.DeferredPassContracts) {
			continue
		}
		if _, in := tracked[row.RepoPrefix]; !in {
			continue
		}
		row.Passes = append(withoutPass(row.Passes, graph.DeferredPassContracts), graph.DeferredPassModules)
		if err := ws.BeginRepoWork(row); err != nil {
			mi.logger.Warn("indexer: settle contract pass on graceful stop failed",
				zap.String("repo", row.RepoPrefix), zap.Error(err))
			continue
		}
		settled++
	}
	return settled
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

// beginMarkerRecovery counts one automatic recovery started from row and
// returns the function that settles it. Only a kill or a failure leaves the
// count raised: an attempt that stopped because its context was cancelled (a
// graceful shutdown) is put back, so ordinary restarts during a long
// recovery do not use up the bound. So is one refused by a transient write
// refusal (recoveryErrRetryable): the warmup retries those in the same start,
// and that retry is the attempt that counts. A recovery's publish carries the
// count into the deferred-passes record it writes, so a repository that dies
// in its deferred passes after every recovery still reaches the bound; the
// record, and its count, go only when the last deferred pass completes or an
// explicit index starts the bound over.
func beginMarkerRecovery(ws graph.RepoWorkStore, row graph.RepoWork, logger *zap.Logger) func(ctx context.Context, err error) {
	if ws == nil || row.Kind == "" {
		return func(context.Context, error) {}
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	prev := row.Attempts
	if err := ws.SetRepoWorkAttempts(row.RepoPrefix, row.Kind, prev+1); err != nil {
		logger.Warn("indexer: record recovery attempt failed",
			zap.String("repo", row.RepoPrefix), zap.String("kind", string(row.Kind)), zap.Error(err))
	}
	return func(ctx context.Context, err error) {
		if err == nil {
			return
		}
		cancelled := ctx != nil && ctx.Err() != nil
		if !cancelled && !recoveryErrRetryable(err) {
			return
		}
		if restoreErr := ws.SetRepoWorkAttempts(row.RepoPrefix, row.Kind, prev); restoreErr != nil {
			logger.Warn("indexer: restore recovery attempt count failed",
				zap.String("repo", row.RepoPrefix), zap.String("kind", string(row.Kind)), zap.Error(restoreErr))
		}
	}
}

// recoveryErrRetryable reports a transient write refusal that says nothing
// about whether the repository's index can finish: the warmup WAL-pressure
// refusal, which the warmup retries serially in the same start, and the
// resolver's refused reindex batch.
func recoveryErrRetryable(err error) bool {
	return errors.Is(err, store_sqlite.ErrWarmupWALPressure) || errors.Is(err, resolver.ErrReindexWriteRefused)
}

// Recovery reasons, as ReconcileRepoCtx logs them beside route=full_retrack.
const (
	recoveryReasonRetrackMarker     = "retrack_marker"
	recoveryReasonMissingIndexState = "missing_index_state"
	recoveryReasonDeferredContracts = "deferred_contracts"
)

// markerRoute is what a repository's durable records ask of the restart.
type markerRoute struct {
	// fullRetrack forces a whole-repository re-track before ready; reason
	// says why.
	fullRetrack bool
	reason      string
	// resumeFirstIndex: a direct first index was cut after it recorded some
	// mtimes. The census route resumes it, but never as a no-op, and its end
	// publishes like the first index would have.
	resumeFirstIndex bool
	// rearm lists deferred passes owed without a re-parse.
	rearm []string
	// row is the record the route came from, empty for missing_index_state.
	row graph.RepoWork
	// exhausted: automatic recovery from row has stopped.
	exhausted bool
}

// counted reports whether the route is a recovery the bound counts.
func (r markerRoute) counted() bool {
	return (r.fullRetrack || r.resumeFirstIndex) && r.row.Kind != ""
}

// markerRouteAtBoot reads this repository's records and freshness row and
// returns the recovery they ask for. It runs in ReconcileRepoCtx, which only
// reaches it for a repository with prior mtimes.
//
//	re-track record, replace          → full_retrack reason=retrack_marker
//	re-track record, first_index      → resume through the census route
//	no record, no freshness row       → full_retrack reason=missing_index_state
//	deferred record owing contracts   → full_retrack reason=deferred_contracts
//	deferred record, other passes     → re-arm them, no re-parse
//
// A record whose recovery is exhausted forces nothing; it stays for status.
func (idx *Indexer) markerRouteAtBoot() markerRoute {
	ws := idx.repoWorkStoreFor(idx.graph)
	if ws == nil {
		return markerRoute{}
	}
	rows := ws.RepoWork(idx.repoPrefix)
	if row, ok := graph.FindRepoWork(rows, graph.RepoWorkRetrack); ok {
		if row.RecoveryExhausted() {
			return markerRoute{row: row, exhausted: true}
		}
		if row.Phase == graph.RetrackPhaseFirstIndex {
			return markerRoute{resumeFirstIndex: true, row: row}
		}
		return markerRoute{fullRetrack: true, reason: recoveryReasonRetrackMarker, row: row}
	}
	if reader, ok := idx.graph.(graph.RepoIndexStateReader); ok {
		if _, found, err := reader.GetRepoIndexState(idx.repoPrefix); err == nil && !found {
			return markerRoute{fullRetrack: true, reason: recoveryReasonMissingIndexState}
		}
	}
	if row, ok := graph.FindRepoWork(rows, graph.RepoWorkDeferredPasses); ok {
		if row.HasPass(graph.DeferredPassEnrich) && !idx.semanticProvidersPresent() {
			// Providers were switched off after the record was written.
			// Nothing would ever run, or clear, that pass, and re-arming it
			// would count the repository as changed on every start.
			if err := ws.ClearRepoWorkPasses(idx.repoPrefix, graph.RepoWorkDeferredPasses, graph.DeferredPassEnrich); err != nil {
				idx.logger.Warn("indexer: drop enrichment owed without providers failed",
					zap.String("repo", idx.repoPrefix), zap.Error(err))
			} else {
				row.Passes = withoutPass(row.Passes, graph.DeferredPassEnrich)
				if len(row.Passes) == 0 {
					return markerRoute{}
				}
			}
		}
		if row.HasPass(graph.DeferredPassContracts) {
			if row.RecoveryExhausted() {
				return markerRoute{row: row, exhausted: true}
			}
			return markerRoute{fullRetrack: true, reason: recoveryReasonDeferredContracts, row: row}
		}
		return markerRoute{rearm: row.Passes, row: row}
	}
	return markerRoute{}
}

// withoutPass returns passes without pass, in a new slice.
func withoutPass(passes []string, pass string) []string {
	out := make([]string, 0, len(passes))
	for _, p := range passes {
		if p != pass {
			out = append(out, p)
		}
	}
	return out
}

// logMarkerRoute reports a recovery the records chose, or the stop of one.
func (idx *Indexer) logMarkerRoute(r markerRoute) {
	switch {
	case r.exhausted:
		idx.logger.Error("indexer: automatic recovery stopped",
			zap.String("repo", idx.repoPrefix),
			zap.String("kind", string(r.row.Kind)),
			zap.Int("attempts", r.row.Attempts),
			zap.String("action", "run index_repository to rebuild this repository"))
	case r.fullRetrack, r.resumeFirstIndex:
		reason := r.reason
		if r.resumeFirstIndex {
			reason = "first_index_resume"
		}
		idx.logger.Info("indexer: recovering interrupted repository work",
			zap.String("repo", idx.repoPrefix),
			zap.String("reason", reason),
			zap.Int("attempt", r.row.Attempts+1))
	case len(r.rearm) > 0:
		idx.logger.Info("indexer: re-arming deferred passes an interrupted start left",
			zap.String("repo", idx.repoPrefix),
			zap.Strings("passes", r.rearm))
	}
}

// finishFirstIndexResume publishes the end of a first index a restart resumed
// through the census route. The route wrote the files the cut-short index had
// not reached; this ends the re-track record and records the passes the first
// index would have deferred: enrichment, which it never reached, and in batch
// mode the workspace resolve. The contract pass is not owed again: a first
// index cut before publication never accepted its contract journal, and the
// route's own contract refresh covers what it re-parsed.
//
// The freshness row the route wrote is republished unchanged when there is
// one, so its workspace fingerprint survives.
//
// A shadow first index can land here too: its post-publication defers write
// the mtimes (finishColdIndexCensus) before the publish defer runs, so a kill
// between the two leaves mtimes with a first_index record. Its contract
// registry is lost with the process, the same accepted gap as a direct first
// index cut after its contract journal was staged.
func (idx *Indexer) finishFirstIndexResume(ctx context.Context, rootAbs string, result *IndexResult, deferResolve bool) ([]string, error) {
	ws := idx.repoWorkStoreFor(idx.graph)
	if ws == nil || result == nil {
		return nil, nil
	}
	var passes []string
	if deferResolve {
		passes = append(passes, graph.DeferredPassResolve)
	}
	if result.FileCount > 0 && idx.semanticProvidersPresent() {
		passes = append(passes, graph.DeferredPassEnrich)
	}
	st := graph.RepoIndexState{}
	found := false
	if reader, ok := idx.graph.(graph.RepoIndexStateReader); ok {
		if existing, ok, err := reader.GetRepoIndexState(idx.repoPrefix); err == nil && ok {
			st, found = existing, true
		}
	}
	if !found {
		st = idx.repoIndexStateFor(rootAbs, "", result.NodeCount, result.EdgeCount)
	}
	if err := publishRepoIndexStateRetrying(ctx, ws, st, passes); err != nil {
		return nil, fmt.Errorf("indexer: publish resumed first index for %s: %w", idx.repoPrefix, err)
	}
	return graph.NormalizeRepoWorkPasses(passes), nil
}

type automaticRecoveryKey struct{}

// WithAutomaticRecovery marks ctx as a load the daemon started on its own
// (startup warmup) rather than one a user asked for. Past the recovery bound,
// an automatic cold track of a repository whose earlier attempts were cut
// short is refused, so an index that kills the process does not repeat on
// every start; an explicit request still runs.
func WithAutomaticRecovery(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, automaticRecoveryKey{}, true)
}

func isAutomaticRecovery(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(automaticRecoveryKey{}).(bool)
	return marked
}

// ErrAutomaticRecoveryStopped is returned for an automatic cold track of a
// repository whose recovery reached the attempt bound.
var ErrAutomaticRecoveryStopped = errors.New("automatic recovery stopped")

// trackRecoveryStart counts a cold track over an existing re-track record as
// a recovery. A shadow first index records no mtimes, so the restart after
// one that was killed comes back through a cold track instead of
// ReconcileRepoCtx; without this, a repository whose index kills the daemon
// would loop on every start. It returns the settle function, and an error
// when an automatic track is past the bound. A track nobody started
// automatically is an explicit request and resets the count instead.
func (idx *Indexer) trackRecoveryStart(ctx context.Context) (func(context.Context, error), error) {
	noop := func(context.Context, error) {}
	ws := idx.repoWorkStoreFor(idx.graph)
	if ws == nil {
		return noop, nil
	}
	if !isAutomaticRecovery(ctx) {
		// An explicit request runs whatever the count says and starts the
		// bound over; only automatic recoveries are counted.
		idx.resetRecoveryAttempts(idx.graph)
		return noop, nil
	}
	row, ok := graph.FindRepoWork(ws.RepoWork(idx.repoPrefix), graph.RepoWorkRetrack)
	if !ok {
		return noop, nil
	}
	if row.RecoveryExhausted() {
		idx.logMarkerRoute(markerRoute{row: row, exhausted: true})
		return noop, fmt.Errorf("%w for %s after %d unfinished attempts; run index_repository",
			ErrAutomaticRecoveryStopped, idx.repoPrefix, row.Attempts)
	}
	idx.logger.Info("indexer: recovering interrupted repository work",
		zap.String("repo", idx.repoPrefix),
		zap.String("reason", "interrupted_cold_track"),
		zap.Int("attempt", row.Attempts+1))
	return beginMarkerRecovery(ws, row, idx.logger), nil
}
