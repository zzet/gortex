package mcp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// newContractCoreEditingStore holds one edited file whose function is wired
// to visible neighbours and to edges the contract-core filter hides: a
// contract endpoint (calls in both directions, imported by the file) and a
// spring.Bean injection call.
func newContractCoreEditingStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "editing.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	node := func(id, name string, kind graph.NodeKind, path string) *graph.Node {
		return &graph.Node{ID: id, Name: name, Kind: kind, FilePath: path, RepoPrefix: "repo", Language: "go", StartLine: 1}
	}
	store.AddBatch([]*graph.Node{
		node("repo/a.go", "a.go", graph.KindFile, "repo/a.go"),
		node("repo/a.go::F", "F", graph.KindFunction, "repo/a.go"),
		node("repo/b.go::G", "G", graph.KindFunction, "repo/b.go"),
		node("repo/e.go::K", "K", graph.KindFunction, "repo/e.go"),
		node("repo/z.go", "z.go", graph.KindFile, "repo/z.go"),
		node("repo/api.yaml::C", "C", graph.KindContract, "repo/api.yaml"),
		node("repo/d.go::H", "H", graph.KindFunction, "repo/d.go"),
	}, []*graph.Edge{
		{From: "repo/b.go::G", To: "repo/a.go::F", Kind: graph.EdgeCalls},
		{From: "repo/a.go::F", To: "repo/e.go::K", Kind: graph.EdgeCalls},
		{From: "repo/a.go", To: "repo/z.go", Kind: graph.EdgeImports},
		{From: "repo/api.yaml::C", To: "repo/a.go::F", Kind: graph.EdgeCalls},
		{From: "repo/a.go::F", To: "repo/api.yaml::C", Kind: graph.EdgeCalls},
		{From: "repo/a.go", To: "repo/api.yaml::C", Kind: graph.EdgeImports},
		{From: "repo/d.go::H", To: "repo/a.go::F", Kind: graph.EdgeCalls, Meta: map[string]any{"via": "spring.Bean"}},
	})
	return store
}

func editingContextIDs(res *graph.FileEditingContextResult) (calledBy, calls, imports []string) {
	for _, n := range res.CalledBy {
		calledBy = append(calledBy, n.ID)
	}
	for _, n := range res.Calls {
		calls = append(calls, n.ID)
	}
	for _, e := range res.Imports {
		imports = append(imports, e.To)
	}
	return calledBy, calls, imports
}
