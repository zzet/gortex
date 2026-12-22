package mcp

import "github.com/zzet/gortex/internal/graphview"

// coherenceRider is the rider a routed request carries: exact, and naming the
// checkout it was routed to.
func coherenceRider(checkoutID string) *graphview.ViewRider {
	actual := "worktree:" + checkoutID
	return &graphview.ViewRider{
		RequestedView: actual,
		ActualView:    actual,
		CheckoutID:    checkoutID,
		Exact:         true,
	}
}
