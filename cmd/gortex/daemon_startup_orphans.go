package main

import (
	"context"
	"errors"
	"slices"
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reach"
)

func (state *daemonState) purgeStartupOrphans(ctx context.Context, logger *zap.Logger, resolved []config.RepoEntry, protected, held map[string]bool) {
	store, ok := state.graph.(interface {
		OrphanRepoPrefixesContext(context.Context, []string) []string
		DrainStartupOrphanBaseRowsContext(context.Context, string, func(string, int)) error
		PurgeStartupOrphanContext(context.Context, string) error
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
	for _, prefix := range store.OrphanRepoPrefixesContext(ctx, known()) {
		if ctx.Err() != nil {
			return
		}
		folded := strings.ToLower(prefix)
		configured := func() bool {
			return slices.ContainsFunc(known(), func(name string) bool {
				return strings.ToLower(name) == folded
			})
		}
		err := state.multiIndexer.PurgeUnownedStartupPrefix(ctx, prefix, configured, func() error {
			row := daemon.OrphanPurgeStatus{Prefix: prefix}
			publish := func(phase string) {
				row.Phase = phase
				snapshot := row
				state.orphanPurge.Store(&snapshot)
			}
			publish("draining")
			finish := startWarmupStep(logger, "orphan_prefix_purge", zap.String("repo", prefix))
			err := store.DrainStartupOrphanBaseRowsContext(ctx, prefix, func(phase string, count int) {
				if phase == "outgoing_edges" {
					row.EdgesRemoved += count
				} else {
					row.NodesRemoved += count
				}
				reach.InvalidateIndex()
				publish(phase)
			})
			if err == nil {
				publish("finalizing")
				err = store.PurgeStartupOrphanContext(ctx, prefix)
				if err == nil {
					reach.InvalidateIndex()
				}
			}
			if errors.Is(err, store_sqlite.ErrStartupOrphanDeferred) {
				publish("deferred")
				finish(zap.String("outcome", "deferred"), zap.Error(err))
				return nil
			}
			if err != nil {
				publish("incomplete")
				finish(zap.String("outcome", "error"), zap.Error(err))
				return err
			}
			publish("completed")
			finish(zap.String("outcome", "purged"))
			logger.Info("daemon: purged orphaned repo prefix (no tracked repo in config keys under it)", zap.String("prefix", prefix))
			return nil
		})
		if err != nil && ctx.Err() == nil {
			logger.Warn("daemon: purging orphaned repo prefix failed", zap.String("prefix", prefix), zap.Error(err))
		}
	}
}
