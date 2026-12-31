package mcp

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graphview"
)

// contendedRetryWaitCap is how long an answer that only says "not yet" is held
// back while the build lane has a queue. It is a pause between retries, not a
// promise that the graph is ready: a caller told to come back does so at once,
// and with many worktrees rebuilding on few CPUs those retries took more CPU
// than the rebuilds they asked about.
const contendedRetryWaitCap = 250 * time.Millisecond

// contendedRetryWaitPoll is how often a held read looks at its route.
const contendedRetryWaitPoll = 25 * time.Millisecond

// contendedRetryWaitMargin is what the wait leaves of the request's deadline.
const contendedRetryWaitMargin = time.Second

// contendedRetryWaiters bounds the calls held back at the same time. They hold
// no dispatch slot, so the dispatch capacity does not bound them; one more
// call is answered at once.
var contendedRetryWaiters = make(chan struct{}, 64)

// beginContendedRetryWait reports whether an answer about the checkout may be
// held back. It may only while builds are queued behind the one that holds the
// lane and the checkout is live: otherwise nothing competes with a retry, and
// the answer goes out at once. A true result must be followed by end.
func (s *Server) beginContendedRetryWait(ctx context.Context, checkoutID string) (end func(), ok bool) {
	if deadline, bounded := ctx.Deadline(); bounded && time.Until(deadline) < contendedRetryWaitCap+contendedRetryWaitMargin {
		return nil, false
	}
	contended := s.lifecycle.RouteBuildContended
	if s.routeBuildContended != nil {
		contended = s.routeBuildContended
	}
	if !contended(checkoutID) {
		return nil, false
	}
	select {
	case contendedRetryWaiters <- struct{}{}:
		return func() { <-contendedRetryWaiters }, true
	default:
		return nil, false
	}
}

// awaitReadRoute holds back the refusal of a read whose explicitly selected
// worktree is not routed yet, and answers the read if the route becomes ready
// meanwhile. The wait gives the request's dispatch slot back, so waiting reads
// never keep another call out, and takes a new one before the read works.
func (s *Server) awaitReadRoute(
	ctx context.Context,
	selector graphview.Selector,
	policy requestViewPolicy,
	view *requestView,
	err error,
) (*requestView, error) {
	if policy.awaitRoute || policy.freshness.requested() || policy.freshness.hasDeadline ||
		selector.Kind != graphview.SelectorWorktree || graphview.CodeOf(err) != graphview.CodeViewBuilding {
		return view, err
	}
	checkoutID := selector.CheckoutID
	if checkoutID == "" {
		checkout, lookupErr := s.registeredWorktreeSelector(ctx, selector)
		if lookupErr != nil {
			return view, err
		}
		checkoutID = checkout.CheckoutID
	}
	end, ok := s.beginContendedRetryWait(ctx, checkoutID)
	if !ok {
		return view, err
	}
	defer end()
	resume := daemon.PauseMCPDispatch(ctx)
	if !s.checkoutRoutedWithin(ctx, checkoutID, contendedRetryWaitCap) || resume() != nil {
		return view, err
	}
	view.close()
	return s.selectRequestView(ctx, selector, policy)
}

// checkoutRoutedWithin reports whether the checkout's route became ready
// before limit passed.
func (s *Server) checkoutRoutedWithin(ctx context.Context, checkoutID string, limit time.Duration) bool {
	end := time.NewTimer(limit)
	defer end.Stop()
	poll := time.NewTicker(contendedRetryWaitPoll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-end.C:
			return false
		case <-poll.C:
		}
		route, found, err := s.materializer.Catalog.GetCheckoutRoute(ctx, checkoutID)
		if err != nil {
			return false
		}
		if found && graphview.RouteReady(route) {
			return true
		}
	}
}

// awaitPendingBatchStatus holds back a status reply that would only repeat
// that a worktree batch is on disk and its graph still pending. It returns as
// soon as the graph is published, and reports whether it waited, so that the
// caller reads the status again. What is left of the call is light, so the
// dispatch slot is not taken back.
func (s *Server) awaitPendingBatchStatus(ctx context.Context, receipt batchTransactionReceipt) bool {
	if receipt.CheckoutID == "" || receipt.Status != "committed" || receipt.DiskStatus != "committed" || receipt.GraphStatus != "pending" {
		return false
	}
	end, ok := s.beginContendedRetryWait(ctx, receipt.CheckoutID)
	if !ok {
		return false
	}
	defer end()
	daemon.ReleaseMCPDispatchSlot(ctx)
	waitCtx, cancel := context.WithTimeout(ctx, contendedRetryWaitCap)
	defer cancel()
	select {
	case <-s.batchReceiptsPublished(waitCtx, receipt.Files):
	case <-waitCtx.Done():
	}
	return true
}
