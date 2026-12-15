package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graphview"
)

// markWorktreeRouteBehind runs after the handler, when a refresh admitted
// during the read is visible. The leased route still identifies the snapshot
// that answered. Pending checkout projections have their own source checks.
func (s *Server) markWorktreeRouteBehind(ctx context.Context, view *requestView) {
	if view == nil || view.kind != requestViewKindWorktree || view.rider == nil ||
		view.answerIdentity == nil || s.requestIsMutationFromContext(ctx) ||
		!s.lifecycle.CheckoutRouteBehind(view.rider.CheckoutID, view.viewRoot, view.answerIdentity.sourceFingerprint) {
		return
	}
	view.mu.Lock()
	defer view.mu.Unlock()
	view.checkoutRouteBehind = true
	if view.rider.Exact {
		_ = view.rider.MarkFallback(view.rider.ActualView, graphview.CodeViewBuilding)
	}
	view.degraded = append(view.degraded, graphview.CapabilityStatus{
		Capability: graphview.CapSyntaxGraph,
		State:      graphview.StateIncomplete,
	})
	if view.freshness != nil && view.freshness.fresh {
		outcome := *view.freshness
		outcome.fresh, outcome.reason = false, graphview.CodeViewBuilding
		view.freshness = &outcome
	}
}
