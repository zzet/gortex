package store_sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// stopStoreBackgroundReaders isolates pool-wide ownership assertions from the
// checkpoint and maintenance workers. Both stop methods join their worker.
func stopStoreBackgroundReaders(s *Store) {
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
}

func TestBackgroundScanDoesNotBlockInteractiveRead(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_READ_GATE", "on")
	t.Setenv("GORTEX_SQLITE_CLOSE_CHECKPOINT", "skip")
	s, err := Open(filepath.Join(t.TempDir(), "readers.sqlite"))
	require.NoError(t, err)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = s.Close()
		}
	})
	stopStoreBackgroundReaders(s)
	s.maintenanceSched.Lock()
	maintenanceDone := s.maintenanceDone
	s.maintenanceSched.Unlock()
	if maintenanceDone != nil {
		select {
		case <-maintenanceDone:
		default:
			t.Fatal("maintenance must release the pools before the census")
		}
	}
	const id = "repo/file.go::sentinel"
	require.NoError(t, s.AddBatchChecked([]*graph.Node{{
		ID: id, Name: "sentinel", Kind: graph.KindFunction, FilePath: "repo/file.go", RepoPrefix: "repo",
	}}, nil))

	interactive, background := s.db, s.backgroundDB

	t.Run("full background", func(t *testing.T) {
		release := holdReaderPool(t, background)
		defer release()
		before := interactive.Stats().WaitCount
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		type result struct {
			rows map[string]graph.NodeKindRow
			err  error
		}
		done := make(chan result, 1)
		go func() {
			rows, err := s.GetNodeKindsByIDsContext(ctx, []string{id})
			done <- result{rows: rows, err: err}
		}()
		waitForCondition(t, "interactive result or observed pool queue", func() bool {
			return len(done) != 0 || interactive.Stats().WaitCount > before
		})
		if interactive.Stats().WaitCount != before {
			cancel()
			<-done
			t.Fatal("interactive read queued behind the held background readers")
		}
		got := <-done
		require.NoError(t, got.err)
		require.Equal(t, graph.KindFunction, got.rows[id].Kind)
		require.Equal(t, background.Stats().MaxOpenConnections, background.Stats().InUse)
	})

	t.Run("bound reads select the background pool of the same generation", func(t *testing.T) {
		const generation = 1
		const derivedID = "repo/derived.go::sentinel"
		require.NoError(t, s.AtGeneration(generation).AddBatchChecked([]*graph.Node{{
			ID: derivedID, Name: "derived", Kind: graph.KindFunction, FilePath: "repo/derived.go", RepoPrefix: "repo",
		}}, nil))

		for _, name := range []string{"plain", "observed"} {
			t.Run(name, func(t *testing.T) {
				release := holdReaderPool(t, background)
				defer release()
				before := background.Stats().WaitCount
				waitMark := s.ReaderWaitMark()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				if name == "observed" {
					ctx = graph.WithNodeKindReadObserver(ctx, func(graph.NodeKindReadTiming) {})
				}
				marked := graph.WithBackgroundReadPool(ctx)
				bound := graph.BindReadContext(s, marked).(*Store).AtGeneration(generation)
				require.Same(t, marked, bound.readContext())
				require.Same(t, background, bound.AtGeneration(baseViewGeneration).readPool())

				type result struct {
					rows map[string]graph.NodeKindRow
					err  error
				}
				done := make(chan result, 1)
				go func() {
					rows, err := bound.GetNodeKindsByIDsContext(ctx, []string{id, derivedID})
					done <- result{rows: rows, err: err}
				}()
				waitForCondition(t, "bound result or observed background pool queue", func() bool {
					return len(done) != 0 || background.Stats().WaitCount > before
				})
				require.Equal(t, before+1, background.Stats().WaitCount)
				require.Equal(t, waitMark.PoolWaits+1, s.ReaderWaitMark().PoolWaits)
				release()
				got := <-done
				require.NoError(t, got.err)
				require.NotContains(t, got.rows, id)
				require.Equal(t, graph.KindFunction, got.rows[derivedID].Kind)
				require.NoError(t, bound.Close())
			})
		}
	})

	t.Run("shared WAL gate and owned teardown", func(t *testing.T) {
		require.NotSame(t, interactive, background, "the reader classes need distinct owned pools")
		require.Equal(t, min(8, runtime.NumCPU()), interactive.Stats().MaxOpenConnections)
		require.Equal(t, 2, background.Stats().MaxOpenConnections)
		require.NotSame(t, interactive, s.catalogDB)
		require.NotSame(t, background, s.catalogDB)
		pools := []*sql.DB{interactive, background, s.catalogDB}
		for _, pool := range pools {
			holdReaderPool(t, pool)()
			require.Equal(t, pool.Stats().MaxOpenConnections, pool.Stats().Idle)
		}

		reopen, inFlight, err := s.readGate.quiesce(t.Context(), time.Now().Add(time.Second))
		require.NoError(t, err)
		defer reopen()
		require.Zero(t, inFlight)
		for _, pool := range pools {
			waits := s.readGate.waits.Load()
			ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
			var count int
			err := pool.QueryRowContext(ctx, "SELECT count(*) FROM nodes").Scan(&count)
			cancel()
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, waits+1, s.readGate.waits.Load(), "the physical query must wait at the shared gate")
			require.Zero(t, s.readGate.activeCount())
		}
		reopen()
		before := make([]sql.DBStats, len(pools))
		for i, pool := range pools {
			before[i] = pool.Stats()
		}
		s.recycleStatsReadPools()
		for i, pool := range pools {
			stats := pool.Stats()
			require.Zero(t, stats.Idle)
			require.Equal(t, before[i].MaxIdleClosed+int64(before[i].Idle), stats.MaxIdleClosed)
			holdReaderPool(t, pool)()
			require.Equal(t, stats.MaxOpenConnections, pool.Stats().Idle, "recycle restores the warm idle limit")
		}

		require.NoError(t, s.AtGeneration(1).Close())
		for _, pool := range pools {
			require.NoError(t, pool.PingContext(t.Context()))
		}
		closeErr := s.Close()
		closed = true
		require.NoError(t, closeErr)
		for _, pool := range append(pools, s.writerDB) {
			require.Error(t, pool.PingContext(t.Context()))
		}
	})
}

func holdReaderPool(t *testing.T, pool *sql.DB) func() {
	t.Helper()
	maxOpen := pool.Stats().MaxOpenConnections
	require.Positive(t, maxOpen)
	conns := make([]*sql.Conn, 0, maxOpen)
	release := func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
		conns = nil
	}
	t.Cleanup(release)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range maxOpen {
		conn, err := pool.Conn(ctx)
		require.NoError(t, err)
		conns = append(conns, conn)
		var count int
		require.NoError(t, conn.QueryRowContext(ctx, "SELECT count(*) FROM nodes").Scan(&count))
		require.Positive(t, count)
	}
	require.Equal(t, maxOpen, pool.Stats().InUse)
	return release
}
