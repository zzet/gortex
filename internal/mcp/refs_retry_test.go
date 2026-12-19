//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

func TestColdReferenceConfirmationIsNotPermanent(t *testing.T) {
	stack, node, calls, _ := newReferenceRetryStack(t, "empty", nil)
	stack.srv.confirmSymbolRefsOnDemand(context.Background(), node)
	if calls.Load() != 1 {
		t.Fatalf("hierarchy requests = %d, want 1", calls.Load())
	}
	if entry, ok := stack.srv.refsConfirmed.Load(node.ID); ok {
		if entry.(*referenceConfirmation).confirmed {
			t.Fatal("cold empty response permanently confirmed the symbol")
		}
	}
}

func TestReferenceConfirmationRecoversAfterCooldown(t *testing.T) {
	for _, first := range []string{"empty", "error", "incoming-error", "positive", "zero"} {
		t.Run(first, func(t *testing.T) {
			stack, node, calls, connections := newReferenceRetryStack(t, first, nil)
			now := time.Now()
			stack.srv.confirmSymbolRefsAt(context.Background(), node, now)
			for range 3 {
				stack.srv.confirmSymbolRefsAt(context.Background(), node, now.Add(referenceRetryCooldown-time.Nanosecond))
			}
			if calls.Load() != 1 {
				t.Fatalf("cooldown requests = %d, want 1", calls.Load())
			}
			stack.srv.confirmSymbolRefsAt(context.Background(), node, now.Add(referenceRetryCooldown))
			want := int32(2)
			if first == "positive" {
				want = 1
			}
			if calls.Load() != want {
				t.Fatalf("post-cooldown requests = %d, want %d", calls.Load(), want)
			}
			if first != "zero" {
				edges := stack.store.GetInEdges(node.ID)
				found := false
				for _, edge := range edges {
					if edge.From == "repo/retry.rs::caller" && edge.Kind == graph.EdgeCalls && edge.Origin == graph.OriginLSPResolved {
						found = true
					}
				}
				if !found {
					t.Fatalf("retry did not promote caller edge: %+v", edges)
				}
				stack.srv.confirmSymbolRefsAt(context.Background(), node, now.Add(2*referenceRetryCooldown))
				if calls.Load() != want {
					t.Fatal("positive confirmation was not cached")
				}
			}
			if first == "zero" {
				stack.srv.confirmSymbolRefsAt(context.Background(), node, now.Add(2*referenceRetryCooldown))
				if calls.Load() != 3 {
					t.Fatal("valid zero callers lost eventual retry eligibility")
				}
			}
			if connections.Load() != 1 {
				t.Fatalf("provider connections = %d, want 1", connections.Load())
			}
		})
	}
}

func TestReferenceConfirmationClaimBoundsConcurrentQueries(t *testing.T) {
	stack, node, calls, _ := newReferenceRetryStack(t, "empty", nil)
	now := time.Now()
	for _, stamp := range []time.Time{now, now.Add(referenceRetryCooldown)} {
		var queries sync.WaitGroup
		for range 16 {
			queries.Go(func() { stack.srv.confirmSymbolRefsAt(context.Background(), node, stamp) })
		}
		queries.Wait()
	}
	if calls.Load() != 2 {
		t.Fatalf("concurrent queries made %d hierarchy requests, want 2", calls.Load())
	}
}

func TestReferenceConfirmationRefusedCompletionRetries(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	stack, node, calls, _ := newReferenceRetryStack(t, "positive", func() { once.Do(func() { close(started); <-release }) })
	now := time.Now()
	done := make(chan struct{})
	go func() { defer close(done); stack.srv.confirmSymbolRefsAt(context.Background(), node, now) }()
	<-started
	out, err := BeginBaseEnrichment(context.Background(), stack.srv.outputGenerationAuthority(), stack.srv.graph, EnrichProducerSymbolRefs, node.RepoPrefix, stack.repoRoot)
	close(release)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	out.Abandon()
	entry, _ := stack.srv.refsConfirmed.Load(node.ID)
	if entry.(*referenceConfirmation).confirmed {
		t.Fatal("superseded output was permanently confirmed")
	}
	stack.srv.confirmSymbolRefsAt(context.Background(), node, now.Add(referenceRetryCooldown))
	if calls.Load() != 2 {
		t.Fatalf("refused completion made %d requests, want 2", calls.Load())
	}
}

func TestReferenceConfirmationResetCannotReviveInflightEntry(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	stack, node, _, _ := newReferenceRetryStack(t, "positive", func() { close(started); <-release })
	done := make(chan struct{})
	go func() { defer close(done); stack.srv.confirmSymbolRefsOnDemand(context.Background(), node) }()
	<-started
	stack.srv.resetConfirmedRefs()
	// A new epoch's entry must survive the previous attempt finishing.
	replacement := stack.srv.claimReferenceConfirmation(node.ID, time.Now())
	close(release)
	<-done
	if entry, ok := stack.srv.refsConfirmed.Load(node.ID); !ok || entry != replacement {
		t.Fatal("old completion replaced the new epoch's claim")
	}
}

func TestReferenceConfirmationClaimsAreIndependent(t *testing.T) {
	srv := &Server{}
	now := time.Now()
	first := srv.claimReferenceConfirmation("first", now)
	if first == nil || srv.claimReferenceConfirmation("second", now) == nil {
		t.Fatal("different symbol could not claim")
	}
	if srv.claimReferenceConfirmation("first", now) != nil {
		t.Fatal("active symbol claimed twice")
	}
	srv.resetConfirmedRefs()
	if srv.refsConfirmed.CompareAndSwap("first", first, &referenceConfirmation{confirmed: true}) {
		t.Fatal("old claim revived after reset")
	}
	if srv.claimReferenceConfirmation("first", now) == nil {
		t.Fatal("reset did not allow a new attempt")
	}
}

func TestReferenceConfirmationRoutedRefusalLeavesPrimaryEligible(t *testing.T) {
	stack, node, calls, connections := newReferenceRetryStack(t, "empty", nil)
	stack.srv.confirmSymbolRefsOnDemand(routedEnrichmentCtx(t, stack), node)
	if calls.Load() != 0 || connections.Load() != 0 {
		t.Fatal("routed refusal reached the language server")
	}
	if _, ok := stack.srv.refsConfirmed.Load(node.ID); ok {
		t.Fatal("routed refusal retained a primary claim")
	}
	stack.srv.confirmSymbolRefsOnDemand(context.Background(), node)
	if calls.Load() != 1 {
		t.Fatalf("primary request made %d calls, want 1", calls.Load())
	}
}

func TestReferenceConfirmationHonorsProviderOptOut(t *testing.T) {
	stack, node, calls, connections := newReferenceRetryStack(t, "optout", nil)
	now := time.Now()
	stack.srv.confirmSymbolRefsAt(context.Background(), node, now)
	stack.srv.confirmSymbolRefsAt(context.Background(), node, now.Add(referenceRetryCooldown))
	if calls.Load() != 0 {
		t.Fatalf("opted-out provider made %d hierarchy requests", calls.Load())
	}
	if connections.Load() != 1 {
		t.Fatalf("opted-out provider connections = %d, want 1", connections.Load())
	}
}

func TestReferenceConfirmationProviderFailureBacksOff(t *testing.T) {
	stack := newLSPEnrichmentStack(t)
	registerFailingLSPCandidate(t, stack.srv)
	now := time.Now()
	stack.srv.confirmSymbolRefsAt(context.Background(), stack.node, now)
	standing := stack.standingReceipt(t, EnrichProducerSymbolRefs)
	stack.srv.confirmSymbolRefsAt(context.Background(), stack.node, now.Add(referenceRetryCooldown-time.Nanosecond))
	if err := standing.Complete(); err != nil {
		t.Fatalf("provider failure retried inside cooldown: %v", err)
	}
}
