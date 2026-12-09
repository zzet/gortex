package query

import (
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// tieOrderEngine indexes twelve symbols whose search documents are identical,
// so their full-text scores tie exactly, in the given insertion order.
func tieOrderEngine(t *testing.T, reverse bool) *Engine {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "ties.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var nodes []*graph.Node
	var items []graph.SymbolFTSItem
	for i := range 12 {
		file := fmt.Sprintf("repo/pkg%02d/route.go", i)
		id := file + "::Router"
		nodes = append(nodes, &graph.Node{
			ID: id, Kind: graph.KindFunction, Name: "Router", QualName: "repo.Router",
			FilePath: file, RepoPrefix: "repo", Language: "go", StartLine: 10, EndLine: 12,
		})
		items = append(items, graph.SymbolFTSItem{NodeID: id, Tokens: "router dispatch"})
	}
	if reverse {
		slices.Reverse(nodes)
		slices.Reverse(items)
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

// TestSearchSymbolsRankedTieOrderIgnoresInsertionOrder pins that symbols with
// equal full-text scores get the same ranked output whichever was indexed
// first: the ranker's text-rank signal reads the full-text order, so that
// order must not depend on rowids.
func TestSearchSymbolsRankedTieOrderIgnoresInsertionOrder(t *testing.T) {
	forward, backward := tieOrderEngine(t, false), tieOrderEngine(t, true)
	render := func(e *Engine, limit int) string {
		out := ""
		for _, c := range e.SearchSymbolsRanked("router dispatch", limit, QueryOptions{}, nil) {
			out += fmt.Sprintf("%s:%x ", c.Node.ID, math.Float64bits(c.Score))
		}
		return out
	}
	for _, limit := range []int{1, 5, 20} {
		want := render(forward, limit)
		if want == "" {
			t.Fatalf("limit %d: no candidates; the fixture lost its purpose", limit)
		}
		if got := render(backward, limit); got != want {
			t.Fatalf("limit %d: ranked output depends on insertion order\n got %s\nwant %s", limit, got, want)
		}
	}
}
