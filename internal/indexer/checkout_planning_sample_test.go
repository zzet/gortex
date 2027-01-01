//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A cycle may plan with the sample a refused freshness proof already took, as
// long as nothing shows the checkout left it. It never completes a ticket with
// that sample: completion takes one begun after the ticket was admitted.

const planningEdit = "package fixture\n\nfunc PlannedHelper() {}\n"

// refusedProof edits helper.go and returns the proof that refused the edit.
func refusedProof(t *testing.T, f *coordinatorFixture, l *CheckoutLifecycle) CheckoutFreshProof {
	t.Helper()
	builderWriteFile(t, f.worktree, "helper.go", planningEdit)
	proof, err := l.ProveCheckoutFresh(WithFreshRequestArrival(t.Context(), time.Now()), f.checkoutID, f.worktree)
	if err != nil || !proof.ReusableSample() {
		t.Fatalf("the edit was not refused with a reusable sample: %+v err=%v", proof, err)
	}
	return proof
}

func admitAfterProof(t *testing.T, f *coordinatorFixture, l *CheckoutLifecycle, proof CheckoutFreshProof) *CheckoutRefreshTicket {
	t.Helper()
	ticket, err := l.RequestCheckoutRefreshAfterProof(WithFreshRequestArrival(t.Context(), proof.Since), f.checkoutID, f.worktree, proof)
	if err != nil {
		t.Fatalf("RequestCheckoutRefreshAfterProof: %v", err)
	}
	return ticket
}

func routedFingerprint(t *testing.T, f *coordinatorFixture) string {
	t.Helper()
	row, found := f.generation(f.route().DirtyGenerationID)
	if !found {
		t.Fatal("the routed working-tree generation is not in the catalog")
	}
	return row.LowerViewFingerprint
}

func TestPlanningReusesTheProofSampleOfAStableEdit(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	taken := c.sampler.SamplesTaken()
	proof := refusedProof(t, f, l)
	ticket := admitAfterProof(t, f, l, proof)
	// The event of the save the request asks about arrives after the proof
	// has begun its sample.
	c.noteFilesystemChange([]string{filepath.Join(f.worktree, "helper.go")})
	c.cycle(t.Context())
	result := awaitCheckoutRefresh(t, ticket)
	if result.Err != nil || int64(result.AppliedGeneration) != f.route().DirtyGenerationID {
		t.Fatalf("the ticket = %+v, want the routed generation %d", result, f.route().DirtyGenerationID)
	}
	if got := c.sampler.SamplesTaken() - taken; got != 2 {
		t.Fatalf("proof, planning and publication took %d samples, want the proof's and the publication's", got)
	}
	if !c.sampler.LastSampleStarted().After(proof.SampledAt) {
		t.Fatal("the ticket was completed without a sample of its own")
	}
	if got := routedFingerprint(t, f); got != proof.Fingerprint {
		t.Fatalf("published %s, the edit is %s", got, proof.Fingerprint)
	}
}

func TestPlanningSampleIsRefusedOnceTheCheckoutMayHaveLeftIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		move func(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator, l *CheckoutLifecycle)
	}{
		{"an edit the watcher reported", func(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator, _ *CheckoutLifecycle) {
			builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc LaterHelper() {}\n")
			c.noteFilesystemChange([]string{filepath.Join(f.worktree, "helper.go")})
		}},
		{"a directory moved in, reported without its files", func(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator, _ *CheckoutLifecycle) {
			outside := filepath.Join(t.TempDir(), "moved")
			if err := os.Mkdir(outside, 0o755); err != nil {
				t.Fatal(err)
			}
			builderWriteFile(t, outside, "moved.go", "package moved\n")
			inside := filepath.Join(f.worktree, "moved")
			if err := os.Rename(outside, inside); err != nil {
				t.Fatal(err)
			}
			c.noteFilesystemChange([]string{inside})
		}},
		{"a change without a path", func(_ *testing.T, _ *coordinatorFixture, c *CheckoutCoordinator, _ *CheckoutLifecycle) {
			c.noteFilesystemChange(nil)
		}},
		{"a late signal", func(_ *testing.T, _ *coordinatorFixture, c *CheckoutCoordinator, _ *CheckoutLifecycle) {
			c.Signal("test: the checkout moved")
		}},
		{"a newer ticket", func(t *testing.T, f *coordinatorFixture, _ *CheckoutCoordinator, l *CheckoutLifecycle) {
			if _, err := l.RequestBoundCheckoutRefresh(t.Context(), f.checkoutID, f.worktree); err != nil {
				t.Fatal(err)
			}
		}},
		{"a branch switch", func(t *testing.T, f *coordinatorFixture, _ *CheckoutCoordinator, _ *CheckoutLifecycle) {
			builderGit(t, f.worktree, "checkout", "-q", "-b", "planning-elsewhere")
		}},
		{"a ticket for another directory", func(t *testing.T, _ *coordinatorFixture, c *CheckoutCoordinator, _ *CheckoutLifecycle) {
			info, err := os.Stat(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			c.refreshMu.Lock()
			for _, request := range c.refreshWaiters {
				request.rootInfo = info
			}
			c.refreshMu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			proof := refusedProof(t, f, l)
			admitAfterProof(t, f, l, proof)
			if _, ok := c.planningSample(t.Context()); !ok {
				t.Fatal("the proof's sample was refused before anything moved")
			}
			tc.move(t, f, c, l)
			if _, ok := c.planningSample(t.Context()); ok {
				t.Fatal("the proof's sample was still planned with")
			}
		})
	}
}

// The lent sample is bound to the directory and the incarnation the proof read.
func TestPlanningBoundNeedsTheProvenCheckout(t *testing.T) {
	f, _, l := newCheckoutMutationFixture(t)
	proof := refusedProof(t, f, l)
	info, err := checkoutRootFileInfo(f.worktree)
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	same := store_sqlite.Checkout{CheckoutID: f.checkoutID, Incarnation: proof.Incarnation}
	if bound := proof.planningBound(same, info); bound.IsZero() || bound.Before(proof.Since) {
		t.Fatalf("bound %v, want the sample's start after the request arrived at %v", bound, proof.Since)
	}
	if !proof.planningBound(same, other).IsZero() {
		t.Error("a replaced root kept the lent sample")
	}
	replaced := same
	replaced.Incarnation = "another"
	if !proof.planningBound(replaced, info).IsZero() {
		t.Error("another incarnation kept the lent sample")
	}
	var none *CheckoutFreshProof
	if !none.planningBound(same, info).IsZero() {
		t.Error("a ticket without a proof got a planning bound")
	}
}

// An edit no event has reported when the cycle plans is found by the build's
// fence: the older state must not complete the ticket.
func TestPlanningOnALentSampleNeverCompletesWithAnUnreportedEdit(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	proof := refusedProof(t, f, l)
	ticket := admitAfterProof(t, f, l, proof)
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc UnreportedHelper() {}\n")
	c.cycle(t.Context())
	select {
	case result := <-ticket.Ticket.Done:
		if result.Err == nil {
			t.Fatalf("a state the checkout had left completed the ticket: %+v", result)
		}
	default:
		// Still owed: the next cycle publishes the newer state and tells the
		// ticket its own was superseded.
		c.cycle(t.Context())
		if result := awaitCheckoutRefresh(t, ticket); !errors.Is(result.Err, ErrCheckoutRefreshSuperseded) {
			t.Fatalf("the ticket of the left state = %+v, want superseded", result)
		}
	}
	bound, err := l.RequestBoundCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
	if err != nil {
		t.Fatal(err)
	}
	c.cycle(t.Context())
	if result := awaitCheckoutRefresh(t, bound); result.Err != nil {
		t.Fatal(result.Err)
	}
	again, err := l.ProveCheckoutFresh(t.Context(), f.checkoutID, f.worktree)
	if err != nil || !again.Fresh || again.Fingerprint == proof.Fingerprint {
		t.Fatalf("the newer edit is not the published one: %+v err=%v", again, err)
	}
}

// A cycle that finds the lent sample already published builds nothing, so no
// fence sees a newer edit. Its completion sample does, and has to wake the
// cycle that publishes it.
func TestPlanningOnALentSampleWakesACycleWhenNothingWasBuilt(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	proof := refusedProof(t, f, l)
	if out := c.reconcile(t.Context()); out.Err != nil || routedFingerprint(t, f) != proof.Fingerprint {
		t.Fatalf("the edit was not published ahead of the ticket: %+v", out)
	}
	ticket := admitAfterProof(t, f, l, proof)
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc AfterSettleHelper() {}\n")
	c.cycle(t.Context())
	select {
	case result := <-ticket.Ticket.Done:
		t.Fatalf("the ticket was answered by a state the checkout had left: %+v", result)
	default:
	}
	c.mu.Lock()
	reason := c.reason
	c.mu.Unlock()
	if reason != "the working tree moved past the sample a refresh was planned with" {
		t.Fatalf("nothing woke the next cycle; last reason %q", reason)
	}
	c.cycle(t.Context())
	if result := awaitCheckoutRefresh(t, ticket); !errors.Is(result.Err, ErrCheckoutRefreshSuperseded) {
		t.Fatalf("the ticket of the left state = %+v, want superseded", result)
	}
}

// A background fold may replace the routed chain by an equal generation while
// a ticket waits. The ticket settles on the folded one without another build.
func TestPlanningOnALentSampleSettlesOnAFoldedChain(t *testing.T) {
	f, c, l, _ := runningChainFixture(t, CheckoutCoordinatorConfig{Retain: 1})
	reports := observeCompactions(c)
	for k := 1; k < dirtyChainCompactionDepth; k++ {
		chainTicketEdit(t, f, l, k)
	}
	chainEditIsland(t, f, dirtyChainCompactionDepth)
	proof, err := l.ProveCheckoutFresh(WithFreshRequestArrival(t.Context(), time.Now()), f.checkoutID, f.worktree)
	if err != nil || !proof.ReusableSample() {
		t.Fatalf("the last edit was not refused with a reusable sample: %+v err=%v", proof, err)
	}
	if result := awaitCheckoutRefresh(t, admitAfterProof(t, f, l, proof)); result.Err != nil {
		t.Fatal(result.Err)
	}
	// This one is admitted on the same proof while the fold runs or right
	// after it.
	late := admitAfterProof(t, f, l, proof)
	if report := awaitCompaction(t, reports); report.Outcome != dirtyChainCompactionFlipped && !report.Canceled {
		t.Fatalf("compaction = %+v", report)
	}
	if result := awaitCheckoutRefresh(t, late); result.Err != nil || !result.Reindexed {
		t.Fatalf("the late ticket = %+v", result)
	}
	if got := routedFingerprint(t, f); got != proof.Fingerprint {
		t.Fatalf("routed %s, the checkout holds %s", got, proof.Fingerprint)
	}
}
