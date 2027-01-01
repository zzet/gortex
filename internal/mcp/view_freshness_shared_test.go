package mcp

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

// freshnessCall is one admission the request made against the coordinator.
type freshnessCall struct {
	checkoutID string
	root       string
}

// fakeFreshnessWaiter stands in for the checkout lifecycle so a test can drive
// the settle signal's outcomes without a live coordinator. It records what the
// production path asked for, which is the wiring trace.
type fakeFreshnessWaiter struct {
	mu     sync.Mutex
	calls  []freshnessCall
	answer func(call int, checkoutID, root string) (*indexer.CheckoutRefreshTicket, error)
	// answerCtx is answer for a case that has to see the context the wait
	// hands the coordinator. A real coordinator's bounds are derived from it,
	// so a test that means "the CALLER's bound ended" says so by waiting for
	// this context rather than by sleeping past a wall-clock instant.
	answerCtx func(ctx context.Context, call int, checkoutID, root string) (*indexer.CheckoutRefreshTicket, error)
}

func (f *fakeFreshnessWaiter) RequestCheckoutRefresh(
	ctx context.Context,
	checkoutID, expectedRoot string,
) (*indexer.CheckoutRefreshTicket, error) {
	f.mu.Lock()
	f.calls = append(f.calls, freshnessCall{checkoutID: checkoutID, root: expectedRoot})
	n := len(f.calls)
	answer, answerCtx := f.answer, f.answerCtx
	f.mu.Unlock()
	if answerCtx != nil {
		return answerCtx(ctx, n, checkoutID, expectedRoot)
	}
	if answer == nil {
		return nil, indexer.ErrCheckoutRefreshStopped
	}
	return answer(n, checkoutID, expectedRoot)
}

func (f *fakeFreshnessWaiter) observed() []freshnessCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]freshnessCall(nil), f.calls...)
}

// settledTicket is the coordinator's success: a route that describes the tree
// it sampled.
func settledTicket(checkoutID, root string, generation uint64) *indexer.CheckoutRefreshTicket {
	done := make(chan indexer.MutationResult, 1)
	done <- indexer.MutationResult{RequestedGeneration: generation, AppliedGeneration: generation, Reindexed: true}
	close(done)
	return &indexer.CheckoutRefreshTicket{
		CheckoutID: checkoutID,
		Root:       root,
		Ticket:     &indexer.MutationTicket{Path: root, Generation: generation, Done: done},
	}
}

// pendingTicket never completes: the build outlives the caller's deadline.
func pendingTicket(checkoutID, root string) *indexer.CheckoutRefreshTicket {
	return &indexer.CheckoutRefreshTicket{
		CheckoutID: checkoutID,
		Root:       root,
		Ticket:     &indexer.MutationTicket{Path: root, Generation: 1, Done: make(chan indexer.MutationResult)},
	}
}

// failedTicket is the coordinator answering, and what it answered is a
// failure: terminal, and not a reason to retry. Shared with the shard-2
// checkout-control tests, like pendingTicket above.
func failedTicket(checkoutID, root string) *indexer.CheckoutRefreshTicket {
	done := make(chan indexer.MutationResult, 1)
	done <- indexer.MutationResult{Err: errFreshnessPublication}
	close(done)
	return &indexer.CheckoutRefreshTicket{
		CheckoutID: checkoutID,
		Root:       root,
		Ticket:     &indexer.MutationTicket{Path: root, Generation: 1, Done: done},
	}
}

// writeCaughtUpDirtyGeneration publishes a second working-tree generation
// carrying a symbol no earlier layer has, so "the request re-read the route
// after the wait" is observable in the answer rather than only in a rider.
func writeCaughtUpDirtyGeneration(t *testing.T, stack *viewStack) int64 {
	t.Helper()
	generationID, handle, err := stack.store.BeginPayloadGeneration(context.Background(), store_sqlite.PayloadGenerationRequest{
		OwnerKind:        "dedicated_graph",
		GraphID:          stack.graphID,
		LayerID:          "layer-view-dirty-caught-up",
		CheckoutID:       viewTestWorktree,
		GenerationKind:   "dirty",
		BaseGenerationID: stack.commit,
		TreeOID:          "tree-view-dirty-caught-up",
		CreatedAt:        5000,
	})
	require.NoError(t, err)
	handle.AddBatch([]*graph.Node{
		viewFileNode("repo/keep.go", 12),
		viewRepoNode("repo/keep.go::Keeper", "Keeper", graph.KindFunction, "repo/keep.go", 3),
		viewRepoNode("repo/keep.go::AfterTheWait", "AfterTheWait", graph.KindFunction, "repo/keep.go", 9),
	}, []*graph.Edge{
		{From: "repo/keep.go", To: "repo/keep.go::AfterTheWait", Kind: graph.EdgeContains, FilePath: "repo/keep.go", Line: 9},
	})
	require.NoError(t, handle.SetFileMasks([]store_sqlite.FileMask{
		{RepoPrefix: "repo", FilePath: "repo/keep.go", Mode: store_sqlite.OwnershipReplace},
	}))
	require.NoError(t, stack.store.PublishPayloadGeneration(context.Background(), generationID, 6000))
	return generationID
}

func freshArgs(extra map[string]any, deadline time.Duration) map[string]any {
	args := map[string]any{
		requireFreshArgName: true,
		waitDeadlineArgName: time.Now().Add(deadline).Format(time.RFC3339Nano),
	}
	for name, value := range extra {
		args[name] = value
	}
	return args
}

var errFreshnessPublication = errors.New("publishing the checkout generation failed")

// errFreshnessUnattributable is a refusal the server cannot attribute to this
// checkout: not one of the coordinator's sentinels, not a context expiry. It
// is the only shape coordinator_unavailable is truthful for.
var errFreshnessUnattributable = errors.New("no checkout coordinator is reachable")
