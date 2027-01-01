package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/resolver"
)

// unavailableRepoRetryDelays backs off background retries of configured
// repositories whose startup load ended failed or missing, growing up to
// 10 minutes.
var unavailableRepoRetryDelays = []time.Duration{
	5 * time.Second,
	15 * time.Second,
	30 * time.Second,
	60 * time.Second,
	2 * time.Minute,
	5 * time.Minute,
	10 * time.Minute,
}

// maxNonTransientRepoRetries bounds how many background retry attempts a
// non-transient load failure (parse, resolve, permission, etc.) gets before
// the loop stops retrying it in this process.
const maxNonTransientRepoRetries = 3

// maxTransientRepoRetries bounds the same loop for a transient failure (WAL
// pressure, a path that is missing). The delay between attempts is capped
// too, but without a cap on the number a repository that never recovers is
// retried for the rest of the process. A load that succeeds resets the count.
// One higher than the non-transient cap: a transient refusal is the one most
// likely to clear, so it gets one more chance before it stays failed.
const maxTransientRepoRetries = 4

// afterRecoveredRepoFinishHook is a test-only seam invoked immediately after
// FinishRepoLoad marks a recovered repository ready, before its watcher is
// attached or ResolveRecoveredRepo publishes cross-repository edges.
var afterRecoveredRepoFinishHook func(ctx context.Context, rec indexer.RepoLoad)

// afterRecoveredRepoWatcherAttachHook is a test-only seam invoked after
// attachRecoveredRepoWatcher runs for a recovered repository.
var afterRecoveredRepoWatcherAttachHook func(prefix string)

// resolveRecoveredRepoFn runs post-recovery cross-repository catch-up; tests
// may override it to inject deterministic non-transient catch-up failures.
var resolveRecoveredRepoFn = func(ctx context.Context, mi *indexer.MultiIndexer, prefix string) error {
	return mi.ResolveRecoveredRepo(ctx, prefix)
}

// unavailableRepoLoad is one load the retry loop may run: the resolved entry
// to load and the configured record it ends.
type unavailableRepoLoad struct {
	entry config.RepoEntry
	root  string
}

// restartableRepoLoads resolves the configured repositories the way warmup
// does and keeps those whose record ended failed or missing (prefix
// collisions excepted). A missing directory that is still absent is skipped,
// as is any root in skip.
func restartableRepoLoads(ctx context.Context, state *daemonState, logger *zap.Logger, skip map[string]bool) []unavailableRepoLoad {
	if state.configManager == nil || state.configManager.Global() == nil {
		return nil
	}
	// Read pending bare-owner transitions without running recovery: calling
	// RecoverPublishedBareOwners on every retry tick would duplicate its own
	// scheduler and resume rebuilds outside its backoff.
	var protected map[string]bool
	if state.lifecycle != nil {
		if pending := state.lifecycle.PendingBareOwnerTransitions(); len(pending) > 0 {
			protected = make(map[string]bool, len(pending))
			for _, m := range pending {
				if m.Graph.RepoPrefix != "" {
					protected[m.Graph.RepoPrefix] = true
				}
			}
		}
	}
	var out []unavailableRepoLoad
	for _, entry := range resolveLoadableRepos(ctx, state, state.configManager.Global().ReposSnapshot(), protected) {
		root, ok := state.multiIndexer.RestartableLoadRoot(entry.Path)
		if !ok || skip[root] {
			continue
		}
		if load, ok := state.multiIndexer.RepoLoadFor(root); ok {
			if load.Prefix != "" && state.lifecycle != nil && state.lifecycle.RepositoryAdmissionClosed(load.Prefix) {
				continue
			}
			if load.State == indexer.RepoLoadMissing {
				if st, err := os.Stat(root); err != nil || !st.IsDir() {
					continue
				}
			}
		}
		out = append(out, unavailableRepoLoad{entry: entry, root: root})
	}
	return out
}

// isTransientUnavailableLoad reports whether a failed or missing load may clear
// on its own (WAL pressure or a missing path that can return). Such a load is
// retried with growing backoff, up to maxTransientRepoRetries times.
func isTransientUnavailableLoad(rec indexer.RepoLoad, err error) bool {
	if rec.State == indexer.RepoLoadMissing {
		return true
	}
	if errors.Is(err, store_sqlite.ErrWarmupWALPressure) {
		return true
	}
	return strings.Contains(rec.Reason, store_sqlite.ErrWarmupWALPressure.Error())
}

// hasUnavailableRepoLoads reports whether a still-configured repository outside
// skip ended its load failed or missing (prefix collisions excepted), so the
// retry loop still has something to do. Any unavailable record whose root has
// left configuration is forgotten so sessions in that root stop seeing
// repo_unavailable.
func hasUnavailableRepoLoads(state *daemonState, skip map[string]bool) bool {
	if state == nil || state.multiIndexer == nil {
		return false
	}
	if state.configManager != nil && state.configManager.Global() != nil {
		state.multiIndexer.PruneUnconfiguredRepoLoads(state.configManager.Global().ReposSnapshot())
	}
	for _, load := range state.multiIndexer.RepoLoads() {
		if !load.State.Unavailable() || load.ErrorCode == "prefix_collision" || skip[load.Root] {
			continue
		}
		return true
	}
	return false
}

// pendingRecoveredRepo holds the cross-repository relation catch-up debt for
// one recovered repository across retry ticks until ResolveRecoveredRepo
// publishes cleanly or the repository is removed or replaced.
type pendingRecoveredRepo struct {
	root            string
	prefix          string
	indexer         *indexer.Indexer
	finishRelations func()
}

// pruneRemovedOrReplacedPendingResolve clears relation debt once for any
// recovered repository that has since been untracked, replaced by a different
// Indexer instance, or reverted out of the Ready load state.
func pruneRemovedOrReplacedPendingResolve(state *daemonState, pendingResolve map[string]*pendingRecoveredRepo) {
	if state == nil || state.multiIndexer == nil {
		return
	}
	for root, pending := range pendingResolve {
		cur := state.multiIndexer.GetIndexer(pending.prefix)
		if cur == nil || (pending.indexer != nil && cur != pending.indexer) {
			state.multiIndexer.UnbindRecoveryRelationsOwner(pending.prefix, pending.indexer)
			pending.finishRelations()
			delete(pendingResolve, root)
			continue
		}
		if rec, ok := state.multiIndexer.RepoLoadFor(root); ok && !rec.State.Ready() {
			state.multiIndexer.UnbindRecoveryRelationsOwner(pending.prefix, pending.indexer)
			pending.finishRelations()
			delete(pendingResolve, root)
		}
	}
}

func hasActivePendingResolve(pendingResolve map[string]*pendingRecoveredRepo, stopped map[string]bool) bool {
	for root := range pendingResolve {
		if !stopped[root] {
			return true
		}
	}
	return false
}

func isTransientCatchupError(err error) bool {
	return errors.Is(err, resolver.ErrReindexWriteRefused) || errors.Is(err, store_sqlite.ErrWarmupWALPressure)
}

// retryUnavailableReposLoop retries configured repositories whose load ended
// failed or missing until each one loads, leaves configuration, can no longer
// be retried, or ctx is canceled. Transient failures (WAL pressure and missing
// paths) retry on a growing backoff up to 10 minutes, and stop after
// maxTransientRepoRetries attempts; other failures stop after
// maxNonTransientRepoRetries attempts, and a load that panics stops
// immediately. A load that succeeds resets its count. Stopped loads are marked
// via MarkRepoLoadRetryStopped so client guidance no longer promises a retry.
//
// When post-recovery catch-up (ResolveRecoveredRepo) fails or hits a refused
// write, the repository stays ready without reloading or reattaching its
// watcher while its relation debt stays pending and retries only
// ResolveRecoveredRepo on the same bounded backoff until publication succeeds
// or the repository is removed or replaced.
func retryUnavailableReposLoop(
	ctx context.Context,
	state *daemonState,
	controller *realController,
	logger *zap.Logger,
	delays []time.Duration,
) {
	if logger == nil {
		logger = zap.NewNop()
	}
	if len(delays) == 0 {
		delays = unavailableRepoRetryDelays
	}
	stopped := map[string]bool{}
	transientFailures := map[string]int{}
	nonTransientFailures := map[string]int{}
	pendingResolve := map[string]*pendingRecoveredRepo{}
	catchupStopped := map[string]bool{}
	nonTransientCatchupFailures := map[string]int{}
	for attempt := 0; ; attempt++ {
		pruneRemovedOrReplacedPendingResolve(state, pendingResolve)
		if !hasUnavailableRepoLoads(state, stopped) && !hasActivePendingResolve(pendingResolve, catchupStopped) {
			return
		}
		timer := time.NewTimer(delays[min(attempt, len(delays)-1)])
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		for _, load := range restartableRepoLoads(ctx, state, logger, stopped) {
			if ctx.Err() != nil {
				return
			}
			if !state.multiIndexer.RestartRepoLoad(load.root) {
				continue
			}
			// Mark cross-repository relations pending BEFORE retryRepoLoad
			// registers the repository ready so there is no gap between
			// markRepoRegistered / FinishRepoLoad and ResolveRecoveredRepo.
			finishRelations := state.multiIndexer.BeginRecoveryRelations()
			owner, panicked, err := retryRepoLoad(ctx, state, load.entry, logger)
			state.multiIndexer.FinishRepoLoad(load.root, err)
			if ctx.Err() != nil {
				// Release only if the load did not admit the repo as ready; a
				// repo already marked ready with unpublished relations binds
				// teardown strictly to the exact owner this recovery installed
				// (releasing immediately if a replacement already superseded it).
				if rec, ok := state.multiIndexer.RepoLoadFor(load.root); !ok || !rec.State.Ready() {
					finishRelations()
				} else if rec.Prefix != "" && owner != nil {
					state.multiIndexer.BindRecoveryRelationsOwner(rec.Prefix, owner, finishRelations)
				} else {
					finishRelations()
				}
				return
			}
			rec, _ := state.multiIndexer.RepoLoadFor(load.root)
			if panicked {
				stopped[load.root] = true
				state.multiIndexer.MarkRepoLoadRetryStopped(load.root)
			} else if !rec.State.Ready() {
				// Keep both failure counters until a load actually recovers so
				// alternating transient and non-transient failures remain bounded.
				if isTransientUnavailableLoad(rec, err) {
					transientFailures[load.root]++
				} else {
					nonTransientFailures[load.root]++
				}
				totalFailures := transientFailures[load.root] + nonTransientFailures[load.root]
				if nonTransientFailures[load.root] >= maxNonTransientRepoRetries || totalFailures >= maxTransientRepoRetries {
					stopped[load.root] = true
					state.multiIndexer.MarkRepoLoadRetryStopped(load.root)
				}
			}
			if !rec.State.Ready() {
				finishRelations()
				logger.Warn("daemon: background retry of unavailable repository failed",
					zap.String("path", load.root),
					zap.String("state", string(rec.State)),
					zap.String("reason", rec.Reason),
					zap.Int("attempt", attempt+1),
					zap.Bool("retry_stopped", stopped[load.root]))
				continue
			}
			delete(nonTransientFailures, load.root)
			delete(transientFailures, load.root)
			if rec.Prefix != "" && owner != nil {
				if prev := pendingResolve[load.root]; prev != nil {
					state.multiIndexer.UnbindRecoveryRelationsOwner(prev.prefix, prev.indexer)
					prev.finishRelations()
				}
				if state.multiIndexer.BindRecoveryRelationsOwner(rec.Prefix, owner, finishRelations) {
					pendingResolve[load.root] = &pendingRecoveredRepo{
						root:            load.root,
						prefix:          rec.Prefix,
						indexer:         owner,
						finishRelations: finishRelations,
					}
					delete(catchupStopped, load.root)
					delete(nonTransientCatchupFailures, load.root)
				} else {
					// A same-prefix replacement already superseded owner before
					// bind; BindRecoveryRelationsOwner released finishRelations.
					delete(pendingResolve, load.root)
					delete(catchupStopped, load.root)
					delete(nonTransientCatchupFailures, load.root)
					continue
				}
			} else {
				finishRelations()
			}
			if afterRecoveredRepoFinishHook != nil {
				afterRecoveredRepoFinishHook(ctx, rec)
			}
			logger.Info("daemon: background retry recovered repository",
				zap.String("path", load.root),
				zap.String("repo", rec.Prefix),
				zap.Int("attempt", attempt+1))
			attachRecoveredRepoWatcher(ctx, state, controller, rec.Prefix, logger)
		}
		pruneRemovedOrReplacedPendingResolve(state, pendingResolve)
		roots := make([]string, 0, len(pendingResolve))
		for root := range pendingResolve {
			if !catchupStopped[root] {
				roots = append(roots, root)
			}
		}
		sort.Strings(roots)
		for _, root := range roots {
			if ctx.Err() != nil {
				return
			}
			pending := pendingResolve[root]
			if pending == nil {
				continue
			}
			err := resolveRecoveredRepoFn(ctx, state.multiIndexer, pending.prefix)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				if isTransientCatchupError(err) {
					delete(nonTransientCatchupFailures, root)
				} else {
					nonTransientCatchupFailures[root]++
					if nonTransientCatchupFailures[root] >= maxNonTransientRepoRetries {
						catchupStopped[root] = true
					}
				}
				logger.Warn("daemon: resolve catch-up after recovered repository failed",
					zap.String("repo", pending.prefix),
					zap.Int("attempt", attempt+1),
					zap.Bool("retry_stopped", catchupStopped[root]),
					zap.Error(err))
				// Never clear pending relations when catch-up fails or a write
				// is refused; the debt stays in pendingResolve for retry (and
				// remains bound to the owner's teardown even once stopped).
				continue
			}
			state.multiIndexer.UnbindRecoveryRelationsOwner(pending.prefix, pending.indexer)
			pending.finishRelations()
			delete(pendingResolve, root)
			delete(nonTransientCatchupFailures, root)
			delete(catchupStopped, root)
		}
	}
}

// retryRepoLoad runs one load attempt and returns the exact Indexer installed
// by that attempt (if any). A panic is recovered into an error, as warmup's
// per-repository guard does, so one repository cannot take the daemon down
// from the retry goroutine.
func retryRepoLoad(ctx context.Context, state *daemonState, entry config.RepoEntry, logger *zap.Logger) (owner *indexer.Indexer, panicked bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("daemon: background retry panic recovered",
				zap.String("path", entry.Path), zap.Any("panic", r))
			owner, panicked, err = nil, true, fmt.Errorf("retry crashed while loading this repository: %v", r)
		}
	}()
	loadCtx, capturedOwner := indexer.WithRecoveryOwnerCapture(ctx)
	var changed, files atomic.Int64
	var unknown atomic.Bool
	var prefixes sync.Map
	accounting := warmupRepoAccounting{
		changed:  &changed,
		files:    &files,
		unknown:  &unknown,
		prefixes: &prefixes,
		frontier: newWarmupDeltaFrontier(),
	}
	_, err = warmupLoadRepo(loadCtx, accounting, state, entry, warmupPriorMtimes(state, entry, logger), false, logger)
	_, owner = capturedOwner()
	return owner, false, err
}

func attachRecoveredRepoWatcher(ctx context.Context, state *daemonState, controller *realController, prefix string, logger *zap.Logger) {
	if controller == nil || prefix == "" {
		return
	}
	live := controller.watcher()
	if live == nil {
		return
	}
	var watchCfg config.WatchConfig
	if state.configManager != nil {
		if cfg := state.configManager.GetRepoConfig(prefix); cfg != nil {
			watchCfg = cfg.Watch
		}
	}
	if err := live.AddRepoContext(ctx, prefix, watchCfg); err != nil {
		logger.Warn("daemon: failed to attach watcher for recovered repository",
			zap.String("repo", prefix), zap.Error(err))
	}
	if afterRecoveredRepoWatcherAttachHook != nil {
		afterRecoveredRepoWatcherAttachHook(prefix)
	}
}
