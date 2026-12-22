package query

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// bindingRankEngine indexes one function and one variable named idx, and a
// parameter and a local named idx in each of `bindings` helpers. The bindings
// are inserted first so a plain tie order favours them.
func bindingRankEngine(t *testing.T, bindings int) *Engine {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "bindings.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	nodes, items := bindingNodes("idx", bindings)
	for _, d := range []struct {
		file string
		kind graph.NodeKind
	}{
		{"repo/pkg/decl.go", graph.KindFunction},
		{"repo/pkg/vars.go", graph.KindVariable},
	} {
		id := d.file + "::idx"
		nodes = append(nodes, &graph.Node{
			ID: id, Kind: d.kind, Name: "idx", FilePath: d.file,
			RepoPrefix: "repo", Language: "go", StartLine: 1, EndLine: 2,
		})
		items = append(items, graph.SymbolFTSItem{NodeID: id, Tokens: "idx pkg"})
	}
	if err := store.AddBatchChecked(nodes, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.BatchUpsertSymbolFTS(items); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(store)
	e.SetSearch(search.NewSymbolSearcherBackend(store))
	return e
}

// bindingNodes returns a parameter (in the text index) and a local (not in
// it) named name in each of n helper functions.
func bindingNodes(name string, n int) ([]*graph.Node, []graph.SymbolFTSItem) {
	var nodes []*graph.Node
	var items []graph.SymbolFTSItem
	for i := range n {
		owner := fmt.Sprintf("repo/pkg/f%02d.go::Helper%02d", i, i)
		for _, b := range []struct {
			suffix string
			kind   graph.NodeKind
			fts    bool
		}{
			{"#param:" + name, graph.KindParam, true},
			{"#local:" + name + "@+1", graph.KindLocal, false},
		} {
			id := owner + b.suffix
			nodes = append(nodes, &graph.Node{
				ID: id, Kind: b.kind, Name: name, FilePath: fmt.Sprintf("repo/pkg/f%02d.go", i),
				RepoPrefix: "repo", Language: "go", StartLine: 3, EndLine: 3,
			})
			if b.fts {
				items = append(items, graph.SymbolFTSItem{NodeID: id, Tokens: name})
			}
		}
	}
	return nodes, items
}

func isBindingKind(k graph.NodeKind) bool { return k == graph.KindParam || k == graph.KindLocal }

// TestSearchSymbolsRankedBindingsRankBelowDeclarations pins that a bare name
// query lists every declaration of that name before any parameter, receiver or
// local, and that the bindings do not push a declaration out of a small limit.
func TestSearchSymbolsRankedBindingsRankBelowDeclarations(t *testing.T) {
	e := bindingRankEngine(t, 40)
	for _, limit := range []int{2, 3, 10, 30} {
		cands := e.SearchSymbolsRanked("idx", limit, QueryOptions{}, nil)
		var ids []string
		seenBinding := false
		decls := 0
		for _, c := range cands {
			ids = append(ids, string(c.Node.Kind)+":"+c.Node.ID)
			if isBindingKind(c.Node.Kind) {
				seenBinding = true
			} else {
				decls++
				if seenBinding {
					t.Errorf("limit %d: declaration %s listed after a binding: %v", limit, c.Node.ID, ids)
				}
			}
		}
		if decls != 2 {
			t.Errorf("limit %d: got %d declarations, want 2: %v", limit, decls, ids)
		}
	}
}

// TestSearchSymbolsRankedCappedBindingSplice pins that a name declared nowhere
// still lists its parameters and locals once the exact-name splice caps them,
// and that the cap is not mistaken for a shortage of exact matches: the
// substring fallback (candidates without a text rank) must not run while
// unshown cfg bindings exist, or it reads them back the slow way.
func TestSearchSymbolsRankedCappedBindingSplice(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "capped.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	nodes, items := bindingNodes("cfg", 20)
	nodes = append(nodes, &graph.Node{
		ID: "repo/pkg/loader.go::cfgLoader", Kind: graph.KindFunction, Name: "cfgLoader",
		FilePath: "repo/pkg/loader.go", RepoPrefix: "repo", Language: "go", StartLine: 1, EndLine: 2,
	})
	if err := store.AddBatchChecked(nodes, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.BatchUpsertSymbolFTS(items); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(store)
	e.SetSearch(search.NewSymbolSearcherBackend(store))

	// The 20 indexed parameters fill most of a 30-wide lane; the splice
	// keeps 10 bindings, half of them those same parameters, and leaves
	// 15 locals unread.
	cands := e.SearchSymbolsRanked("cfg", 30, QueryOptions{}, nil)
	if len(cands) < 20 {
		t.Fatalf("got %d candidates, want the bindings of cfg", len(cands))
	}
	locals := 0
	for _, c := range cands {
		if c.Node.Name != "cfg" || !graph.IsBindingKind(c.Node.Kind) {
			t.Errorf("unexpected candidate %s:%s", c.Node.Kind, c.Node.ID)
		}
		if c.TextRank < 0 {
			t.Errorf("substring fallback ran: %s has no text rank", c.Node.ID)
		}
		if c.Node.Kind == graph.KindLocal {
			locals++
		}
	}
	if locals == 0 {
		t.Errorf("no local of cfg was spliced in")
	}
}

// TestSearchSymbolsRankedPathScopedBindingSplice pins that a path-scoped
// search caps only the bindings under its path. 200 helpers outside the path
// sort before the 3 inside it; were they counted, they would fill the cap,
// the in-path bindings would be dropped, and the capped splice would also
// suppress the fallback that finds cfgLoader.
func TestSearchSymbolsRankedPathScopedBindingSplice(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "scoped.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var nodes []*graph.Node
	var items []graph.SymbolFTSItem
	for _, set := range []struct {
		dir string
		n   int
	}{{"aaa", 200}, {"zzz", 3}} {
		for i := range set.n {
			file := fmt.Sprintf("repo/%s/f%03d.go", set.dir, i)
			param := file + "::F#param:cfg"
			nodes = append(nodes,
				&graph.Node{ID: param, Kind: graph.KindParam, Name: "cfg", FilePath: file, RepoPrefix: "repo", Language: "go", StartLine: 3, EndLine: 3},
				&graph.Node{ID: file + "::F#local:cfg@+1", Kind: graph.KindLocal, Name: "cfg", FilePath: file, RepoPrefix: "repo", Language: "go", StartLine: 4, EndLine: 4},
			)
			items = append(items, graph.SymbolFTSItem{NodeID: param, Tokens: "cfg"})
		}
	}
	nodes = append(nodes, &graph.Node{
		ID: "repo/zzz/load.go::cfgLoader", Kind: graph.KindFunction, Name: "cfgLoader",
		FilePath: "repo/zzz/load.go", RepoPrefix: "repo", Language: "go", StartLine: 1, EndLine: 2,
	})
	if err := store.AddBatchChecked(nodes, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.BatchUpsertSymbolFTS(items); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(store)
	e.SetSearch(search.NewSymbolSearcherBackend(store))

	prefixes := []string{"zzz"}
	opts := QueryOptions{
		SearchPathPrefixes: prefixes,
		SearchNodeFilter: func(n *graph.Node) bool {
			return graph.RepoRelativePathUnder(n.FilePath, n.RepoPrefix, prefixes)
		},
	}
	var got []string
	for _, c := range e.SearchSymbolsRanked("cfg", 30, opts, nil) {
		got = append(got, c.Node.ID)
	}
	if len(got) != 7 {
		t.Fatalf("got %d results, want the 6 in-path bindings and cfgLoader: %v", len(got), got)
	}
	for _, want := range []string{"repo/zzz/f002.go::F#local:cfg@+1", "repo/zzz/load.go::cfgLoader"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %s: %v", want, got)
		}
	}
}
