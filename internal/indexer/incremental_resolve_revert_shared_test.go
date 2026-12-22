package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// newSqliteGraph opens a temp-file sqlite-backed graph store for a test.
// A disk file (not :memory:) is required because the store pools
// connections and an in-memory sqlite DB is per-connection.
func newSqliteGraph(t *testing.T) graph.Store {
	t.Helper()
	st, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// incomingCallEdges returns the EdgeCalls edges currently bound INTO node id
// (its resolved callers).
func incomingCallEdges(t *testing.T, g graph.Store, id string) []*graph.Edge {
	t.Helper()
	var out []*graph.Edge
	for _, e := range g.GetInEdges(id) {
		if e != nil && e.Kind == graph.EdgeCalls {
			out = append(out, e)
		}
	}
	return out
}

// stampLSP marks an edge compiler-grade and persists it (the tier the
// track-time semantic-enrichment pass mints once).
func stampLSP(t *testing.T, g graph.Store, e *graph.Edge) {
	t.Helper()
	g.SetEdgeProvenance(e, graph.OriginLSPResolved)
	e.Tier = graph.ResolvedBy(graph.OriginLSPResolved)
	e.Confidence = 1.0
	g.ReindexEdges([]graph.EdgeReindex{{Edge: e, OldTo: e.To}})
}
