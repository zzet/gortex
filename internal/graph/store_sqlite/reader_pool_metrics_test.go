package store_sqlite

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/viewmetrics"
)

func TestReaderPoolMetricsReportOnDemandCheckoutStats(t *testing.T) {
	for _, path := range []string{"disk", "memory"} {
		t.Run(path, func(t *testing.T) {
			var store *Store
			if path == "memory" {
				var err error
				store, err = Open(":memory:")
				require.NoError(t, err)
				t.Cleanup(func() { _ = store.Close() })
			} else {
				store, _ = openTempStore(t)
			}
			stopStoreBackgroundReaders(store)
			require.NoError(t, store.AddBatchChecked([]*graph.Node{{
				ID: "repo/metrics.go::Sentinel", Kind: graph.KindFunction, RepoPrefix: "repo",
			}}, nil))

			type readerPool struct {
				label string
				db    *sql.DB
			}
			pools := []readerPool{{label: "interactive", db: store.db}}
			if path == "memory" {
				require.Same(t, store.db, store.backgroundDB)
				require.Same(t, store.db, store.writerDB)
			} else {
				require.NotSame(t, store.db, store.backgroundDB)
				pools = append(pools, readerPool{label: "background", db: store.backgroundDB})
			}

			before := store.ReaderWaitMark()
			var releases []func()
			var totalWaits int64
			for _, pool := range pools {
				release := holdReaderPool(t, pool.db)
				if pool.label == "interactive" {
					settleReaderPoolMetricWait(t, pool.db, release)
					totalWaits++
					release = holdReaderPool(t, pool.db)
				}
				releases = append(releases, release)
				settleReaderPoolMetricWait(t, pool.db, nil)
				totalWaits++
			}
			require.Equal(t, before.PoolWaits+totalWaits, store.ReaderWaitMark().PoolWaits,
				"the physical waits must exist before testing their per-pool export")

			bound := store.WithReadContext(graph.WithBackgroundReadPool(t.Context())).AtGeneration(3)
			active := readerPoolMetricsSnapshot(bound)
			flat := active.Flat()
			assert.Len(t, active.Gauges, len(pools))
			assert.Len(t, active.Durations, len(pools))
			for _, pool := range pools {
				stats := pool.db.Stats()
				require.Equal(t, stats.MaxOpenConnections, stats.InUse)
				inuse := "store_reader_inuse{pool=" + pool.label + "}"
				wait := "store_reader_wait_seconds{pool=" + pool.label + "}"
				assert.Equal(t, int64(stats.InUse), active.Gauges[inuse])
				assert.Equal(t, stats.WaitCount, active.Durations[wait].Count)
				assert.Equal(t, stats.WaitDuration, active.Durations[wait].Total)
				assert.Equal(t, int64(stats.InUse), flat[inuse])
				assert.Equal(t, stats.WaitCount, flat[wait+"|count"])
				assert.Equal(t, stats.WaitDuration.Milliseconds(), flat[wait+"|total_ms"])
			}
			for _, release := range releases {
				release()
			}
			idle := readerPoolMetricsSnapshot(store)
			assert.Len(t, idle.Gauges, len(pools))
			assert.Equal(t, active.Durations, idle.Durations, "idle sampling must preserve completed wait totals")
			for _, pool := range pools {
				inuse := "store_reader_inuse{pool=" + pool.label + "}"
				assert.Contains(t, idle.Gauges, inuse)
				assert.Zero(t, idle.Gauges[inuse], "returning the readers must lower the next snapshot's gauge")
			}
			if path == "memory" {
				assert.NotContains(t, active.Gauges, "store_reader_inuse{pool=background}")
				assert.NotContains(t, active.Durations, "store_reader_wait_seconds{pool=background}")
			}
		})
	}
}

// The baseline exposes only ReaderWaitMark's aggregate. The interface lets the
// physical fixture reach that baseline without requiring the future exporter.
func readerPoolMetricsSnapshot(store *Store) viewmetrics.Snapshot {
	metrics := viewmetrics.New().Snapshot()
	if source, ok := any(store).(interface {
		AppendReaderPoolMetrics(*viewmetrics.Snapshot)
	}); ok {
		source.AppendReaderPoolMetrics(&metrics)
	}
	return metrics
}

func settleReaderPoolMetricWait(t *testing.T, pool *sql.DB, release func()) {
	t.Helper()
	before := pool.Stats()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() {
		var count int
		done <- pool.QueryRowContext(ctx, "SELECT count(*) FROM nodes").Scan(&count)
		close(done)
	}()
	defer func() {
		cancel()
		for range done {
		}
	}()
	waitForCondition(t, "physical reader pool wait", func() bool {
		return pool.Stats().WaitCount > before.WaitCount
	})
	if release == nil {
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	} else {
		release()
		require.NoError(t, <-done)
	}
	after := pool.Stats()
	// WaitCount is the signal: it went up exactly once. WaitDuration is
	// measured by the clock, and on Windows a wait shorter than the timer
	// resolution adds 0, so the duration can stay equal while the count moved.
	require.Equal(t, before.WaitCount+1, after.WaitCount)
	require.GreaterOrEqual(t, after.WaitDuration, before.WaitDuration)
}

// HoldReadersForViewsHealthTest keeps both real pools checked out until the
// status census starts its first interactive query. The metrics snapshot is
// already taken when that query enters the physical queue.
func HoldReadersForViewsHealthTest(t *testing.T, store *Store) (interactive, background int, awaitCensus, release func()) {
	t.Helper()
	stopStoreBackgroundReaders(store)
	releaseInteractive := holdReaderPool(t, store.db)
	interactive = store.db.Stats().InUse
	releaseBackground := func() {}
	if store.backgroundDB != store.db {
		releaseBackground = holdReaderPool(t, store.backgroundDB)
		background = store.backgroundDB.Stats().InUse
	}
	before := store.db.Stats().WaitCount
	awaitCensus = func() {
		t.Helper()
		waitForCondition(t, "status census waiting on the occupied interactive pool", func() bool {
			return store.db.Stats().WaitCount > before
		})
	}
	release = func() {
		releaseBackground()
		releaseInteractive()
	}
	return interactive, background, awaitCensus, release
}
