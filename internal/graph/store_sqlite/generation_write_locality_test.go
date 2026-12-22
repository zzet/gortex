package store_sqlite

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A working-tree build restates every row of the edited file in a new
// generation, beside the generations earlier saves left. The new rows must
// land next to each other in every index: a key that puts view_gen after the
// row identity interleaves them with the same rows of the other generations,
// so each row dirties its own leaf and a save writes megabytes to the log.
func TestGenerationWriteTouchesFewPagesBesideOlderGenerations(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "locality.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	const (
		symbols     = 55
		perSymbol   = 4
		generations = 40
	)
	file := "gortex/internal/graph/stub.go"
	var nodes []*graph.Node
	var edges []*graph.Edge
	for i := range symbols {
		id := fmt.Sprintf("%s::StubFunctionWithOrdinaryName%03d", file, i)
		nodes = append(nodes, &graph.Node{
			ID: id, Name: fmt.Sprintf("StubFunctionWithOrdinaryName%03d", i), Kind: graph.KindFunction,
			FilePath: file, StartLine: i * 10, EndLine: i*10 + 8, Language: "go", RepoPrefix: "gortex",
			WorkspaceID: "gortex", ProjectID: "gortex",
		})
		for j := range perSymbol {
			edges = append(edges, &graph.Edge{
				From: id, To: fmt.Sprintf("gortex/internal/graph/target%d.go::CalledFunction%03d", j, i*7+j),
				Kind: graph.EdgeCalls, FilePath: file, Line: i*10 + j,
			})
		}
	}
	var last WALWriteDelta
	for g := int64(1); g <= generations; g++ {
		before := store.WALWriteMark()
		store.AtGeneration(g).AddBatch(nodes, edges)
		last = WALWrittenBetween(before, store.WALWriteMark())
	}
	require.True(t, last.Valid)
	require.False(t, last.Reset, "the log restarted inside the measured write; its size is unknown")
	rows := int64(len(nodes) + len(edges))
	t.Logf("generation %d: %d rows, %d pages, %d bytes", generations, rows, last.Frames, last.Bytes)
	require.Less(t, last.Frames, rows,
		"one generation of a single file must not dirty a page per row")
}
