package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func openWarmupCounterStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func addWarmupCounterNode(store *store_sqlite.Store, id string) {
	store.AddBatch([]*graph.Node{{ID: id, Name: id, Kind: graph.KindFunction, FilePath: "repo/a.go"}}, nil)
}

// requireWarmupWriteCounters checks the four counters on one step line. The
// counters are process-wide, so other writers may only add to them.
func requireWarmupWriteCounters(t *testing.T, fields map[string]any) {
	t.Helper()
	for _, key := range []string{"bytes_written", "wal_bytes", "rows", "txns"} {
		require.Contains(t, fields, key)
		require.IsType(t, int64(0), fields[key], key)
	}
	require.GreaterOrEqual(t, fields["rows"].(int64), int64(1), "the step wrote one node row")
	require.GreaterOrEqual(t, fields["txns"].(int64), int64(1), "the step began a write transaction")
	require.GreaterOrEqual(t, fields["wal_bytes"].(int64), int64(0))
	require.GreaterOrEqual(t, fields["bytes_written"].(int64), fields["wal_bytes"].(int64), "bytes_written includes the log bytes")
	if store_sqlite.WriteMark().Available {
		require.Positive(t, fields["bytes_written"].(int64), "the committed write reached the files")
	}
}

func TestWarmupStepCompleteCarriesWriteCounters(t *testing.T) {
	store := openWarmupCounterStore(t)
	core, logs := observer.New(zap.InfoLevel)

	finish := startWarmupStep(zap.New(core), "probe", zap.Int("repos", 1))
	addWarmupCounterNode(store, "repo/a.go::Probe")
	finish(zap.Int("written", 1))

	starts := logs.FilterMessage("daemon: warmup step start").All()
	require.Len(t, starts, 1)
	require.NotContains(t, starts[0].ContextMap(), "bytes_written", "counters belong on the complete line")
	done := logs.FilterMessage("daemon: warmup step complete").All()
	require.Len(t, done, 1)
	fields := done[0].ContextMap()
	require.Equal(t, "probe", fields["step"])
	require.Equal(t, int64(1), fields["written"], "result fields are kept")
	requireWarmupWriteCounters(t, fields)
}

func TestWarmupStepResolveTimerSplitsWriteCounters(t *testing.T) {
	store := openWarmupCounterStore(t)
	core, logs := observer.New(zap.InfoLevel)

	timer := newWarmupResolveTimer(zap.New(core))
	addWarmupCounterNode(store, "repo/a.go::Compute")
	timer.ready(nil)()
	addWarmupCounterNode(store, "repo/a.go::Tail")
	timer.finish(nil)

	done := logs.FilterMessage("daemon: warmup step complete").All()
	require.Len(t, done, 2)
	require.Equal(t, "resolve_compute", done[0].ContextMap()["step"])
	requireWarmupWriteCounters(t, done[0].ContextMap())
	require.Equal(t, "resolve_tail", done[1].ContextMap()["step"])
	requireWarmupWriteCounters(t, done[1].ContextMap())
}

func TestWarmupStepResolveTimerWithoutCallbackCarriesWriteCounters(t *testing.T) {
	store := openWarmupCounterStore(t)
	core, logs := observer.New(zap.InfoLevel)

	timer := newWarmupResolveTimer(zap.New(core))
	addWarmupCounterNode(store, "repo/a.go::NoCallback")
	timer.finish(nil)

	done := logs.FilterMessage("daemon: warmup step complete").All()
	require.Len(t, done, 1)
	fields := done[0].ContextMap()
	require.Equal(t, "resolve_compute", fields["step"])
	require.Equal(t, false, fields["queryable_callback"])
	requireWarmupWriteCounters(t, fields)
}
