package store_sqlite

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// publishFTSGeneration publishes one derived generation carrying n symbol
// documents whose tokens vary so bm25 has real differences to rank.
func publishFTSGeneration(t *testing.T, store *Store, layer string, n int) int64 {
	t.Helper()
	ctx := context.Background()
	id, handle, err := store.BeginPayloadGeneration(ctx, PayloadGenerationRequest{
		OwnerKind: "ref_view", GraphID: "graph-" + layer, LayerID: layer,
		GenerationKind: "commit", TreeOID: "tree-" + layer, CreatedAt: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	var nodes []*graph.Node
	var items []graph.SymbolFTSItem
	for i := range n {
		nodeID := fmt.Sprintf("repo/%s.go::S%03d", layer, i)
		nodes = append(nodes, &graph.Node{ID: nodeID, Name: fmt.Sprintf("S%03d", i), Kind: graph.KindFunction, RepoPrefix: "repo"})
		tokens := "match skip rule"
		switch i % 4 {
		case 1:
			tokens = "match skip rule ren extra words here"
		case 2:
			tokens = fmt.Sprintf("matches other%d", i%9)
		case 3:
			tokens = "rule"
		}
		items = append(items, graph.SymbolFTSItem{NodeID: nodeID, Tokens: tokens})
	}
	handle.AddBatch(nodes, nil)
	if err := handle.BatchUpsertSymbolFTS(items); err != nil {
		t.Fatal(err)
	}
	if err := store.PublishPayloadGeneration(ctx, id, 20); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestPublishedGenerationFTSPagesAreMemoizedAndFollowTheCorpus pins both halves
// of the page memo: a repeated or deeper page of a published generation runs
// no query, and any write to the shared FTS table — which changes bm25's corpus
// statistics — retires every memoized ranking.
func TestPublishedGenerationFTSPagesAreMemoizedAndFollowTheCorpus(t *testing.T) {
	store := openCatalogStore(t)
	gen := publishFTSGeneration(t, store, "memo", 60)
	queries := map[int64]int{}
	symbolFTSSpanQueryObserver = func(generation int64) { queries[generation]++ }
	t.Cleanup(func() { symbolFTSSpanQueryObserver = nil })

	search := func(limit int) map[int64][]graph.SymbolHit {
		t.Helper()
		got, err := store.SearchSymbolsViewGenerationsRepoScopedContext(context.Background(), "matchSkipRuleRen", nil, []int64{gen}, limit)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, limit := range []int{5, 10, 40, 5} {
		got := search(limit)
		if want := unboundedSymbolPages(t, store, "matchSkipRuleRen", nil, []int64{gen}, limit); !reflect.DeepEqual(got, want) {
			t.Fatalf("limit %d: memoized page differs\n got=%v\nwant=%v", limit, got, want)
		}
		single, err := store.AtGeneration(gen).SearchSymbolsRepoScopedContext(context.Background(), "matchSkipRuleRen", nil, limit)
		if err != nil {
			t.Fatal(err)
		}
		if want := unboundedSingleGeneration(t, store, gen, "matchSkipRuleRen", nil, limit); !reflect.DeepEqual(single, want) {
			t.Fatalf("limit %d: memoized single page differs\n got=%v\nwant=%v", limit, single, want)
		}
	}
	if queries[gen] != 1 {
		t.Fatalf("published generation ran %d FTS queries for one MATCH, want 1", queries[gen])
	}

	// Another generation's documents change bm25's statistics for every row.
	before := search(20)[gen]
	publishFTSGeneration(t, store, "shift", 200)
	after := search(20)
	if want := unboundedSymbolPages(t, store, "matchSkipRuleRen", nil, []int64{gen}, 20); !reflect.DeepEqual(after, want) {
		t.Fatalf("a stale ranking was served after the corpus changed\n got=%v\nwant=%v", after, want)
	}
	if reflect.DeepEqual(before, after[gen]) {
		t.Fatal("fixture: the corpus change did not move any score, so staleness is not exercised")
	}
	if queries[gen] != 2 {
		t.Fatalf("the corpus change did not force a re-rank (queries=%d)", queries[gen])
	}
}

func TestPublishedGenerationFTSPageCacheIsolatesRepoScopes(t *testing.T) {
	store := openCatalogStore(t)
	ctx := context.Background()
	gen, handle, err := store.BeginPayloadGeneration(ctx, PayloadGenerationRequest{
		OwnerKind: "ref_view", GraphID: "graph-scopes", LayerID: "scopes",
		GenerationKind: "commit", TreeOID: "tree-scopes", CreatedAt: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	nodes := []*graph.Node{
		{ID: "alpha/a.go::Alpha", Name: "Alpha", Kind: graph.KindFunction, RepoPrefix: "alpha"},
		{ID: "beta/b.go::Beta", Name: "Beta", Kind: graph.KindFunction, RepoPrefix: "beta"},
		{ID: "ext::External", Name: "External", Kind: graph.KindFunction, RepoPrefix: ""},
	}
	handle.AddBatch(nodes, nil)
	if err := handle.BatchUpsertSymbolFTS([]graph.SymbolFTSItem{
		{NodeID: "alpha/a.go::Alpha", Tokens: "config loader alpha"},
		{NodeID: "beta/b.go::Beta", Tokens: "config loader beta"},
		{NodeID: "ext::External", Tokens: "config loader external"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.PublishPayloadGeneration(ctx, gen, 20); err != nil {
		t.Fatal(err)
	}

	queries := map[int64]int{}
	symbolFTSSpanQueryObserver = func(generation int64) { queries[generation]++ }
	t.Cleanup(func() { symbolFTSSpanQueryObserver = nil })

	check := func(name string, repos []string) {
		t.Helper()
		got, err := store.SearchSymbolsViewGenerationsRepoScopedContext(ctx, "config loader", repos, []int64{gen}, 10)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := unboundedSymbolPages(t, store, "config loader", repos, []int64{gen}, 10)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got=%v, want=%v", name, got, want)
		}
	}

	// nil and empty share the unscoped cache key.
	check("nil", nil)
	check("empty", []string{})
	if queries[gen] != 1 {
		t.Fatalf("nil+empty ran %d span queries, want 1", queries[gen])
	}

	// A single empty string scopes to unowned rows only and must not collide with nil.
	check("blank-only", []string{""})
	if queries[gen] != 2 {
		t.Fatalf("blank-only collided with unscoped cache (queries=%d)", queries[gen])
	}

	check("beta", []string{"beta"})
	check("alpha", []string{"alpha"})
	beforePair := queries[gen]
	pair := []string{"beta", "alpha"}
	check("beta-alpha", pair)
	if pair[0] != "beta" || pair[1] != "alpha" {
		t.Fatalf("caller repoAllow slice mutated: %v", pair)
	}
	check("alpha-beta", []string{"alpha", "beta"})
	if queries[gen] != beforePair+1 {
		t.Fatalf("reordered multi-repo scope ran %d queries, want 1", queries[gen]-beforePair)
	}
}
