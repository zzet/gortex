package store_sqlite

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// tieOrderDocs builds the documents seedForeignRunDocs writes for one batch:
// many share identical tokens, so their bm25 scores tie exactly.
func tieOrderDocs(prefix string, n int) ([]*graph.Node, []graph.SymbolFTSItem) {
	nodes := make([]*graph.Node, 0, n)
	items := make([]graph.SymbolFTSItem, 0, n)
	for i := range n {
		id := fmt.Sprintf("%s-%03d", prefix, i)
		repo := "repo"
		if i%7 == 3 {
			repo = "other"
		}
		tokens := "match skip rule"
		switch i % 5 {
		case 1:
			tokens = "match skip rule ren"
		case 2:
			tokens = fmt.Sprintf("matches other%d", i)
		case 3:
			tokens = "unrelated words only"
		}
		nodes = append(nodes, &graph.Node{ID: id, RepoPrefix: repo})
		items = append(items, graph.SymbolFTSItem{NodeID: id, Tokens: tokens})
	}
	return nodes, items
}

func seedTieOrderDocs(t *testing.T, store *Store, generation int64, prefix string, n int, reverse bool) {
	t.Helper()
	nodes, items := tieOrderDocs(prefix, n)
	if reverse {
		slices.Reverse(nodes)
		slices.Reverse(items)
	}
	if err := viewBatchHandle(store, generation).AddBatchChecked(nodes, nil); err != nil {
		t.Fatal(err)
	}
	seedViewBatchFTS(t, store, generation, items)
}

type tieOrderBatch struct {
	generation int64
	prefix     string
	n          int
}

// tieOrderCorpus is seedBaseAroundForeignRuns's logical corpus: base documents
// around two derived generations' runs, then a base document with an empty node
// id. Only the order in which the same documents reach the table differs.
var tieOrderCorpus = []tieOrderBatch{
	{0, "base", 30}, {7, "g7a", 100}, {0, "inside", 1}, {7, "g7b", 100}, {9, "g9", 10}, {0, "appended", 20},
}

func buildTieOrderStore(t *testing.T, variant string) *Store {
	t.Helper()
	store := viewBatchTestStore(t)
	batches := slices.Clone(tieOrderCorpus)
	reverse := variant == "reversed"
	if reverse {
		slices.Reverse(batches)
	}
	for _, b := range batches {
		seedTieOrderDocs(t, store, b.generation, b.prefix, b.n, reverse)
	}
	seedEmptyNodeIDBaseDoc(t, store)
	if variant == "reindexed" {
		// A reindex that deletes and rewrites base documents moves their rowids
		// above every other run, as the old structural reconcile did on each edit.
		_, items := tieOrderDocs("base", 30)
		moved := items[:12]
		ids := make([]string, 0, len(moved))
		for _, item := range moved {
			ids = append(ids, item.NodeID)
		}
		if err := store.BatchDeleteSymbolFTS(ids); err != nil {
			t.Fatal(err)
		}
		seedViewBatchFTS(t, store, 0, moved)
	}
	store.stopCheckpointLoop()
	store.stopMaintenanceLane()
	return store
}

func renderTieHits(hits []graph.SymbolHit) string {
	out := ""
	for _, h := range hits {
		out += fmt.Sprintf("%s:%x ", h.NodeID, math.Float64bits(h.Score))
	}
	return out
}

func requireCanonicalTies(t *testing.T, label string, hits []graph.SymbolHit) {
	t.Helper()
	for i := 1; i < len(hits); i++ {
		if hits[i].Score == hits[i-1].Score && hits[i].NodeID < hits[i-1].NodeID {
			t.Fatalf("%s: equal-score hits are not in node id order at %d: %s", label, i, renderTieHits(hits))
		}
	}
}

// TestSymbolFTSTieOrderIgnoresInsertionHistory pins that hits with equal bm25
// scores come back in node id order on every search path, so the order never
// depends on rowids: not on which document reached the table first, nor on a
// reindex that rewrote some of them.
func TestSymbolFTSTieOrderIgnoresInsertionHistory(t *testing.T) {
	ctx := context.Background()
	variants := []string{"original", "reversed", "reindexed"}
	stores := make(map[string]*Store, len(variants))
	for _, v := range variants {
		stores[v] = buildTieOrderStore(t, v)
	}
	queries := []string{"match skip rule", "match", "rule", "skip ren", "unrelated words"}
	limits := []int{1, 3, 10, 40, 200}
	type search struct {
		name string
		run  func(*Store, string, int) ([]graph.SymbolHit, error)
	}
	searches := []search{
		{"base", func(s *Store, q string, limit int) ([]graph.SymbolHit, error) {
			return s.SearchSymbolsContext(ctx, q, limit)
		}},
		{"base repo", func(s *Store, q string, limit int) ([]graph.SymbolHit, error) {
			return s.SearchSymbolsRepoScopedContext(ctx, q, []string{"repo"}, limit)
		}},
		{"generation 7", func(s *Store, q string, limit int) ([]graph.SymbolHit, error) {
			return viewBatchHandle(s, 7).SearchSymbolsContext(ctx, q, limit)
		}},
		{"generation 9 repo", func(s *Store, q string, limit int) ([]graph.SymbolHit, error) {
			return viewBatchHandle(s, 9).SearchSymbolsRepoScopedContext(ctx, q, []string{"repo"}, limit)
		}},
	}
	for _, generation := range []int64{0, 7, 9} {
		searches = append(searches, search{fmt.Sprintf("view batch %d", generation), func(s *Store, q string, limit int) ([]graph.SymbolHit, error) {
			byGeneration, err := s.SearchSymbolsViewGenerationsRepoScopedContext(ctx, q, nil, []int64{0, 7, 9}, limit)
			return byGeneration[generation], err
		}})
	}
	for _, sr := range searches {
		for _, q := range queries {
			for _, limit := range limits {
				label := fmt.Sprintf("%s %q limit %d", sr.name, q, limit)
				want, err := sr.run(stores["original"], q, limit)
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				requireCanonicalTies(t, label, want)
				for _, v := range variants[1:] {
					got, err := sr.run(stores[v], q, limit)
					if err != nil {
						t.Fatalf("%s %s: %v", label, v, err)
					}
					if renderTieHits(got) != renderTieHits(want) {
						t.Fatalf("%s: %s store differs from the original\n got %s\nwant %s", label, v, renderTieHits(got), renderTieHits(want))
					}
				}
			}
		}
	}
}

// TestSymbolFTSPathTieOrderIgnoresInsertionHistory covers the path-scoped
// plans, which join the node table for each document's file.
func TestSymbolFTSPathTieOrderIgnoresInsertionHistory(t *testing.T) {
	ctx := context.Background()
	build := func(reverse bool) *Store {
		s := openReindexReceiptTestStore(t)
		var nodes []*graph.Node
		var items []graph.SymbolFTSItem
		for i := range 24 {
			dir := "pkg"
			if i%3 == 0 {
				dir = "pkg/sub"
			}
			file := fmt.Sprintf("%s/%s/f%03d.go", payloadRepo, dir, i)
			id := fmt.Sprintf("%s::S%03d", file, i)
			nodes = append(nodes, &graph.Node{ID: id, Kind: graph.KindFunction, Name: fmt.Sprintf("S%03d", i), FilePath: file, RepoPrefix: payloadRepo})
			items = append(items, graph.SymbolFTSItem{NodeID: id, Tokens: "needle common"})
		}
		if reverse {
			slices.Reverse(nodes)
			slices.Reverse(items)
		}
		if err := s.AddBatchChecked(nodes, nil); err != nil {
			t.Fatal(err)
		}
		if err := s.BatchUpsertSymbolFTS(items); err != nil {
			t.Fatal(err)
		}
		return s
	}
	forward, backward := build(false), build(true)
	for _, prefixes := range [][]string{{"pkg"}, {"pkg/sub"}, {"pkg/sub", "pkg/f001.go", "pkg/f002.go"}} {
		for _, limit := range []int{1, 5, 30} {
			label := fmt.Sprintf("paths %v limit %d", prefixes, limit)
			want, err := forward.searchSymbolsPathScopedContext(ctx, "needle common", nil, prefixes, limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(want) == 0 {
				t.Fatalf("%s: no hits; the fixture lost its purpose", label)
			}
			requireCanonicalTies(t, label, want)
			got, err := backward.searchSymbolsPathScopedContext(ctx, "needle common", nil, prefixes, limit)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: reversed insertion differs\n got %s\nwant %s", label, renderTieHits(got), renderTieHits(want))
			}
		}
	}
}

// stubSymbolFTSRanks serves rows in FTS5 rank order (score, then rowid) and
// records how many rows each read handed out.
type stubSymbolFTSRanks struct {
	rows    []symbolFTSRow
	limits  []int
	scanned []int
}

func (s *stubSymbolFTSRanks) read(_ context.Context, limit int, yield func(symbolFTSRow) bool) error {
	rows := s.rows
	if limit > 0 {
		rows = rows[:min(limit, len(rows))]
	}
	s.limits = append(s.limits, limit)
	s.scanned = append(s.scanned, 0)
	for _, row := range rows {
		s.scanned[len(s.scanned)-1]++
		if !yield(row) {
			return nil
		}
	}
	return nil
}

// rankRuns builds runs of equal scores, best first. Node ids fall as rowids
// rise, so symbol search order reverses each run's rowid order.
func rankRuns(runs ...int) []symbolFTSRow {
	var rows []symbolFTSRow
	for score, n := range runs {
		for range n {
			rowid := int64(len(rows) + 1)
			rows = append(rows, symbolFTSRow{id: fmt.Sprintf("n%05d", 99999-rowid), score: float64(score - 100), rowid: rowid})
		}
	}
	return rows
}

func TestSymbolFTSRankedHeadReadsTiesWhole(t *testing.T) {
	slack := symbolFTSTieSlack
	cases := []struct {
		name         string
		runs         []int
		n            int
		scanned      []int // rows each read handed out; a second entry is the read without a LIMIT
		wantComplete bool
	}{
		{name: "boundary run inside the slack", runs: []int{5, 10, 200}, n: 10, scanned: []int{16}},
		{name: "boundary run reaches the last row read", runs: []int{5, slack + 10, 50}, n: 10, scanned: []int{10 + slack, 5 + slack + 10 + 1}},
		{name: "boundary run far longer than the first read", runs: []int{5, 8 * slack, 50}, n: 10, scanned: []int{10 + slack, 5 + 8*slack + 1}},
		{name: "boundary run to the end of the match", runs: []int{5, 3 * slack}, n: 10, scanned: []int{10 + slack, 5 + 3*slack}},
		{name: "exhausted read of exactly n rows", runs: []int{4, 6}, n: 10, scanned: []int{10}, wantComplete: true},
		{name: "one row more than n", runs: []int{4, 7}, n: 10, scanned: []int{11}},
		{name: "page cut between runs", runs: []int{10, slack + 50}, n: 10, scanned: []int{11}},
		{name: "large page reads a quarter page past it", runs: []int{1000, 30, 400}, n: 1024, scanned: []int{1031}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := &stubSymbolFTSRanks{rows: rankRuns(tc.runs...)}
			got, complete, err := symbolFTSRankedHead(context.Background(), src, tc.n)
			if err != nil {
				t.Fatal(err)
			}
			want := slices.Clone(src.rows)
			slices.SortFunc(want, compareSymbolFTSRows)
			want = want[:min(tc.n, len(want))]
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("page differs\n got %v\nwant %v", got, want)
			}
			if complete != tc.wantComplete {
				t.Fatalf("complete = %v, want %v", complete, tc.wantComplete)
			}
			if !reflect.DeepEqual(src.scanned, tc.scanned) {
				t.Fatalf("reads handed out %v rows, want %v: each read must stop right after the boundary run", src.scanned, tc.scanned)
			}
			if wantLimit := tc.n + symbolFTSTieSlackFor(tc.n); src.limits[0] != wantLimit || len(src.limits) > 1 && src.limits[1] > 0 {
				t.Fatalf("read limits %v, want %d then none", src.limits, wantLimit)
			}
		})
	}
	if rows, complete, err := symbolFTSRankedHead(context.Background(), &stubSymbolFTSRanks{rows: rankRuns(3)}, 0); rows != nil || complete || err != nil {
		t.Fatalf("n=0: rows=%v complete=%v err=%v", rows, complete, err)
	}
}
