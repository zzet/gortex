//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const dataflowPassMessage = "dataflow: whole-graph pass complete"

func seedDataflowPassGraph(store *store_sqlite.Store) {
	const (
		caller = "repo/caller.go::Caller"
		callee = "repo/callee.go::Target"
		param  = "repo/callee.go::Target#param:0"
		file   = "repo/caller.go"
	)
	store.AddBatch([]*graph.Node{
		{ID: caller, Kind: graph.KindFunction, FilePath: file},
		{ID: callee, Kind: graph.KindFunction, FilePath: "repo/callee.go"},
		{ID: param, Kind: graph.KindParam, FilePath: "repo/callee.go", Meta: map[string]any{"position": 0}},
	}, []*graph.Edge{
		{From: param, To: callee, Kind: graph.EdgeParamOf},
		{From: caller, To: callee, Kind: graph.EdgeCalls, FilePath: file, Line: 11},
		{From: "repo/caller.go::value", To: callee, Kind: graph.EdgeArgOf, FilePath: file, Line: 11, Meta: map[string]any{"arg_position": 0}},
		{From: caller, To: "repo/caller.go::result", Kind: graph.EdgeReturnsTo, FilePath: file, Line: 11, Meta: map[string]any{
			"returns_to_call": true, "call_line": 11, "callee_target": "Target",
		}},
	})
}

func requireDataflowPassCounters(t *testing.T, fields map[string]any) {
	t.Helper()
	for _, key := range []string{"bytes_written", "wal_bytes", "rows", "txns"} {
		require.Contains(t, fields, key)
		require.IsType(t, int64(0), fields[key], key)
		require.GreaterOrEqual(t, fields[key].(int64), int64(0), key)
	}
	require.GreaterOrEqual(t, fields["bytes_written"].(int64), fields["wal_bytes"].(int64), "bytes_written includes the log bytes")
	require.Contains(t, fields, "elapsed")
}

func TestDataflowPassLogOncePerPassWithWriteCounters(t *testing.T) {
	idx, store := newSQLiteIndexer(t)
	seedDataflowPassGraph(store)
	core, logs := observer.New(zap.InfoLevel)
	idx.logger = zap.New(core)

	idx.materializeDataflowParams()
	passes := logs.FilterMessage(dataflowPassMessage).All()
	require.Len(t, passes, 1, "one line per whole-graph pass")
	first := passes[0].ContextMap()
	requireDataflowPassCounters(t, first)
	require.Equal(t, int64(2), first["edges"])
	require.Equal(t, int64(2), first["rewritten"])
	require.Positive(t, first["txns"].(int64), "the rewrite commits at least one write transaction")
	if store_sqlite.WriteMark().Available {
		require.Positive(t, first["bytes_written"].(int64), "the committed rewrite writes pages")
	}

	// A replay rewrites nothing and still reports its pass.
	idx.materializeDataflowParams()
	passes = logs.FilterMessage(dataflowPassMessage).All()
	require.Len(t, passes, 2)
	second := passes[1].ContextMap()
	requireDataflowPassCounters(t, second)
	require.Equal(t, int64(0), second["rewritten"])
}

func TestDataflowPassLogUsesInstalledLoggerWithoutCallerLogger(t *testing.T) {
	_, store := newSQLiteIndexer(t)
	seedDataflowPassGraph(store)
	core, logs := observer.New(zap.InfoLevel)
	SetDataflowLogger(zap.New(core))
	t.Cleanup(func() { SetDataflowLogger(nil) })

	materializeDataflowParamsInGraph(store)
	var mine []map[string]any
	for _, entry := range logs.FilterMessage(dataflowPassMessage).All() {
		// The logger is process-wide; keep this store's pass only.
		if fields := entry.ContextMap(); fields["edges"] == int64(2) && fields["rewritten"] == int64(2) {
			mine = append(mine, fields)
		}
	}
	require.Len(t, mine, 1)
	requireDataflowPassCounters(t, mine[0])

	SetDataflowLogger(nil)
	before := logs.Len()
	materializeDataflowParamsInGraph(store)
	require.Equal(t, before, logs.Len(), "nil restores the no-op logger")
}
