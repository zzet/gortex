package resolver

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Each sample advances by one unit: 100 main-database bytes by the writer,
// 10 log bytes by another connection, one node row and one transaction. The
// pass line must report the delta between its two samples in those units.
func TestResolverPassBytesOnPassComplete(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "pkg/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "pkg/a.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "pkg/b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "pkg/b.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "pkg/a.go::Foo", Kind: graph.KindFunction, Name: "Foo", FilePath: "pkg/a.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "pkg/b.go::Bar", Kind: graph.KindFunction, Name: "Bar", FilePath: "pkg/b.go", Language: "go"})
	g.AddEdge(&graph.Edge{From: "pkg/a.go::Foo", To: "unresolved::Bar", Kind: graph.EdgeCalls, FilePath: "pkg/a.go", Line: 5})

	var calls atomic.Int64
	sample := func() store_sqlite.VFSIOMark {
		k := calls.Add(1)
		m := store_sqlite.VFSIOMark{Available: true, Transactions: k, Rows: store_sqlite.RowWriteCounts{Nodes: k}}
		m.WriteBytes[1][1] = 100 * k // main database, writer connection
		m.WriteBytes[2][0] = 10 * k  // log, another connection
		return m
	}
	core, logs := observer.New(zap.InfoLevel)
	r := New(g)
	r.SetLogger(zap.New(core))
	r.SetWriteCounterSource(sample)

	stats := r.ResolveAll()
	require.Equal(t, 1, stats.Resolved)

	passes := logs.FilterMessage("resolver: pass complete").All()
	require.Len(t, passes, 1)
	fields := passes[0].ContextMap()
	for _, key := range []string{"bytes_written", "wal_bytes", "rows", "txns"} {
		require.Contains(t, fields, key)
		require.IsType(t, int64(0), fields[key], key)
	}
	units := fields["txns"].(int64)
	require.Positive(t, units, "the pass samples its source at start and at the line")
	require.Equal(t, units, fields["rows"])
	require.Equal(t, 10*units, fields["wal_bytes"])
	require.Equal(t, 110*units, fields["bytes_written"], "main-database plus log bytes")
}
