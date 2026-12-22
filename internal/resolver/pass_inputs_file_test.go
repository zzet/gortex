package resolver

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// fileInputStore records what is read for the callers of a file.
type fileInputStore struct {
	*store_sqlite.Store
	imports  []string
	incoming int
}

func (s *fileInputStore) ProjectImportAdjacency(files []string) (map[string][]string, bool) {
	s.imports = append(s.imports, files...)
	return s.Store.ProjectImportAdjacency(files)
}

func (s *fileInputStore) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.incoming++
	return s.Store.GetInEdgesByNodeIDs(ids)
}

func newFileInputStore(t *testing.T, callers int) *fileInputStore {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	nodes := []*graph.Node{{ID: "r/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "r/a.go", RepoPrefix: "r"}}
	var edges []*graph.Edge
	for i := range callers {
		file := fmt.Sprintf("r/c%05d.go", i)
		nodes = append(nodes, &graph.Node{ID: file + "::C", Kind: graph.KindFunction, Name: "C", FilePath: file, RepoPrefix: "r"})
		edges = append(edges, &graph.Edge{From: file + "::C", To: "r/a.go::A", Kind: graph.EdgeCalls, FilePath: file, Line: 3})
	}
	store.AddBatch(nodes, edges)
	return &fileInputStore{Store: store}
}

func TestReadFileInputsReadsEveryCallersImports(t *testing.T) {
	store := newFileInputStore(t, 100)
	require.NoError(t, New(store).ReadFileInputs(t.Context(), "r/a.go"))
	slices.Sort(store.imports)
	require.Len(t, slices.Compact(store.imports), 100)
	require.NotZero(t, store.incoming)
}

func TestReadFileInputsIsBounded(t *testing.T) {
	store := newFileInputStore(t, graph.MaxIncomingSourceCandidateRows+500)
	require.NoError(t, New(store).ReadFileInputs(t.Context(), "r/a.go"))
	require.LessOrEqual(t, len(store.imports), graph.MaxIncomingSourceCandidateRows)
	require.Zero(t, store.incoming, "the rows past the bound were read in full")

	stopped, stop := context.WithCancel(t.Context())
	stop()
	store.imports = nil
	require.ErrorIs(t, New(store).ReadFileInputs(stopped, "r/a.go"), context.Canceled)
	require.Empty(t, store.imports)
}
