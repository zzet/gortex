package server

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

const repoSnapshotTTL = 5 * time.Second

type repoStatsContextReader interface {
	RepoStatsContext(context.Context) (map[string]graph.GraphStats, error)
}

type repoSnapshotFlight = snapshotFlight[[]repoEntry]

type repoSnapshotCache struct {
	snapshotCache[[]repoEntry]
}

func (c *repoSnapshotCache) get(ctx context.Context, g graph.Store, pin *graphview.BasePin) ([]repoEntry, time.Duration, error) {
	return c.snapshotCache.get(ctx, pin, repoSnapshotTTL, func() uint64 { return graph.WithdrawnRepoEpoch(g) }, "repo snapshot", func(queryCtx context.Context) ([]repoEntry, error) {
		if reader, ok := g.(repoStatsContextReader); ok {
			stats, err := reader.RepoStatsContext(queryCtx)
			return repoEntries(stats), err
		}
		stats := g.RepoStats()
		return repoEntries(stats), queryCtx.Err()
	})
}
