package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graphview"
)

// markWorktreeRouteBehind runs after the handler, when a refresh admitted
// during the read is visible. The leased route still identifies the snapshot
// that answered. Whole-checkout reads of a withdrawn route also need the
// projection evidence selected by their handler; admission alone only proves
// that the projections were available before the handler started.
func (s *Server) markWorktreeRouteBehind(ctx context.Context, tool string, view *requestView) {
	if view == nil || view.rider == nil || s.facades.mutatesSource(tool) {
		return
	}
	switch view.kind {
	case requestViewKindWorktree:
		if view.answerIdentity == nil ||
			!s.lifecycle.CheckoutRouteBehind(view.rider.CheckoutID, view.viewRoot, view.answerIdentity.sourceFingerprint) {
			return
		}
	case requestViewKindWorktreePending:
		if boundPendingGraphProjections(ctx, view.pendingGraphProjectionKeys) {
			return
		}
	default:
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

// boundPendingGraphProjections checks only the handler's retained evidence.
// A projection can retire after the view was pinned, while the pinned store
// continues to serve the pre-edit bytes that projection masked.
func boundPendingGraphProjections(ctx context.Context, keys []string) bool {
	if len(keys) == 0 {
		return true // Scoped file handlers check their target's current source.
	}
	facts, _ := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	if facts == nil {
		return false
	}
	facts.mu.RLock()
	defer facts.mu.RUnlock()
	for _, key := range keys {
		if facts.entries[key] == nil {
			return false
		}
	}
	return len(facts.deferredFiles) == 0
}
