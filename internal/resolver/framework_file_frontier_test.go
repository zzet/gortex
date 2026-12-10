package resolver

import (
	"fmt"
	"iter"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// frameworkFileFrontierNodes reads a changed-file frontier through the file
// index; it must yield the rows, in the order, the SQLite scoped projections
// yield for the same repositories, files and kinds.
func TestFrameworkFileFrontierNodesMatchTheScopedProjections(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "frontier.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var nodes []*graph.Node
	kinds := []graph.NodeKind{graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindField}
	for i := 0; i < 90; i++ {
		repo := []string{"a", "b", ""}[i%3]
		file := fmt.Sprintf("%s/f%d.go", repo, i%7)
		nodes = append(nodes, &graph.Node{
			ID: fmt.Sprintf("%s::n%02d", file, i), Kind: kinds[i%len(kinds)], Name: fmt.Sprintf("n%d", i%11),
			FilePath: file, RepoPrefix: repo, Language: "go", Meta: map[string]any{"i": i},
		})
	}
	store.AddBatch(nodes, nil)
	ids := func(seq func(func(*graph.Node) bool)) []string {
		var out []string
		for node := range seq {
			out = append(out, fmt.Sprintf("%s|%s|%s|%v", node.ID, node.Kind, node.RepoPrefix, node.Meta["i"]))
		}
		return out
	}
	cases := []struct {
		repos, files []string
		kinds        []graph.NodeKind
	}{
		{[]string{"a"}, []string{"a/f0.go", "a/f3.go"}, []graph.NodeKind{graph.KindMethod}},
		{[]string{"a", "b"}, []string{"a/f0.go", "b/f1.go", "b/f4.go", "missing.go"}, []graph.NodeKind{graph.KindField, graph.KindFunction}},
		{nil, []string{"b/f1.go", "/f2.go"}, []graph.NodeKind{graph.KindType}},
		{[]string{""}, []string{"/f2.go", "/f5.go"}, []graph.NodeKind{graph.KindFunction}},
		{[]string{"b"}, []string{"a/f0.go"}, []graph.NodeKind{graph.KindMethod}},
		{[]string{"a"}, []string{"a/f0.go", "a/f3.go"}, []graph.NodeKind{graph.KindMethod, graph.KindFunction, graph.KindMethod, ""}},
	}
	// A generation-pinned handle serves the same rows for the same query.
	pinned := store.AtGeneration(1)
	pinned.AddBatch(nodes, nil)
	for _, g := range []graph.Store{store, pinned} {
		checkFrontierMatchesProjections(t, g, cases, ids)
	}
}

func checkFrontierMatchesProjections(t *testing.T, store graph.Store, cases []struct {
	repos, files []string
	kinds        []graph.NodeKind
}, ids func(func(func(*graph.Node) bool)) []string) {
	t.Helper()
	for i, tc := range cases {
		want := ids(graph.NodesInScopeSeq(store, tc.repos, tc.files, tc.kinds...))
		got := ids(frameworkFileFrontierNodes(store, tc.repos, tc.files, tc.kinds...))
		if fmt.Sprint(want) != fmt.Sprint(got) {
			t.Fatalf("case %d kinds: projection %v, file read %v", i, want, got)
		}
		wantLight := ids(graph.NodesLightInScopeSeq(store, tc.repos, tc.files))
		gotLight := ids(frameworkFileFrontierNodes(store, tc.repos, tc.files))
		// The light projection carries no Meta; compare identities only.
		if len(wantLight) != len(gotLight) {
			t.Fatalf("case %d census: projection %d rows, file read %d rows", i, len(wantLight), len(gotLight))
		}
		for j := range wantLight {
			if lightID(wantLight[j]) != lightID(gotLight[j]) {
				t.Fatalf("case %d census row %d: projection %s, file read %s", i, j, wantLight[j], gotLight[j])
			}
		}
		if i == 0 && len(want) == 0 {
			t.Fatal("the first case selected nothing; the comparison is vacuous")
		}
	}
}

func lightID(row string) string {
	for i := 0; i < len(row); i++ {
		if row[i] == '|' {
			return row[:i]
		}
	}
	return row
}

// kindReadCounter counts the node rows a frontier read pulls from the store,
// through either the unfiltered file batch or the kind-filtered stream.
type kindReadCounter struct {
	graph.Store
	batchRows, streamRows int
}

func (c *kindReadCounter) GetFileNodesByPaths(files []string) map[string][]*graph.Node {
	out := c.Store.GetFileNodesByPaths(files)
	for _, nodes := range out {
		c.batchRows += len(nodes)
	}
	return out
}

type streamingKindReadCounter struct{ *kindReadCounter }

func (c streamingKindReadCounter) NodesInFilesByKindSeq(files []string, kinds []graph.NodeKind) iter.Seq2[string, []*graph.Node] {
	inner := c.Store.(graph.NodesInFilesByKindStreamer).NodesInFilesByKindSeq(files, kinds)
	return func(yield func(string, []*graph.Node) bool) {
		for file, nodes := range inner {
			c.streamRows += len(nodes)
			if !yield(file, nodes) {
				return
			}
		}
	}
}

func seedKindReadStore(t testing.TB, files, perFile int) (*store_sqlite.Store, []string) {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "kindread.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	kinds := []graph.NodeKind{graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindField, graph.KindVariable}
	var nodes []*graph.Node
	var paths []string
	for f := 0; f < files; f++ {
		file := fmt.Sprintf("r/f%d.go", f)
		paths = append(paths, file)
		for i := 0; i < perFile; i++ {
			nodes = append(nodes, &graph.Node{
				ID: fmt.Sprintf("%s::n%03d", file, i), Kind: kinds[i%len(kinds)], Name: fmt.Sprintf("n%d", i),
				FilePath: file, RepoPrefix: "r", Language: "go",
			})
		}
	}
	store.AddBatch(nodes, nil)
	return store, paths
}

// With kinds given, only rows of those kinds are read from the store; the
// yielded rows and order match the unfiltered read.
func TestFrameworkFileFrontierKindReadCountsSelectedRows(t *testing.T) {
	store, paths := seedKindReadStore(t, 6, 40)
	kinds := []graph.NodeKind{graph.KindMethod, graph.KindFunction}

	counter := &kindReadCounter{Store: store}
	streaming := streamingKindReadCounter{counter}
	var got []string
	for n := range frameworkFileFrontierNodes(streaming, []string{"r"}, paths, kinds...) {
		got = append(got, n.ID)
	}
	if counter.batchRows != 0 {
		t.Fatalf("kind-filtered read pulled %d rows through the unfiltered batch", counter.batchRows)
	}
	if want := 6 * 40 * 2 / 5; counter.streamRows != want || len(got) != want {
		t.Fatalf("stream rows = %d, yielded = %d; want %d selected rows", counter.streamRows, len(got), want)
	}

	// Fallback: a store without the streamer reads the file batch and yields the same rows.
	plain := &kindReadCounter{Store: store}
	var fallback []string
	for n := range frameworkFileFrontierNodes(plain, []string{"r"}, paths, kinds...) {
		fallback = append(fallback, n.ID)
	}
	if plain.batchRows != 6*40 {
		t.Fatalf("fallback batch rows = %d, want %d", plain.batchRows, 6*40)
	}
	if fmt.Sprint(got) != fmt.Sprint(fallback) {
		t.Fatalf("stream read differs from fallback read:\n%v\n%v", got, fallback)
	}
}

func BenchmarkFrameworkFileFrontierKinds(b *testing.B) {
	store, paths := seedKindReadStore(b, 300, 120)
	kinds := []graph.NodeKind{graph.KindMethod}
	for _, mode := range []string{"unfiltered-batch", "kind-stream"} {
		var g graph.Store = store
		if mode == "unfiltered-batch" {
			g = &kindReadCounter{Store: store}
		}
		b.Run(mode, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				n := 0
				for range frameworkFileFrontierNodes(g, []string{"r"}, paths, kinds...) {
					n++
				}
				if n == 0 {
					b.Fatal("no rows")
				}
			}
		})
	}
}
