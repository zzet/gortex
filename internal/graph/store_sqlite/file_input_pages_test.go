package store_sqlite

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Each read must seek its index: a scan would cost more than the page reads it
// saves, and a renamed index would stop the reads without a word.
func TestFileInputPageReadsSeek(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	s.AddBatch([]*graph.Node{
		{ID: "a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "a.go", Language: "go"},
		{ID: "b.go::B", Kind: graph.KindFunction, Name: "B", FilePath: "b.go", Language: "go"},
	}, []*graph.Edge{
		{From: "a.go::A", To: "b.go::B", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 2},
		{From: "b.go::B", To: "a.go::A", Kind: graph.EdgeCalls, FilePath: "b.go", Line: 2},
	})
	require.NoError(t, s.BatchUpsertSymbolFTS([]graph.SymbolFTSItem{{NodeID: "a.go::A", Tokens: "a"}}))
	for _, query := range fileInputPageReads {
		var found int
		require.NoError(t, s.db.QueryRow(query, "a.go", s.viewGen, 10).Scan(&found), query)
		require.Equal(t, 1, found, query)
		rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, "a.go", s.viewGen, 10)
		require.NoError(t, err)
		for rows.Next() {
			var id, parent, unused int
			var step string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &step))
			if strings.Contains(step, " hit") {
				require.Contains(t, step, "SEARCH hit USING COVERING INDEX", query)
			}
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
	}
	require.NoError(t, s.ReadFileInputPages(t.Context(), "a.go", 10))
	stopped, stop := context.WithCancel(t.Context())
	stop()
	require.ErrorIs(t, s.ReadFileInputPages(stopped, "a.go", 10), context.Canceled)
}
