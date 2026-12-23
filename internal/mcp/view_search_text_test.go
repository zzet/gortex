//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// TestSearchTextRefusesAViewOfACommittedTree is the defining claim for a view
// with no working copy: there is nothing on disk holding that tree, so the
// search is refused rather than answered out of the canonical checkout — whose
// bytes would have matched.
func TestSearchTextRefusesAViewOfACommittedTree(t *testing.T) {
	stack := newRefStack(t)
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, "refs/heads/feature")

	res, err := stack.call(t, "search_text", refSelector("git_ref", "refs/heads/feature"),
		map[string]any{"query": "func Keeper"}, stack.srv.handleSearchText)
	if err != nil {
		t.Fatalf("search through the ref view: %v", err)
	}
	assertNamesTextCapability(t, res)

	// The control: the canonical checkout really does hold the query, so the
	// refusal above is a refusal to answer and not an empty corpus.
	plain, err := stack.call(t, "search_text", nil,
		map[string]any{"query": "func Keeper"}, stack.srv.handleSearchText)
	if err != nil {
		t.Fatalf("search the canonical checkout: %v", err)
	}
	if plain.IsError {
		t.Fatalf("the base search failed: %s", viewResultText(t, plain))
	}
	if paths := searchTextMatchPaths(t, plain); len(paths) != 1 || paths[0] != "repo/keep.go" {
		t.Fatalf("the base search answered %v, want repo/keep.go", paths)
	}
	if rider := resultFreshness(t, plain); rider != nil {
		t.Errorf("a base search_text answer carries a view rider: %v", rider)
	}
}

// TestSearchTextRefusalIsTheCapabilityEvaluationsRefusal pins the one source of
// truth: a caller that required search.text is refused by the capability gate
// before the handler runs, and a caller that required nothing is refused by the
// handler — with the same code, naming the same capability.
func TestSearchTextRefusalIsTheCapabilityEvaluationsRefusal(t *testing.T) {
	stack := newRefStack(t)
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, "refs/heads/feature")

	required, err := stack.call(t, "search_text", refSelector("git_ref", "refs/heads/feature"),
		map[string]any{"query": "func Keeper", requireCompleteArgName: true}, stack.srv.handleSearchText)
	if err != nil {
		t.Fatalf("search with a required capability: %v", err)
	}
	assertNamesTextCapability(t, required)
}

// TestSearchTextRefusesARoutedViewNothingIndexes pins the other half of the
// same rule: a routed checkout whose working copy has no searcher is refused
// too. Falling through would answer out of the canonical checkout, which is a
// different working tree.
func TestSearchTextRefusesARoutedViewNothingIndexes(t *testing.T) {
	stack := newViewStack(t)
	// The view declares the capability the way a coordinator's generation
	// does; what it lacks is the coordinator holding the checkout.
	stack.declareProducer(t, stack.dirty, graphview.CapSearchText, store_sqlite.ProducerStateComplete)

	res, err := stack.callHandler(t, stack.worktreeRoot, "search_text",
		map[string]any{"query": "func Keeper"}, stack.srv.handleSearchText)
	if err != nil {
		t.Fatalf("search through the routed view: %v", err)
	}
	assertNamesTextCapability(t, res)

	// The control: the same query against the base corpus answers, so the
	// refusal is the view's and not the query's.
	plain, err := stack.callHandler(t, stack.repoRoot, "search_text",
		map[string]any{"query": "func Keeper"}, stack.srv.handleSearchText)
	if err != nil {
		t.Fatalf("search the canonical checkout: %v", err)
	}
	if paths := searchTextMatchPaths(t, plain); len(paths) == 0 {
		t.Fatalf("the base search answered nothing: %s", viewResultText(t, plain))
	}
}
