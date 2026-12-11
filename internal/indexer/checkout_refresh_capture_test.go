package indexer

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/gitstate"
)

// shortenCheckoutRefreshCapture lowers the admission budget for one test.
// Checkout tests never run in parallel, and the coordinator loop never reads
// the budget, so the swap is not observed by any other goroutine.
func shortenCheckoutRefreshCapture(t *testing.T, d time.Duration) {
	t.Helper()
	previous := checkoutRefreshCaptureTimeout
	checkoutRefreshCaptureTimeout = d
	t.Cleanup(func() { checkoutRefreshCaptureTimeout = previous })
}

// blockingRefreshSample stands in for a dirty-tree fingerprint that outlives
// any budget: it returns only when its context ends, wrapping the context
// error the way the git sampler does.
func blockingRefreshSample(calls *atomic.Int32) func(context.Context, time.Time) (gitstate.DirtySnapshot, time.Time, error) {
	return func(ctx context.Context, _ time.Time) (gitstate.DirtySnapshot, time.Time, error) {
		calls.Add(1)
		<-ctx.Done()
		return gitstate.DirtySnapshot{}, time.Time{}, fmt.Errorf("gitstate: dirty fingerprint: %w", ctx.Err())
	}
}

// An explicit checkout refresh whose first working-copy fingerprint takes
// longer than the capture budget still hands the caller a receipt: a pending
// ticket that the coordinator's next publication completes.
func TestCheckoutRefreshSlowFirstFingerprintStillIssuesReceipt(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	shortenCheckoutRefreshCapture(t, 500*time.Millisecond)
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc SlowFingerprintHelper() {}\n")

	var calls atomic.Int32
	original := c.refreshSample
	c.refreshSample = blockingRefreshSample(&calls)
	started := time.Now()
	ticket, err := l.RequestCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
	elapsed := time.Since(started)
	c.refreshSample = original
	if err != nil {
		t.Fatalf("slow first fingerprint left the caller without a receipt: %v", err)
	}
	if limit := testTimingSlack(2 * checkoutRefreshCaptureTimeout); elapsed >= limit {
		t.Fatalf("receipt took %s, want under %s", elapsed, limit)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("admission sampled the working copy %d times, want 1", n)
	}
	if ticket == nil || ticket.CheckoutID != f.checkoutID || ticket.Root != f.worktree || ticket.Ticket == nil || ticket.Ticket.Generation == 0 {
		t.Fatalf("incorrect receipt identity: %+v", ticket)
	}
	assertCheckoutRefreshPending(t, ticket)
	c.refreshMu.Lock()
	request := c.refreshWaiters[ticket.Ticket.Generation]
	c.refreshMu.Unlock()
	if request == nil || !request.bindAtCompletion || !request.headUnbound || request.fingerprint != "" {
		t.Fatalf("ticket is not bound to the next publication: %+v", request)
	}

	c.cycle(t.Context())
	result := awaitCheckoutRefresh(t, ticket)
	if result.Err != nil || !result.Reindexed {
		t.Fatalf("receipt did not complete with the next publication: %+v", result)
	}
	if nodes := f.store.AtGeneration(int64(result.AppliedGeneration)).FindNodesByName("SlowFingerprintHelper"); len(nodes) != 1 {
		t.Fatalf("published generation lacks the working-copy symbol: %+v", nodes)
	}
}

// The fallback is for the capture's own budget only. A caller whose deadline
// ends during the sample gets its context error, and nothing is admitted.
func TestCheckoutRefreshCallerDeadlineDuringCaptureAdmitsNothing(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	var calls atomic.Int32
	original := c.refreshSample
	c.refreshSample = blockingRefreshSample(&calls)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	ticket, err := l.RequestCheckoutRefresh(ctx, f.checkoutID, f.worktree)
	c.refreshSample = original
	if ticket != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("caller deadline: ticket=%+v err=%v, want no ticket and a deadline error", ticket, err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("admission sampled the working copy %d times, want 1", n)
	}
	c.refreshMu.Lock()
	waiters := len(c.refreshWaiters)
	c.refreshMu.Unlock()
	if waiters != 0 {
		t.Fatalf("%d tickets admitted after the caller's deadline", waiters)
	}
}
