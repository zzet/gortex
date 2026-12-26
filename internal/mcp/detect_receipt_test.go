//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

func TestWaitDetectReceiptCommitEvidence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	target := detectTarget{root: t.TempDir(), file: "other.go"}
	for _, tc := range []struct {
		name    string
		outcome mutationReindexOutcome
		want    string
	}{
		{"inline", mutationReindexOutcome{Reindexed: true}, mutationGraphFresh},
		{"full ACK", mutationReindexOutcome{Reindexed: true, Generation: 7, AppliedGeneration: 7}, mutationGraphFresh},
		{"later generation", mutationReindexOutcome{Reindexed: true, Generation: 7, AppliedGeneration: 8}, mutationGraphFresh},
		{"unconfirmed", mutationReindexOutcome{Reindexed: true, Generation: 7}, mutationGraphFailed},
		{"error", mutationReindexOutcome{Err: errors.New("publication failed")}, mutationGraphFailed},
		{"superseded", mutationReindexOutcome{Err: indexer.ErrCheckoutRefreshSuperseded}, mutationGraphSuperseded},
		{"reconcile replaced", mutationReindexOutcome{graphReason: committedReconcileSuperseded}, mutationGraphSuperseded},
		{"untracked", mutationReindexOutcome{graphReason: committedReconcileNotTracked}, detectPublicationUnavailable},
		{"stale", mutationReindexOutcome{}, detectPublicationUnavailable},
		{"lost", mutationReindexOutcome{Pending: true, Receipt: "mutation-1"}, detectPublicationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{}
			r := s.beginMutationCommit(ctx, "edit_file", "", "", "a.go", filepath.Join(target.root, "a.go"))
			r.markCommitted("blob", 4)
			r.recordGraph(tc.outcome)
			require.Equal(t, tc.want, s.waitDetectReceipt(ctx, target, r.id))
			require.Equal(t, tc.want, s.mutationStatusPayload(r)["publication_status"])
		})
	}
}

func TestWaitDetectReceiptLocalCheckout(t *testing.T) {
	s := &Server{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	target := detectTarget{root: t.TempDir(), prefix: "repo", file: "other.go"}
	scope := func(id, incarnation string) context.Context {
		c := &checkoutControlScope{CheckoutScoped: true, RepoPrefix: target.prefix}
		c.Checkout.CheckoutID, c.Checkout.Incarnation = id, incarnation
		return withCheckoutControl(ctx, c)
	}
	selected := scope("worktree", "current")
	path := filepath.Join(target.root, "a.go")
	r := s.beginMutationCommit(ctx, "edit_file", "", "", "a.go", path)
	r.markCommitted("blob", 4)
	published := make(chan indexer.MutationResult, 1)
	defer close(published)
	ticket := s.trackScopedMutationTicket(&indexer.MutationTicket{Path: path, Generation: 7, Done: published},
		target.prefix, "worktree", "current", "", true, nil)
	r.recordGraph(ticket.outcome(true))
	cancelled, stop := context.WithCancel(selected)
	stop()
	for _, id := range []string{r.id, ticket.id} {
		require.Equal(t, mutationGraphPending, s.waitDetectReceipt(cancelled, target, id))
	}
	// The checkout's dirty generation is not the ticket's admission sequence.
	published <- indexer.MutationResult{RequestedGeneration: 7, AppliedGeneration: 91, Reindexed: true}
	for _, id := range []string{r.id, ticket.id} {
		require.Equal(t, mutationGraphFresh, s.waitDetectReceipt(selected, target, id))
		for _, other := range []context.Context{ctx, scope("sibling", "current"), scope("worktree", "prior")} {
			require.Equal(t, detectPublicationUnavailable, s.waitDetectReceipt(other, target, id))
		}
		require.Equal(t, detectPublicationUnavailable, s.waitDetectReceipt(selected, detectTarget{root: t.TempDir()}, id))
	}
}

func TestWaitDetectReceiptFullACKAfterRepair(t *testing.T) {
	s := &Server{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	target := detectTarget{root: t.TempDir()}
	path := filepath.Join(target.root, "a.go")
	r := s.beginMutationCommit(ctx, "edit_file", "", "", "a.go", path)
	r.markCommitted("blob", 4)
	ticket := newMutationReceipt(path, "")
	ticket.generation = 7
	ticket.result = indexer.MutationResult{RequestedGeneration: 7, Err: errors.New("failed before ACK")}
	ticket.completed = true
	close(ticket.done)
	s.mutationReceipts.Store(ticket.id, ticket)

	// The repair wins the race with the full ACK taking its outcome snapshot.
	s.resolveReindexedPathReceipts(path, map[string]struct{}{ticket.id: {}})
	outcome := ticket.outcome(false)
	outcome.Receipt = ""
	r.recordGraph(outcome)
	require.Equal(t, mutationGraphFresh, s.waitDetectReceipt(ctx, target, ticket.id))
	require.Equal(t, mutationGraphFresh, s.waitDetectReceipt(ctx, target, r.id))
	require.Equal(t, mutationGraphFresh, s.mutationStatusPayload(r)["publication_status"])
	s.expireMutationReceipt(ticket)
	require.Equal(t, detectPublicationUnavailable, s.waitDetectReceipt(ctx, target, r.id))
}

func TestWaitDetectReceiptFinishesAfterCleanup(t *testing.T) {
	s := &Server{}
	target := detectTarget{root: t.TempDir()}
	ticket := pendingFreshnessReceipt(s, "mutation-4", "", filepath.Join(target.root, "a.go"), 4)
	ticket.result = indexer.MutationResult{RequestedGeneration: 4, AppliedGeneration: 5, Reindexed: true}
	ticket.completed = true
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Equal(t, mutationGraphPending, s.waitDetectReceipt(ctx, target, ticket.id))
	close(ticket.done)
	require.Equal(t, mutationGraphFresh, s.waitDetectReceipt(t.Context(), target, ticket.id))
}
