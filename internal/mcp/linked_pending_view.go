package mcp

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// A checkout mutation withdraws the linked worktree's working-tree layer
// before it writes, and the route stays pending until the edit's build
// republishes. Without help, a graph read from the worktree in that window
// falls back to the primary checkout's corpus and cannot see the edit it just
// acknowledged. The withdrawn layer is still the last working tree the route
// published, so a read can compose it over the commit generation and layer
// the acknowledged edits' projections on top, which is what the route will
// publish next.

// linkedPendingReadTools are the reads admitted to the withdrawn working tree,
// by legacy tool name. Each handler binds pending projections before it reads
// (ensureProjected, bindPendingSearch or bindPendingRelationReads), so the
// edited files come from current disk bytes rather than from the withdrawn
// layer. A handler that binds none would answer pre-edit from the withdrawn
// layer while the rider says exact, so every other read keeps the labelled
// base fallback.
var linkedPendingReadTools = map[string]bool{
	"get_file_summary":    true,
	"get_editing_context": true,
	"get_symbol":          true,
	"search_symbols":      true,
	"get_callers":         true,
	"get_call_chain":      true,
	"find_usages":         true,
}

// linkedPendingReadKey carries the legacy tool name of a request whose view
// selection may serve the withdrawn working tree. It is set only when the
// request passed every request-level gate; its absence means decline.
type linkedPendingReadKey struct{}

// withdrawnRouteViewSelected runs once a read is admitted to a withdrawn
// working tree, after its stack is leased and before the handler reads. It is
// a test seam: it lets a test move the route and retire projections while the
// request holds the withdrawn stack.
var withdrawnRouteViewSelected func(ctx context.Context, checkoutID string)

// withLinkedPendingRead marks a tools/call for view selection when it may be
// served from a withdrawn working tree: an allowlisted read that asks for
// nothing only a published route can certify. A required exact or fresh
// view, a wait deadline, a freshness scope, a capability contract or an
// explicit contract consumer all keep today's selection.
func (s *Server) withLinkedPendingRead(ctx context.Context, req *mcp.CallToolRequest, tool string, freshness requestFreshness, capabilities capabilityRequest) context.Context {
	if !linkedPendingReadTools[tool] || req == nil {
		return ctx
	}
	if freshness.requireExact || freshness.requireFresh || freshness.hasDeadline || freshness.scope != "" ||
		capabilities.requireComplete || len(capabilities.required) > 0 {
		return ctx
	}
	// An optional contract consumer (every search_symbols call) binds its
	// contract section lazily and labels it itself; only an explicit one
	// needs the selected graph ancestry, as in resolveSourceRequestView.
	if contractConsumerForRequest(s.contractConsumerRequest(*req), capabilities) == contractConsumerRequired {
		return ctx
	}
	return context.WithValue(ctx, linkedPendingReadKey{}, tool)
}

func linkedPendingReadTool(ctx context.Context) string {
	tool, _ := ctx.Value(linkedPendingReadKey{}).(string)
	return tool
}

// linkedPendingRoute reports whether a route is in the window a checkout
// mutation leaves: pending, still naming its commit generation, with the
// working-tree slot withdrawn.
func linkedPendingRoute(route store_sqlite.CheckoutRoute) bool {
	return route.State == store_sqlite.RoutePending && route.CommitGenerationID > 0 && route.DirtyGenerationID == 0
}

// withdrawnRouteView serves a cwd-bound read of a linked worktree whose route
// a checkout mutation withdrew. It composes the withdrawn working tree over the
// commit generation and returns it as an exact worktree view, so the read's
// projection binding layers the acknowledged edits on top.
//
// A nil view leaves the caller's fallback in place. Admission needs all of:
// the route in the mutation's window, the coordinator's record of that exact
// withdrawal in this checkout incarnation, an allowlisted read with no
// request-level gate, and a live projection that a committed edit published in
// the checkout. The reading session need not be the one that edited: agents
// read each other's edits, and the handler projects every file it reads from
// current disk bytes whoever wrote them, so the answer is exact either way.
//
// routeMoved reports that the stack could not be pinned because the route is
// ready again; the caller may then select the published route instead.
func (s *Server) withdrawnRouteView(
	ctx context.Context,
	requested graphview.Selector,
	checkout store_sqlite.Checkout,
	route store_sqlite.CheckoutRoute,
) (view *requestView, routeMoved bool) {
	if s == nil || s.lifecycle == nil || s.materializer == nil || s.materializer.Catalog == nil {
		return nil, false
	}
	if ctx.Err() != nil || !linkedPendingRoute(route) || route.CheckoutID != checkout.CheckoutID || deferredMaterialization(ctx) {
		return nil, false
	}
	if !linkedPendingReadTools[linkedPendingReadTool(ctx)] || s.requestIsMutationFromContext(ctx) {
		return nil, false
	}
	if SessionIDFromContext(ctx) == "" || checkout.Incarnation == "" {
		return nil, false
	}
	withdrawn, found := s.lifecycle.WithdrawnWorkingTree(checkout.CheckoutID)
	if !found || withdrawn.Route != route || withdrawn.Incarnation != checkout.Incarnation {
		return nil, false
	}
	projections := s.mutationCommits.liveLinkedProjections(checkout.CheckoutID, checkout.Incarnation)
	if len(projections) == 0 {
		return nil, false
	}
	materialized, err := s.materializer.MaterializeWithdrawnCheckout(ctx, checkout.CheckoutID, route, withdrawn.DirtyGenerationID)
	if err != nil {
		current, found, routeErr := s.materializer.Catalog.GetCheckoutRoute(ctx, checkout.CheckoutID)
		return nil, routeErr == nil && found && graphview.RouteReady(current)
	}
	if !materialized.ServesWithdrawnRoute() {
		materialized.Close()
		return nil, false
	}
	if hook := withdrawnRouteViewSelected; hook != nil {
		hook(ctx, checkout.CheckoutID)
	}
	// The stack is the last state the route published, with the
	// acknowledged edits projected over it by the handler: the same regime an
	// active route serves while it rebuilds after an external change, and
	// that answer is exact too.
	rider := graphview.NewViewRider(requested)
	rider.MarkExact(requested.String())
	rider.GraphID = materialized.ID.BaseGraphID
	rider.CheckoutID = checkout.CheckoutID
	view = &requestView{
		kind:           requestViewKindWorktreePending,
		reader:         materialized.Reader,
		materialized:   materialized,
		rider:          rider,
		viewRoot:       checkout.RootPath,
		answerIdentity: s.worktreeAnswerIdentity(ctx, checkout, materialized),
	}
	switch linkedPendingReadTool(ctx) {
	case "search_symbols", "get_callers", "get_call_chain":
		view.pendingGraphProjectionKeys = make([]string, 0, len(projections))
		for _, projection := range projections {
			view.pendingGraphProjectionKeys = append(view.pendingGraphProjectionKeys, projection.key)
		}
	}
	view.bindSources(materialized.GenerationSources(), s.graph)
	return view, false
}
