package store_sqlite

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A kept incoming edge keeps its physical row through the fenced eviction and
// the re-add of its target; every other edge into the evicted file goes.
func TestEvictFilesWithNodeIDsAndFence_KeepsCarriedEdgeRows(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "keep.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	nodes := []*graph.Node{
		{ID: "a.ts", Kind: graph.KindFile, Name: "a.ts", FilePath: "a.ts", Language: "typescript"},
		{ID: "a.ts::A", Kind: graph.KindFunction, Name: "A", FilePath: "a.ts", Language: "typescript"},
		{ID: "b.ts", Kind: graph.KindFile, Name: "b.ts", FilePath: "b.ts", Language: "typescript"},
		{ID: "b.ts::B", Kind: graph.KindFunction, Name: "B", FilePath: "b.ts", Language: "typescript"},
	}
	kept := &graph.Edge{From: "a.ts", To: "b.ts::B", Kind: graph.EdgeImports, FilePath: "a.ts", Line: 1,
		Meta: map[string]any{graph.JSImportSourceMeta: "./b#B"}}
	dropped := &graph.Edge{From: "a.ts::A", To: "b.ts::B", Kind: graph.EdgeCalls, FilePath: "a.ts", Line: 2}
	own := &graph.Edge{From: "b.ts", To: "b.ts::B", Kind: graph.EdgeDefines, FilePath: "b.ts", Line: 1}
	s.AddBatch(nodes, []*graph.Edge{kept, dropped, own})

	rowID := func() int64 {
		t.Helper()
		var id int64
		require.NoError(t, s.db.QueryRow(`SELECT id FROM edges WHERE from_id=? AND to_id=? AND kind=? AND view_gen=?`,
			kept.From, kept.To, string(kept.Kind), s.viewGen).Scan(&id))
		return id
	}
	before := rowID()
	require.NoError(t, s.SetTSAliasDigest("", "d1"))

	_, edgesRemoved, err := s.EvictFilesWithNodeIDsAndFence([]string{"b.ts"}, nil, "", []*graph.Edge{kept})
	require.NoError(t, err)
	require.Equal(t, 2, edgesRemoved, "the call and b.ts's own edge go; the kept import stays")
	digest, err := s.TSAliasDigest("")
	require.NoError(t, err)
	require.Empty(t, digest, "keeping edges does not skip the fence")
	require.Equal(t, before, rowID(), "the kept edge survives the eviction")
	require.Nil(t, s.GetNode("b.ts::B"))

	// The caller re-adds the target with the carried edge, as
	// commitStructuralIncrementalBatch does: the edge is already present.
	s.AddBatch(nodes[2:], []*graph.Edge{kept, own})
	require.Equal(t, before, rowID(), "re-stating a kept edge does not rewrite it")
	var imports int
	for _, e := range s.GetInEdges("b.ts::B") {
		if e.Kind == graph.EdgeImports {
			imports++
		}
		require.NotEqual(t, graph.EdgeCalls, e.Kind, "an edge that was not kept stays evicted")
	}
	require.Equal(t, 1, imports)
}
