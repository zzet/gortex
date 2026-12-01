package mcp

import (
	"context"
	"sync/atomic"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// A routed worktree request checks its route ready on one catalog read
// (materializeRequestView's gate) and MaterializeCheckout composes the stack
// from a second. A writer that withdraws the working-tree slot between the two
// (a checkout mutation's Prepare, through clearDirtySlot) left the commit
// generation alone, and the request labelled that stack exact: a symbol on
// disk came back "not found" with exact:true and nothing else in the reply.
//
// These tests move the route inside that window through the server's seam and
// pin the outcomes a request may have. A cwd binding takes the labelled
// view_building base fallback, an explicit selector is refused, and a route
// that stayed ready, or moved on to another ready state, still answers exact.
// The three tools share one selection path; each is driven through the whole
// middleware so a lane that selected its view any other way would show here.

type routeMoveAfterGate int

const (
	// routeKeptAfterGate leaves the route as the gate saw it.
	routeKeptAfterGate routeMoveAfterGate = iota
	// routeRepublishedAfterGate republishes the working-tree slot, so the
	// epoch moves but the route stays ready.
	routeRepublishedAfterGate
	// routeWithdrawnAfterGate writes what clearDirtySlot writes: no
	// working-tree slot, state pending.
	routeWithdrawnAfterGate
)

// moveRouteAfterGate arms the seam to move the worktree's route once, the
// first time a request passes the readiness gate. It returns how often the
// seam fired, so a test can prove the request reached the window at all.
func moveRouteAfterGate(t *testing.T, stack *viewStack, move routeMoveAfterGate) *atomic.Int32 {
	t.Helper()
	fired := new(atomic.Int32)
	catalog := stack.store.Catalog()
	stack.srv.viewRouteGatePassed = func(ctx context.Context, checkoutID string) {
		if checkoutID != viewTestWorktree || fired.Add(1) != 1 || move == routeKeptAfterGate {
			return
		}
		route, found, err := catalog.GetCheckoutRoute(ctx, checkoutID)
		if err != nil || !found || !graphview.RouteReady(route) {
			t.Errorf("the gate passed a route that is not ready: %+v (found=%v, err=%v)", route, found, err)
			return
		}
		flip := store_sqlite.FlipCheckoutRouteSlotRequest{
			CheckoutID:         checkoutID,
			Slot:               store_sqlite.RouteSlotDirty,
			GenerationID:       stack.dirty,
			State:              store_sqlite.RouteActive,
			ExpectedRouteEpoch: route.RouteEpoch,
		}
		if move == routeWithdrawnAfterGate {
			flip.GenerationID, flip.State = 0, store_sqlite.RoutePending
		}
		if err := catalog.FlipCheckoutRouteSlot(ctx, flip); err != nil {
			t.Errorf("move the route after the gate: %v", err)
		}
	}
	return fired
}

func TestRouteMovedAfterTheGateIsNeverServedExactFromTheCommitAlone(t *testing.T) {
	type routeCase struct {
		tool     string
		explicit bool
		move     routeMoveAfterGate
	}
	var cases []routeCase
	for _, tool := range []string{"get_symbol_source", "get_file_summary", "get_editing_context"} {
		cases = append(cases,
			routeCase{tool, false, routeWithdrawnAfterGate},
			routeCase{tool, true, routeWithdrawnAfterGate},
			routeCase{tool, false, routeKeptAfterGate},
		)
	}
	cases = append(cases,
		routeCase{"get_symbol_source", true, routeKeptAfterGate},
		routeCase{"get_symbol_source", false, routeRepublishedAfterGate},
		routeCase{"get_symbol_source", true, routeRepublishedAfterGate},
	)
	bindingName := map[bool]string{false: "session cwd", true: "worktree selector"}
	moveName := map[routeMoveAfterGate]string{
		routeKeptAfterGate:        "route kept",
		routeRepublishedAfterGate: "route republished",
		routeWithdrawnAfterGate:   "working tree withdrawn",
	}

	for _, tc := range cases {
		t.Run(tc.tool+"/"+bindingName[tc.explicit]+"/"+moveName[tc.move], func(t *testing.T) {
			stack := newViewStack(t)
			fired := moveRouteAfterGate(t, stack, tc.move)
			cwd, args := stack.worktreeRoot, map[string]any(nil)
			if tc.explicit {
				cwd, args = stack.repoRoot, worktreeViewArgs()
			}

			var (
				reached      bool
				bound        *requestView
				reader       graph.Reader
				commitLeased bool
			)
			res, err := stack.callWithView(t, cwd, tc.tool, args, func(ctx context.Context) (*mcplib.CallToolResult, error) {
				reached = true
				bound = requestViewFromContext(ctx)
				reader = stack.srv.readerFor(ctx)
				commitLeased = stack.leases.InUse(stack.commit)
				return mcplib.NewToolResultText(`{"ok":true}`), nil
			})
			if err != nil {
				t.Fatalf("call: %v", err)
			}
			if fired.Load() == 0 {
				t.Fatal("the request never reached the window between the gate and materialization; nothing was tested")
			}
			if tc.move == routeWithdrawnAfterGate && bound != nil && bound.materialized != nil &&
				bound.rider != nil && bound.rider.Exact {
				t.Fatalf("a route withdrawn after the gate was served exact from a %d-layer stack (the commit generation alone)",
					len(bound.materialized.ID.Layers))
			}

			switch {
			case tc.move != routeWithdrawnAfterGate:
				if res.IsError {
					t.Fatalf("a ready route was refused: %s", viewResultText(t, res))
				}
				rider := resultFreshness(t, res)
				if rider["exact"] != true || rider["actual_view"] != "worktree:"+viewTestWorktree {
					t.Errorf("rider = %v, want an exact worktree:%s answer", rider, viewTestWorktree)
				}
				if _, present := rider["fallback_reason"]; present {
					t.Errorf("a ready route carries a fallback reason: %v", rider)
				}
				if bound == nil || !bound.materialized.ServesReadyRoute() {
					t.Error("the request did not read through a view of a ready route")
				}
				if !hasNode(reader, "repo/keep.go::Dirty") {
					t.Error("the working-tree generation's symbol is not visible on a ready route")
				}
				if !commitLeased {
					t.Error("the served view holds no lease on its commit generation, so the lease probe below proves nothing")
				}
			case tc.explicit:
				assertToolError(t, res, graphview.CodeViewBuilding)
				if reached {
					t.Error("an explicit worktree selector reached the handler instead of being refused")
				}
			default:
				if res.IsError {
					t.Fatalf("a cwd-bound read was refused instead of falling back: %s", viewResultText(t, res))
				}
				rider := resultFreshness(t, res)
				if rider["exact"] != false || rider["fallback_reason"] != graphview.CodeViewBuilding ||
					rider["actual_view"] != string(graphview.SelectorBase) {
					t.Errorf("rider = %v, want exact:false, fallback_reason %q, actual_view %q",
						rider, graphview.CodeViewBuilding, graphview.SelectorBase)
				}
				if bound == nil || bound.materialized != nil {
					t.Error("the fallback still carries a materialized checkout stack")
				}
				if !hasNode(reader, "repo/edit.go::Old") {
					t.Error("the fallback did not land on the base corpus")
				}
				if commitLeased {
					t.Error("the commit-only stack the request discarded still holds its lease")
				}
			}
		})
	}
}
