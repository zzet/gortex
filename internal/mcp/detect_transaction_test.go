//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/indexer"
)

func detectTransactionFixture(root string) batchTransactionReceipt {
	return batchTransactionReceipt{
		Version: batchTransactionVersion, TransactionID: "detect-batch",
		Status: "committed", DiskStatus: "committed", GraphStatus: "pending",
		Files: []batchTransactionFile{
			{Path: filepath.Join(root, "a.go")},
			{Path: filepath.Join(root, "b.go")},
		},
	}
}

func TestDetectTransactionWaitsForAdmissionAndEveryTicket(t *testing.T) {
	target := detectTarget{root: t.TempDir(), file: "a.go"}
	synctest.Test(t, func(t *testing.T) {
		s := &Server{}
		r := detectTransactionFixture(target.root)
		state := &batchTransactionState{done: make(chan struct{})}
		state.publicationOwners.Add(1)
		state.publish(r, true) // The disk ACK has closed done, before admission.
		s.batchTransactions.Store(r.TransactionID, state)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		result := make(chan string, 1)
		go func() { result <- s.waitDetectTransaction(ctx, target, r.TransactionID) }()
		synctest.Wait()
		require.Empty(t, result, "the ACK alone cannot satisfy the wait")

		a := pendingFreshnessReceipt(s, "first", "", r.Files[0].Path, 2)
		b := pendingFreshnessReceipt(s, "second", "", r.Files[1].Path, 3)
		r.Files[0].ReindexReceipt, r.Files[0].ReindexGeneration = a.id, a.generation
		r.Files[1].ReindexReceipt, r.Files[1].ReindexGeneration = b.id, b.generation
		now := time.Now()
		r.CompletedAt = &now
		state.publish(r, true)
		completeFreshnessReceipt(a, indexer.MutationResult{RequestedGeneration: 2, AppliedGeneration: 2, Reindexed: true})
		synctest.Wait()
		require.Empty(t, result, "a file filter does not narrow the batch")
		completeFreshnessReceipt(b, indexer.MutationResult{RequestedGeneration: 3, AppliedGeneration: 3, Reindexed: true})
		require.Equal(t, mutationGraphFresh, <-result)
	})
}

func TestDetectTransactionRejectsPartialEvidence(t *testing.T) {
	target := detectTarget{root: t.TempDir()}
	other := filepath.Join(t.TempDir(), "other.go")
	synctest.Test(t, func(t *testing.T) {
		s := &Server{}
		r := detectTransactionFixture(target.root)
		state := &batchTransactionState{done: make(chan struct{})}
		s.batchTransactions.Store(r.TransactionID, state)
		wait := func() string {
			state.publish(r, true)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			return s.waitDetectTransaction(ctx, target, r.TransactionID)
		}
		require.Equal(t, detectPublicationUnavailable, wait(), "unowned pending ACK")
		pendingFreshnessReceipt(s, "first", "", r.Files[0].Path, 1)
		r.Files[0].ReindexReceipt, r.Files[0].ReindexGeneration = "first", 1
		r.Files[1].ReindexReceipt, r.Files[1].ReindexGeneration = "second", 2
		require.Equal(t, detectPublicationUnavailable, wait(), "missing second ticket")
		b := pendingFreshnessReceipt(s, "second", "", r.Files[1].Path, 2)
		require.Equal(t, mutationGraphPending, wait(), "bounded wait expired")
		completeFreshnessReceipt(b, indexer.MutationResult{RequestedGeneration: 2, Err: errors.New("not published")})
		require.Equal(t, mutationGraphFailed, wait(), "a pending sibling cannot hide failure")
		r.Files[1].Path = other
		require.Equal(t, detectPublicationUnavailable, wait(), "cross-repository member")
		r.Files[1].Path = "relative.go"
		require.Equal(t, detectPublicationUnavailable, wait(), "invalid member")
	})
}

func TestDetectTransactionSharedCheckoutTicket(t *testing.T) {
	root := resolveNearestExistingAncestor(t.TempDir())
	target := detectTarget{root: root, prefix: "repo"}
	s := &Server{}
	r := detectTransactionFixture(root)
	r.CheckoutID, r.Incarnation, r.CheckoutRoot = "linked", "first", root
	r.RootIdentity = gitstate.SamplePathEvidence(root).RootIdentity
	control := &checkoutControlScope{CheckoutScoped: true, RepoPrefix: target.prefix}
	control.Checkout.CheckoutID, control.Checkout.Incarnation, control.Checkout.RootPath = r.CheckoutID, r.Incarnation, root
	ctx := withCheckoutControl(t.Context(), control)
	ticket := pendingFreshnessReceipt(s, "shared", target.prefix, root, 5)
	ticket.checkoutScoped, ticket.checkoutID, ticket.checkoutIncarnation = true, r.CheckoutID, r.Incarnation
	completeFreshnessReceipt(ticket, indexer.MutationResult{RequestedGeneration: 5, AppliedGeneration: 91, Reindexed: true})
	for i := range r.Files {
		r.Files[i].ReindexReceipt, r.Files[i].ReindexGeneration = ticket.id, ticket.generation
	}
	state := &batchTransactionState{done: make(chan struct{})}
	state.publish(r, true)
	s.batchTransactions.Store(r.TransactionID, state)
	require.Equal(t, mutationGraphFresh, s.waitDetectTransaction(ctx, target, r.TransactionID))
	require.Equal(t, detectPublicationUnavailable, s.waitDetectTransaction(t.Context(), target, r.TransactionID))
	control.Checkout.Incarnation = "replacement"
	require.Equal(t, detectPublicationUnavailable, s.waitDetectTransaction(ctx, target, r.TransactionID))
	control.Checkout.Incarnation, control.Checkout.RootPath = r.Incarnation, t.TempDir()
	require.Equal(t, detectPublicationUnavailable, s.waitDetectTransaction(ctx, target, r.TransactionID))
}

func TestDetectTransactionDurableVerdict(t *testing.T) {
	s := newAtomicBatchTestServer(t, nil)
	target := detectTarget{root: t.TempDir()}
	r := detectTransactionFixture(target.root)
	r.Files = r.Files[:1]
	r.Files[0].ReindexReceipt, r.Files[0].ReindexGeneration = "expired", 4
	now := time.Now()
	r.CompletedAt = &now
	wait := func() string { return s.waitDetectTransaction(t.Context(), target, r.TransactionID) }
	require.Equal(t, detectPublicationUnavailable, wait(), "unknown ID")
	require.NoError(t, s.persistBatchManifest(r))
	require.Equal(t, detectPublicationUnavailable, wait(), "pending without an owner")
	r.GraphStatus = "failed"
	require.NoError(t, s.persistBatchManifest(r))
	require.Equal(t, mutationGraphFailed, wait())
	r.GraphStatus = "fresh"
	r.Results = []batchEditResult{{Reindexed: true, ReindexGeneration: 4, ReindexAppliedGeneration: 6}}
	require.NoError(t, s.persistBatchManifest(r))
	require.Equal(t, mutationGraphSuperseded, wait())
	r.Results[0].ReindexAppliedGeneration = 4
	require.NoError(t, s.persistBatchManifest(r))
	require.Equal(t, mutationGraphFresh, wait())

	// Ordinary freshness may have been projected using a newer covering
	// publication. Never let the terminal snapshot bypass the original ticket.
	ticket := pendingFreshnessReceipt(s, r.Files[0].ReindexReceipt, "", r.Files[0].Path, 4)
	completeFreshnessReceipt(ticket, indexer.MutationResult{RequestedGeneration: 4, AppliedGeneration: 5, Reindexed: true})
	require.Equal(t, mutationGraphSuperseded, wait())
}
