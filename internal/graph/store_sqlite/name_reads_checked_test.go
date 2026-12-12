package store_sqlite

import (
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// The checked repository name read answers what the public one answers,
// without the excluded kinds, and returns the failures the public one turns
// into misses (a closed store) or a panic (an undecodable row).
func TestFindNodesByNamesInRepoLanguagesContext(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.AddBatch([]*graph.Node{
		{ID: "mono/a.go::Shared", Kind: graph.KindFunction, Name: "Shared", RepoPrefix: "mono", Language: "go", FilePath: "mono/a.go"},
		{ID: "mono/a.go::Run#param:Shared", Kind: graph.KindParam, Name: "Shared", RepoPrefix: "mono", Language: "go", FilePath: "mono/a.go"},
		{ID: "mono/b.py::Shared", Kind: graph.KindFunction, Name: "Shared", RepoPrefix: "mono", Language: "python", FilePath: "mono/b.py"},
		{ID: "other/c.go::Shared", Kind: graph.KindFunction, Name: "Shared", RepoPrefix: "other", Language: "go", FilePath: "other/c.go"},
		{ID: "mono/a.go::Lone", Kind: graph.KindFunction, Name: "Lone", RepoPrefix: "mono", Language: "go", FilePath: "mono/a.go"},
	}, nil)
	names := []string{"Shared", "Lone", "Missing", "Shared", ""}
	for _, languages := range [][]string{nil, {"go"}, {"", "go", "go"}, {"python"}} {
		got, err := store.FindNodesByNamesInRepoLanguagesContext(t.Context(), names, "mono", languages, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := store.FindNodesByNamesInRepoLanguages(names, "mono", languages)
		for _, name := range []string{"Shared", "Lone", "Missing"} {
			assertNodeIDs(t, got[name], nodeIDsOf(want[name]))
		}
	}
	got, err := store.FindNodesByNamesInRepoLanguagesContext(t.Context(), names, "mono", []string{"go"}, []graph.NodeKind{graph.KindParam})
	if err != nil {
		t.Fatal(err)
	}
	assertNodeIDs(t, got["Shared"], []string{"mono/a.go::Shared"})

	if _, err := store.writerDB.Exec(`UPDATE nodes SET meta = ? WHERE id = ?`, []byte("{"), "mono/a.go::Lone"); err != nil {
		t.Fatal(err)
	}
	if got, err := store.FindNodesByNamesInRepoLanguagesContext(t.Context(), []string{"Lone"}, "mono", []string{"go"}, nil); err == nil {
		t.Fatalf("an undecodable row returned %v and no error", got)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, languages := range [][]string{nil, {"go"}} {
		if got, err := store.FindNodesByNamesInRepoLanguagesContext(t.Context(), []string{"Shared"}, "mono", languages, nil); err == nil {
			t.Fatalf("languages %v: a read of a closed store returned %v and no error", languages, got)
		}
	}
	if got, err := store.FindNodesByNamesContext(t.Context(), []string{"Shared"}); err == nil {
		t.Fatalf("a batched name read of a closed store returned %v and no error", got)
	}
}

func nodeIDsOf(nodes []*graph.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.ID)
	}
	return out
}
