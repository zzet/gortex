package server

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

// statsSnapshotTTL bounds how long the dashboard reuses one whole-corpus
// histogram. Stats builds its per-kind and per-language counts with a scan of
// the generation's nodes, so polled and concurrent dashboard requests share
// one collection rather than each rescanning the corpus.
const statsSnapshotTTL = 30 * time.Second

// statsContextReader is implemented by stores that can bound a stats read to
// the caller's deadline instead of scanning to completion.
type statsContextReader interface {
	StatsContext(context.Context) (graph.GraphStats, error)
}

type statsSnapshotCache struct {
	snapshotCache[graph.GraphStats]
}

func (c *statsSnapshotCache) get(ctx context.Context, g graph.Store, pin *graphview.BasePin) (graph.GraphStats, time.Duration, error) {
	return c.snapshotCache.get(ctx, pin, statsSnapshotTTL, func() uint64 { return graph.WithdrawnRepoEpoch(g) }, "stats snapshot", func(queryCtx context.Context) (graph.GraphStats, error) {
		if reader, ok := g.(statsContextReader); ok {
			return reader.StatsContext(queryCtx)
		}
		stats := g.Stats()
		return stats, queryCtx.Err()
	})
}
