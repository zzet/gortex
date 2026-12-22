//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"errors"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

func TestCancelPollChecksFirstCallThenEveryInterval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	poll := newCancelPoll(ctx)
	if poll.stop() {
		t.Fatal("live context reported stopped")
	}
	cancel()
	// The next check is cancelPollInterval calls after the first one.
	for i := 2; i <= cancelPollInterval; i++ {
		if poll.stop() {
			t.Fatalf("stop checked the context on call %d", i)
		}
	}
	if !poll.stop() {
		t.Fatal("stop missed the cancellation at the interval boundary")
	}
	if !poll.now() || !errors.Is(poll.err(), context.Canceled) {
		t.Fatalf("now/err = %v/%v", poll.now(), poll.err())
	}

	cancelled := newCancelPoll(ctx)
	if !cancelled.stop() {
		t.Fatal("an already-cancelled context must stop on the first call")
	}

	var none *cancelPoll
	if none.stop() || none.now() || none.err() != nil {
		t.Fatal("nil poll must never stop")
	}
}

// TestHeavyHandlersStopOnCancelledContext: each whole-graph handler that
// used to ignore its context must return the context's error for a call
// that has already been cancelled, instead of scanning the graph and
// producing a result nobody receives.
func TestHeavyHandlersStopOnCancelledContext(t *testing.T) {
	srv, _ := setupTestServer(t)
	addBottleneckFn(srv.graph, "c.go::F", "c.go", 1, 20)
	addBottleneckFn(srv.graph, "c.go::G", "c.go", 0, 20)
	addBottleneckCall(srv.graph, "c.go::F", "c.go::G", "c.go")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name string
		call func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error)
		args map[string]any
	}{
		{"bottlenecks", srv.handleAnalyzeBottlenecks, map[string]any{"kind": "bottlenecks"}},
		{"health_score", srv.handleAnalyzeHealthScore, map[string]any{"kind": "health_score"}},
		{"find_clones", srv.handleFindClones, nil},
		{"get_architecture", srv.handleGetArchitecture, nil},
		{"run_inspections", srv.handleRunInspections, map[string]any{"inspections": "all"}},
		{"export_graph", srv.handleExportGraph, map[string]any{"format": "cypher"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := mcplib.CallToolRequest{}
			req.Params.Arguments = tc.args
			res, err := tc.call(ctx, req)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v (result %+v), want context.Canceled", err, res)
			}
		})
	}
}
