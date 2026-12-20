package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reach"
)

func (state *daemonState) purgeStartupOrphans(ctx context.Context, logger *zap.Logger, resolved []config.RepoEntry, protected, held map[string]bool) {
	store, ok := state.graph.(interface {
		OrphanRepoPrefixesContext(context.Context, []string) []string
		DrainStartupOrphanBaseRowsContext(context.Context, string, func(string, int)) error
	})
	if !ok {
		return
	}
	known := func() []string {
		repos := state.configManager.Global().ReposSnapshot()
		prefixes := warmupKnownPrefixes(state.configManager, state.multiIndexer, repos, resolved)
		for prefix := range protected {
			prefixes = append(prefixes, prefix)
		}
		for prefix := range held {
			prefixes = append(prefixes, prefix)
		}
		return prefixes
	}
	work, ok := state.graph.(interface {
		AllRepoWork() []graph.RepoWork
		StartupOrphanPending(string) bool
		ClaimStartupOrphan(context.Context, string) error
		ResumeStartupOrphan(context.Context, string, *store_sqlite.StartupOrphanResume, func(string, int)) error
	})
	if !ok {
		return
	}
	prefixes := store.OrphanRepoPrefixesContext(ctx, known())
	for _, row := range work.AllRepoWork() {
		if row.Kind == graph.RepoWorkStartupOrphan {
			prefixes = append(prefixes, row.RepoPrefix)
		}
	}
	slices.Sort(prefixes)
	prefixes = slices.Compact(prefixes)
	progress := make(map[string]daemon.OrphanPurgeStatus)
	resumes := make(map[string]*store_sqlite.StartupOrphanResume)
	baseDone := make(map[string]bool)
	backoff := 100 * time.Millisecond
	for len(prefixes) > 0 && ctx.Err() == nil {
		retry := make([]string, 0, len(prefixes))
		for _, prefix := range prefixes {
			if ctx.Err() != nil {
				return
			}
			configured := func() bool {
				for _, group := range []map[string]bool{protected, held} {
					for name, active := range group {
						if active && strings.EqualFold(name, prefix) {
							return true
						}
					}
				}
				// A later configuration is a waiter's intent once the durable
				// claim exists. A live owner is still excluded by the lane guard.
				claimed := slices.ContainsFunc(work.AllRepoWork(), func(row graph.RepoWork) bool {
					return row.Kind == graph.RepoWorkStartupOrphan && row.RepoPrefix == prefix
				})
				return !claimed && slices.ContainsFunc(known(), func(name string) bool {
					return strings.EqualFold(name, prefix)
				})
			}
			row := progress[prefix]
			row.Prefix = prefix
			publish := func(phase string) {
				row.Phase = phase
				snapshot := row
				state.orphanPurge.Store(&snapshot)
				progress[prefix] = row
			}
			err := state.multiIndexer.PurgeUnownedStartupPrefix(ctx, prefix, configured, func() error {
				if err := work.ClaimStartupOrphan(ctx, prefix); err != nil {
					return err
				}
				publish("draining")
				finish := startWarmupStep(logger, "orphan_prefix_purge", zap.String("repo", prefix))
				committed := func(phase string, count int) {
					switch phase {
					case "outgoing_edges", "incident_edges":
						row.EdgesRemoved += count
					case "unreferenced_nodes", "residual_nodes":
						row.NodesRemoved += count
					case "sidecars", "fts":
						row.SidecarsRemoved += count
					}
					reach.InvalidateIndex()
					publish(phase)
				}
				var err error
				if !baseDone[prefix] {
					err = store.DrainStartupOrphanBaseRowsContext(ctx, prefix, committed)
					if err == nil {
						baseDone[prefix] = true
					}
				}
				if err == nil {
					resume := resumes[prefix]
					if resume == nil {
						resume = &store_sqlite.StartupOrphanResume{}
						resumes[prefix] = resume
					}
					err = work.ResumeStartupOrphan(ctx, prefix, resume, committed)
				}
				if err != nil {
					finish(zap.String("outcome", "incomplete"), zap.Error(err))
					return err
				}
				delete(resumes, prefix)
				delete(baseDone, prefix)
				reach.InvalidateIndex()
				publish("completed")
				finish(zap.String("outcome", "purged"))
				return nil
			})
			switch {
			case errors.Is(err, store_sqlite.ErrStartupOrphanResidueLarge):
				// Retain the claim when the final population still exceeds its cap.
				publish("deferred")
				logger.Warn("daemon: startup orphan has oversized residual work", zap.String("prefix", prefix), zap.Error(err))
			case errors.Is(err, store_sqlite.ErrStartupOrphanDeferred), errors.Is(err, indexer.ErrStartupOrphanAdmissionBusy):
				publish("deferred")
				retry = append(retry, prefix)
			case err != nil:
				publish("incomplete")
				if ctx.Err() == nil {
					logger.Warn("daemon: purging orphaned repo prefix failed", zap.String("prefix", prefix), zap.Error(err))
				}
			case work.StartupOrphanPending(prefix):
				// We never entered the callback: preserve the old fence rather
				// than discarding it in the presence of a conflicting owner.
				publish("incomplete")
			}
		}
		prefixes = retry
		if len(prefixes) == 0 {
			return
		}
		// PurgeUnownedStartupPrefix returned, releasing both batch and prefix
		// gates. The durable claim alone remains in force during backoff.
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, 2*time.Second)
	}
}
