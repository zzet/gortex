package query

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// bindingRankEngine indexes one function named idx, one type named idxType
// whose method has a receiver idx, and many parameters, receivers and locals
// named idx. The bindings are inserted first so a plain tie order favours them.
func bindingRankEngine(t *testing.T, bindings int) *Engine {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "bindings.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var nodes []*graph.Node
	var items []graph.SymbolFTSItem
	for i := range bindings {
		owner := fmt.Sprintf("repo/pkg/f%02d.go::Helper%02d", i, i)
		for _, b := range []struct {
			suffix string
			kind   graph.NodeKind
			fts    bool
		}{
			{"#param:idx", graph.KindParam, true},
			{"#local:idx@+1", graph.KindLocal, false},
		} {
			id := owner + b.suffix
			nodes = append(nodes, &graph.Node{
				ID: id, Kind: b.kind, Name: "idx", FilePath: fmt.Sprintf("repo/pkg/f%02d.go", i),
				RepoPrefix: "repo", Language: "go", StartLine: 3, EndLine: 3,
			})
			if b.fts {
				items = append(items, graph.SymbolFTSItem{NodeID: id, Tokens: "idx"})
			}
		}
	}
	for _, d := range []struct {
		id   string
		kind graph.NodeKind
	}{
		{"repo/pkg/decl.go::idx", graph.KindFunction},
		{"repo/pkg/vars.go::idx2", graph.KindVariable},
	} {
		name := "idx"
		if d.kind == graph.KindVariable {
			name = "idx"
			d.id = "repo/pkg/vars.go::idx"
		}
		nodes = append(nodes, &graph.Node{
			ID: d.id, Kind: d.kind, Name: name, FilePath: d.id[:strings.Index(d.id, "::")],
			RepoPrefix: "repo", Language: "go", StartLine: 1, EndLine: 2,
		})
		items = append(items, graph.SymbolFTSItem{NodeID: d.id, Tokens: "idx pkg"})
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
