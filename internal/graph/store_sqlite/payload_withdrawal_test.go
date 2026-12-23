package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// One file, one hub. Counts of IDs and of files both understate the work.
func withdrawalFixture(t testing.TB, h *Store, fan int) (PayloadWithdrawal, []*graph.Edge) {
	t.Helper()
	var remove, keep []*graph.Edge
	for i := 1; i <= fan; i++ {
		remove = append(remove, &graph.Edge{From: payloadRemoved, To: payloadKept, Kind: graph.EdgeCalls, FilePath: payloadRemovedFile, Line: i})
		keep = append(keep, &graph.Edge{From: payloadKept, To: payloadRemoved, Kind: graph.EdgeCalls, FilePath: payloadKeptFile, Line: i})
	}
	require.NoError(t, h.AddBatchChecked([]*graph.Node{
		{ID: payloadRemoved, Kind: graph.KindFunction, Name: "Removed", RepoPrefix: payloadRepo, FilePath: payloadRemovedFile},
		{ID: payloadKept, Kind: graph.KindFunction, Name: "Kept", RepoPrefix: payloadRepo, FilePath: payloadKeptFile},
	}, append(keep, remove...)))
	require.NoError(t, h.SetFileMetas(payloadRepo, []graph.FileMetaRow{{FilePath: payloadRemovedFile, ContentHash: "removed"}, {FilePath: payloadKeptFile, ContentHash: "kept"}}))
	require.NoError(t, h.BatchUpsertSymbolFTS([]graph.SymbolFTSItem{{NodeID: payloadRemoved, Tokens: "removed"}, {NodeID: payloadKept, Tokens: "kept"}}))
	require.NoError(t, h.BulkSetCloneShingles(payloadRepo, map[string][]uint64{payloadRemoved: {1, 2}, payloadKept: {3, 4}}))
	return PayloadWithdrawal{RepoPrefix: payloadRepo, Files: []string{payloadRemovedFile}, NodeIDs: []string{payloadRemoved}, Edges: remove}, keep
}

func TestPayloadWithdrawalCommittedFrontiers(t *testing.T) {
	s := openPayloadStore(t)
	seedPayloadBase(t, s)
	seedPayloadControlPlane(t, s)
	ctx := t.Context()
	id, h, err := s.BeginPayloadGeneration(ctx, payloadRequest())
	require.NoError(t, err)
	const budget = 8
	w, keep := withdrawalFixture(t, h, 25)
	d := h.NewWithdrawalSession("graph.syntax")
	var values []graph.ConstantValueRow
	var bindings []graph.SemanticBindingType
	for i := 1; i <= 21; i++ {
		values = append(values, graph.ConstantValueRow{NodeID: fmt.Sprint(i), FilePath: payloadRemovedFile, Value: "v"})
		bindings = append(bindings, graph.SemanticBindingType{Site: graph.SemanticBindingSite{RepoPrefix: payloadRepo, FilePath: payloadRemovedFile, Line: i, Name: "x"}, TypeName: "string"})
	}
	require.NoError(t, h.BulkSetConstantValues(payloadRepo, values))
	require.NoError(t, h.ReplaceSemanticBindingTypes(payloadRepo, bindings))
	w.AddEdges = []*graph.Edge{{From: payloadKept, To: payloadAdded, Kind: graph.EdgeCalls, FilePath: payloadKeptFile, Line: 100}}
	require.ErrorIs(t, s.NewWithdrawalSession("graph.syntax").WithdrawPayload(ctx, &w), ErrCatalogInvalidValue)
	require.ErrorIs(t, s.AtGeneration(id).NewWithdrawalSession("graph.syntax").WithdrawPayload(ctx, &w), ErrCatalogInvalidValue)
	// Abort after the edge DELETE but before the node DELETE can commit.
	_, err = s.writerDB.Exec(`CREATE TRIGGER stop_withdraw BEFORE DELETE ON nodes BEGIN SELECT RAISE(ABORT,'stop withdrawal'); END`)
	require.NoError(t, err)
	before := w
	require.ErrorContains(t, d.withdrawPayloadSlice(ctx, &w, 32), "stop withdrawal")
	require.Equal(t, before, w)
	require.Zero(t, countAtGeneration(t, s, "generation_producer_completeness", id))
	require.Len(t, h.GetOutEdges(payloadRemoved), 25)
	_, err = s.writerDB.Exec(`DROP TRIGGER stop_withdraw`)
	require.NoError(t, err)

	rows := func() int {
		total := 0
		for _, table := range []string{"nodes", "edges", "files", "semantic_binding_types", "constant_values", "symbol_fts_rowid", "clone_shingles"} {
			total += countAtGeneration(t, s, table, id)
		}
		return total + countTableRows(t, s, "symbol_fts")
	}
	var peakFrames int64
	var peakHold time.Duration
	for !w.done() {
		beforeRows := rows()
		beforeMark := s.WALWriteMark()
		var a WriterAttribution
		a.BindStore(s)
		AttributeWriterWrites(&a, func() { err = d.withdrawPayloadSlice(ctx, &w, budget) })
		require.NoError(t, err)
		snapshot := a.Snapshot()
		if snapshot.Available {
			require.EqualValues(t, 1, snapshot.Holds)
			peakHold = max(peakHold, snapshot.HoldTime)
		}
		delta := WALWrittenBetween(beforeMark, s.WALWriteMark())
		require.True(t, delta.Valid)
		peakFrames = max(peakFrames, delta.Frames)
		change := beforeRows - rows()
		require.LessOrEqual(t, change, budget)
		require.True(t, change > 0 || (w.done() && change == -1), "committed no progress: %d", change)
		require.Len(t, h.GetInEdges(payloadRemoved), len(keep))
		// The public route still serves the old view at every boundary.
		route, found, err := s.Catalog().GetCheckoutRoute(ctx, payloadCheckoutID)
		require.NoError(t, err)
		require.True(t, found)
		require.Zero(t, route.DirtyGenerationID)
		require.NotNil(t, s.GetNode(payloadRemoved))
		if !w.done() {
			saved := w
			stopped, cancel := context.WithCancel(ctx)
			cancel()
			require.ErrorIs(t, d.WithdrawPayload(stopped, &w), context.Canceled)
			require.Equal(t, saved, w)
		}
	}
	t.Logf("budget=%d peak frames/commit=%d peak writer hold=%s", budget, peakFrames, peakHold)
	require.Positive(t, peakFrames)
	require.Nil(t, h.GetNode(payloadRemoved))
	require.NotNil(t, h.GetNode(payloadKept))
	require.Empty(t, h.GetOutEdges(payloadRemoved))
	require.Len(t, h.GetOutEdges(payloadKept), len(keep)+1)
	for _, table := range []string{"semantic_binding_types", "constant_values"} {
		require.Zero(t, countAtGeneration(t, s, table, id), table)
	}
	for _, table := range []string{"files", "symbol_fts_rowid", "clone_shingles"} {
		require.Equal(t, 1, countAtGeneration(t, s, table, id), table)
	}
	require.Equal(t, 4, countTableRows(t, s, "symbol_fts"))
}

func TestPayloadWithdrawalPressureAndAbandon(t *testing.T) {
	for _, fan := range []int{2, 33} {
		t.Run(fmt.Sprint(fan), func(t *testing.T) {
			s := openPayloadStore(t)
			stopStoreBackgroundReaders(s)
			seedPayloadControlPlane(t, s)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			id, h, err := s.BeginPayloadGeneration(ctx, payloadRequest())
			require.NoError(t, err)
			w, _ := withdrawalFixture(t, h, fan)
			dSession := h.NewWithdrawalSession("graph.syntax")
			_, err = s.checkpointWALOnce(ctx, "TRUNCATE")
			require.NoError(t, err)
			pin, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			require.NoError(t, err)
			defer func() { _ = pin.Rollback() }()
			var count int
			require.NoError(t, pin.QueryRowContext(ctx, `SELECT count(*) FROM edges WHERE view_gen=?`, id).Scan(&count))
			require.Equal(t, 2*fan, count)
			const ceiling = 4096
			s.walReclaim.update(func(st *WALReclaimStats) { st.CeilingBytes = ceiling })
			before := s.WALWriteMark()
			require.NoError(t, dSession.withdrawPayloadSlice(ctx, &w, 2))
			d := WALWrittenBetween(before, s.WALWriteMark())
			require.True(t, d.Valid)
			require.Greater(t, d.Bytes, int64(ceiling))
			t.Logf("first commit: %d frames, %d bytes above scaled ceiling", d.Frames, d.Bytes-ceiling)
			// A pinned reader prevents a reset. Cancellation while waiting must not
			// commit, hold either lock, or advance the frontier.
			saved := w
			blocked, stop := context.WithCancel(ctx)
			defer stop()
			done := make(chan error, 1)
			go func() { done <- dSession.withdrawPayloadSlice(blocked, &w, 4) }()
			require.Eventually(t, func() bool { return s.walReclaimRequestedAt.Load() != 0 }, time.Second, time.Millisecond)
			require.NoError(t, s.AddBatchCheckedContext(ctx, []*graph.Node{{ID: payloadKept, Kind: graph.KindFunction, Name: "foreground"}}, nil))
			stop()
			require.ErrorIs(t, <-done, context.Canceled)
			require.Equal(t, saved, w)
			require.NoError(t, pin.QueryRowContext(ctx, `SELECT count(*) FROM edges WHERE view_gen=?`, id).Scan(&count))
			require.Equal(t, 2*fan, count)
			require.NoError(t, pin.Rollback())
			_, err = s.checkpointWALOnce(ctx, "TRUNCATE")
			require.NoError(t, err)
			require.Zero(t, s.WALWriteMark().MxFrame)
			require.NoError(t, dSession.withdrawPayloadSlice(ctx, &w, 4))
			require.NoError(t, s.Catalog().FailViewGeneration(ctx, id, "cancelled", ViewGenerationBuilding))
			_, err = s.checkpointWALOnce(ctx, "TRUNCATE")
			require.NoError(t, err)
			require.ErrorIs(t, dSession.WithdrawPayload(ctx, &w), ErrPayloadGenerationSealed)
			route, ok, err := s.Catalog().GetCheckoutRoute(ctx, payloadCheckoutID)
			require.NoError(t, err)
			require.True(t, ok)
			require.Zero(t, route.DirtyGenerationID)
			require.NoError(t, s.AddBatchCheckedContext(ctx, []*graph.Node{{ID: payloadAdded, Kind: graph.KindFunction, Name: "next"}}, nil))
			require.NotNil(t, s.GetNode(payloadAdded))
		})
	}
}

func TestPayloadWithdrawalInteractiveBulkAdmission(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_CHECKPOINT_CYCLE_DEFER_MS", "100")
	s := openPayloadStore(t)
	stopStoreBackgroundReaders(s)
	ctx := t.Context()
	id, h, err := s.BeginPayloadGeneration(ctx, payloadRequest())
	require.NoError(t, err)
	opened, err := h.BeginGenerationBulkLoad(id)
	require.NoError(t, err)
	require.True(t, opened)
	defer func() { s.SetBuildLaneBusy(nil); require.NoError(t, h.EndGenerationBulkLoadFor(id)) }()
	w, keep := withdrawalFixture(t, h, 25)
	d := h.NewWithdrawalSession("graph.syntax")
	s.SetBuildLaneBusy(func() bool { return true })
	// The live mark alone is crossed. Neither the physical allocation limit
	// nor the old bulk ceiling/hard cap could refuse this slice.
	const ceiling = 1 << 30
	s.walReclaim.update(func(st *WALReclaimStats) { st.ThresholdBytes = 4096; st.CeilingBytes = ceiling })
	require.GreaterOrEqual(t, s.retirementLogBytes(), int64(4096))
	require.Less(t, walFileSize(s.dbPath+"-wal"), int64(ceiling/2))
	ticket := s.AnnounceCheckoutRefresh()
	defer ticket()
	done := make(chan error, 1)
	go func() { done <- d.withdrawPayloadSlice(WithCheckoutWithdrawalLane(ctx), &w, 8) }()
	require.Eventually(t, func() bool { return s.warmupWALWaiters.Load() > 0 && !s.buildLaneBusy() }, time.Second, time.Millisecond, "a blocked checkout must not veto its own checkpoint")
	release := s.AnnounceWrite()
	require.True(t, s.buildLaneBusy(), "a different writer still wins")
	release()
	err = <-done
	require.True(t, s.buildLaneBusy(), "the lane exception leaked beyond the wait")
	require.ErrorIs(t, err, ErrWarmupWALPressure)
	require.NoError(t, ctx.Err())
	require.Len(t, h.GetOutEdges(payloadRemoved), 25)
	require.Len(t, h.GetInEdges(payloadRemoved), len(keep))
	require.Zero(t, countAtGeneration(t, s, "generation_producer_completeness", id))
}

func TestPayloadWithdrawalSharesWaitAcrossPhases(t *testing.T) {
	s := openPayloadStore(t)
	stopStoreBackgroundReaders(s)
	ctx := t.Context()
	_, h, err := s.BeginPayloadGeneration(ctx, payloadRequest())
	require.NoError(t, err)
	w, _ := withdrawalFixture(t, h, 16)
	d := h.NewWithdrawalSession("graph.syntax")
	// Hold a real writer announcement until the caller cancels. No slice
	// may commit while it is standing down, even with no writer on the gate.
	release := s.AnnounceWrite()
	defer release()
	short, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	err = d.withdrawPayloadSlice(short, &w, 8)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, ErrWarmupWALPressure)
	require.Len(t, h.GetOutEdges(payloadRemoved), 16)
	release()
	// The checkout waiting for this publication must not block itself.
	ticket := s.AnnounceCheckoutRefresh()
	defer ticket()
	own, stop := context.WithTimeout(ctx, 150*time.Millisecond)
	defer stop()
	require.NoError(t, d.withdrawPayloadSlice(own, &w, 8))
	require.Len(t, h.GetOutEdges(payloadRemoved), 9)
	// A pinned WAL allocation can refuse a later phase even when the live
	// log is below its mark. Exhaust a short allowance and try a fresh cursor.
	s.walReclaim.update(func(st *WALReclaimStats) { st.ThresholdBytes = 1 << 30; st.CeilingBytes = 2*s.retirementLogBytes() - 1 })
	d.remaining = 10 * time.Millisecond
	err = d.WithdrawPayload(ctx, &w)
	require.ErrorIs(t, err, ErrWarmupWALPressure)
	require.Zero(t, d.remaining)
	next := PayloadWithdrawal{AddEdges: []*graph.Edge{{From: payloadKept, To: payloadAdded, Kind: graph.EdgeCalls, FilePath: payloadKeptFile}}}
	err = d.WithdrawPayload(ctx, &next)
	require.ErrorIs(t, err, ErrWarmupWALPressure)
	require.Empty(t, h.GetInEdges(payloadAdded))
	require.Zero(t, s.warmupWALWaiters.Load())
}

func TestPayloadWithdrawalResetWaitBudgetAndSynchronousRollback(t *testing.T) {
	s := openPayloadStore(t)
	seedPayloadBase(t, s)
	seedPayloadControlPlane(t, s)
	ctx := t.Context()

	var nilSession *WithdrawalSession
	nilSession.ResetWaitBudget()

	id, h, err := s.BeginPayloadGeneration(ctx, payloadRequest())
	require.NoError(t, err)
	entered, err := h.BeginGenerationBulkLoad(id)
	require.NoError(t, err)
	require.True(t, entered)
	defer func() { _ = h.EndGenerationBulkLoadFor(id) }()

	w, keep := withdrawalFixture(t, h, 10)
	w.AddNodes = []*graph.Node{{ID: payloadAdded, Kind: graph.KindFunction, Name: "Added", RepoPrefix: payloadRepo, FilePath: payloadKeptFile}}
	w.AddEdges = []*graph.Edge{{From: payloadKept, To: payloadAdded, Kind: graph.EdgeCalls, FilePath: payloadKeptFile, Line: 200}}
	origEdges := w.Edges
	origAddNodes := w.AddNodes
	origAddEdges := w.AddEdges

	d := h.NewWithdrawalSession("graph.syntax")
	require.NoError(t, d.withdrawPayloadSlice(ctx, &w, 4))
	require.True(t, d.marked)
	for i := 0; i < len(origEdges)-len(w.Edges); i++ {
		require.Nil(t, origEdges[i], "committed edge prefix %d must be cleared for GC", i)
	}
	d.remaining = 0
	d.ResetWaitBudget()
	require.Equal(t, withdrawalWaitBudget, d.remaining)
	require.True(t, d.marked, "ResetWaitBudget must preserve durable fence state")

	// Cancel inside withdrawRows AFTER BeginTx and checkManagedPayloadWriteTx
	// succeed, while a DELETE statement is executing on the pinned bulkConn:
	// rollback must finish synchronously under writeMu leaving rows intact
	// before bulkConn is reused.
	edgesBeforeCancel := len(h.GetOutEdges(payloadKept))
	beforeTx := writeTransactionsBegun.Load()
	cancelBase, cancel := context.WithCancel(ctx)
	defer cancel()
	midTxCtx := &cancelAfterTxBegunCtx{Context: cancelBase, after: beforeTx, cancel: cancel}
	// skip=2 skips bulk_load.go:327 and checkManagedPayloadWriteTx so cancel
	// lands inside withdrawRows's SQL DELETE execution on bulkConn.
	midTxCtx.skip.Store(2)
	saved := w
	require.ErrorIs(t, d.withdrawRows(midTxCtx, &saved, 8), context.Canceled)
	require.Greater(t, writeTransactionsBegun.Load(), beforeTx, "withdrawRows must have started a transaction on bulkConn before rolling back")
	require.Equal(t, edgesBeforeCancel, len(h.GetOutEdges(payloadKept)), "synchronous rollback must leave canceled DELETE slice uncommitted")

	// Immediately run another slice on the same pinned bulkConn: if rollback
	// had been asynchronous or left a dangling transaction on bulkConn, SQLite
	// would fail with "cannot start a transaction within a transaction".
	require.NoError(t, d.WithdrawPayload(ctx, &w))
	require.Nil(t, origAddNodes[0], "committed AddNodes prefix must be cleared for GC")
	require.Nil(t, origAddEdges[0], "committed AddEdges prefix must be cleared for GC")
	require.Nil(t, h.GetNode(payloadRemoved))
	require.NotNil(t, h.GetNode(payloadAdded))
	require.Len(t, h.GetOutEdges(payloadKept), len(keep)+1)
	require.Equal(t, 1, countAtGeneration(t, s, "generation_producer_completeness", id))
}

// cancelAfterTxBegunCtx cancels its underlying context once a write transaction
// has begun (after optional skip checks), exercising synchronous rollback inside
// withdrawRows under writeMu.
type cancelAfterTxBegunCtx struct {
	context.Context
	after  int64
	skip   atomic.Int32
	cancel context.CancelFunc
}

func (c *cancelAfterTxBegunCtx) Err() error {
	if writeTransactionsBegun.Load() > c.after {
		if c.skip.Add(-1) < 0 {
			c.cancel()
		}
	}
	return c.Context.Err()
}

// BenchmarkPayloadWithdrawal times the ready-to-publish tail over the same
// already indexed snapshot. The reference does the former incident deletion,
// exact cleanup and restore. Neither run times fixture creation or seeding.
func BenchmarkPayloadWithdrawal(b *testing.B) {
	for _, fan := range []int{4, 1536} {
		for _, sliced := range []bool{false, true} {
			b.Run(fmt.Sprintf("fan=%d/sliced=%t", fan, sliced), func(b *testing.B) {
				s, req := payloadLifecycleRaceStore(b, "withdraw")
				stopStoreBackgroundReaders(s)
				b.ReportAllocs()
				var commits, walBytes, peakFrames int64
				var peakHold time.Duration
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					req.LayerID = fmt.Sprint("layer-", i)
					id, h, err := s.BeginPayloadGeneration(b.Context(), req)
					require.NoError(b, err)
					w, keep := withdrawalFixture(b, h, fan)
					d := h.NewWithdrawalSession("graph.syntax")
					require.NoError(b, h.SetFileMasks([]FileMask{{RepoPrefix: payloadRepo, FilePath: payloadRemovedFile, Mode: OwnershipContext}, {RepoPrefix: payloadRepo, FilePath: payloadKeptFile, Mode: OwnershipReplace}}))

					_, err = s.checkpointWALOnce(b.Context(), "TRUNCATE")
					require.NoError(b, err)
					start := writeTransactionsBegun.Load()
					measure := func(fn func()) {
						var a WriterAttribution
						a.BindStore(s)
						before := s.WALWriteMark()
						AttributeWriterWrites(&a, fn)
						d := WALWrittenBetween(before, s.WALWriteMark())
						require.True(b, d.Valid)
						walBytes += d.Bytes
						peakFrames = max(peakFrames, d.Frames)
						if snap := a.Snapshot(); snap.Available {
							peakHold = max(peakHold, snap.HoldTime)
						}
					}
					b.StartTimer()
					if sliced {
						for !w.done() {
							measure(func() { err = d.withdrawPayloadSlice(b.Context(), &w, withdrawalBudget) })
							require.NoError(b, err)
						}
					} else {
						measure(func() { h.EvictFiles(w.Files) })
						measure(func() { h.RemoveEdgesExact(w.Edges) })
						measure(func() { h.AddBatch(nil, keep) })
						measure(func() { require.NoError(b, h.DeleteFileMetasByFiles(payloadRepo, w.Files)) })
						measure(func() { require.NoError(b, h.DeleteConstantValuesByFiles(payloadRepo, w.Files)) })
						measure(func() { require.NoError(b, h.DeleteSemanticBindingTypesByFiles(payloadRepo, w.Files)) })
						measure(func() { require.NoError(b, h.BatchDeleteSymbolFTS(w.NodeIDs)) })
						measure(func() { require.NoError(b, h.DeleteCloneShingles(w.NodeIDs)) })
					}
					commits += int64(writeTransactionsBegun.Load() - start)
					require.NoError(b, h.SetProducerState(ProducerCompleteness{Producer: "graph.syntax", State: ProducerStateComplete}))
					require.NoError(b, s.PublishPayloadGeneration(b.Context(), id, 1))
					b.StopTimer()
					require.Len(b, h.GetInEdges(payloadRemoved), fan)
					require.Nil(b, h.GetNode(payloadRemoved))
				}
				b.ReportMetric(float64(commits)/float64(b.N), "withdraw-tx/op")
				b.ReportMetric(float64(walBytes)/float64(b.N), "withdraw-WAL-B/op")
				b.ReportMetric(float64(peakFrames), "peak-frames/tx")
				if peakHold > 0 {
					b.ReportMetric(float64(peakHold.Microseconds()), "peak-hold-us")
				}
			})
		}
	}
}
