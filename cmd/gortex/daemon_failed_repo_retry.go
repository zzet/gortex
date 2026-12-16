package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

// unavailableRepoRetryDelays backs off background retries of configured
// repositories whose startup load ended failed or missing, growing up to
// 10 minutes for transient causes (WAL pressure and missing paths).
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
// the loop stops retrying it in this process. Transient failures (WAL pressure
// and missing paths) keep retrying on the growing backoff schedule above.
const maxNonTransientRepoRetries = 3

// afterRecoveredRepoFinishHook is a test-only seam invoked immediately after
// FinishRepoLoad marks a recovered repository ready, before its watcher is
// attached or ResolveRecoveredRepo publishes cross-repository edges.
var afterRecoveredRepoFinishHook func(ctx context.Context, rec indexer.RepoLoad)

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
// on its own (WAL pressure or a missing path that can return) and therefore
// warrants open-ended retries with growing backoff.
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

// retryUnavailableReposLoop retries configured repositories whose load ended
// failed or missing until each one loads, leaves configuration, can no longer
// be retried, or ctx is canceled. Transient failures (WAL pressure and missing
// paths) keep retrying on a growing backoff schedule up to 10 minutes; other
// failures stop after maxNonTransientRepoRetries attempts, and a load that
// panics stops immediately. Stopped loads are marked via
// MarkRepoLoadRetryStopped so client guidance no longer promises a retry.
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
	nonTransientFailures := map[string]int{}
	for attempt := 0; hasUnavailableRepoLoads(state, stopped); attempt++ {
		timer := time.NewTimer(delays[min(attempt, len(delays)-1)])
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		type pendingRecoveredRepo struct {
			prefix          string
			finishRelations func()
		}
		var recovered []pendingRecoveredRepo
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
			panicked, err := retryRepoLoad(ctx, state, load.entry, logger)
			state.multiIndexer.FinishRepoLoad(load.root, err)
			if ctx.Err() != nil {
				// Release only if the load did not admit the repo as ready; a
				// repo already marked ready with unpublished relations must
				// keep relations pending.
				if rec, ok := state.multiIndexer.RepoLoadFor(load.root); !ok || !rec.State.Ready() {
					finishRelations()
				}
				return
			}
			rec, _ := state.multiIndexer.RepoLoadFor(load.root)
			if panicked {
				stopped[load.root] = true
				state.multiIndexer.MarkRepoLoadRetryStopped(load.root)
			} else if !rec.State.Ready() {
				if isTransientUnavailableLoad(rec, err) {
					delete(nonTransientFailures, load.root)
				} else {
					nonTransientFailures[load.root]++
					if nonTransientFailures[load.root] >= maxNonTransientRepoRetries {
						stopped[load.root] = true
						state.multiIndexer.MarkRepoLoadRetryStopped(load.root)
					}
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
			if rec.Prefix != "" {
				recovered = append(recovered, pendingRecoveredRepo{
					prefix:          rec.Prefix,
					finishRelations: finishRelations,
				})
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
		for i := range recovered {
			if ctx.Err() != nil {
				return
			}
			prefix := recovered[i].prefix
			if err := state.multiIndexer.ResolveRecoveredRepo(ctx, prefix); err != nil {
				if ctx.Err() == nil {
					logger.Warn("daemon: resolve catch-up after recovered repository failed",
						zap.String("repo", prefix), zap.Error(err))
				}
				// Never clear pending relations when catch-up fails or a write
				// is refused.
				continue
			}
			recovered[i].finishRelations()
		}
	}
}

// retryRepoLoad runs one load attempt. A panic is recovered into an error, as
// warmup's per-repository guard does, so one repository cannot take the
// daemon down from the retry goroutine.
func retryRepoLoad(ctx context.Context, state *daemonState, entry config.RepoEntry, logger *zap.Logger) (panicked bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("daemon: background retry panic recovered",
				zap.String("path", entry.Path), zap.Any("panic", r))
			panicked, err = true, fmt.Errorf("retry crashed while loading this repository: %v", r)
		}
	}()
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
	_, err = warmupLoadRepo(ctx, accounting, state, entry, warmupPriorMtimes(state, entry, logger), false, logger)
	return false, err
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
}
