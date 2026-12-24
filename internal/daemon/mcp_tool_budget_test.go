package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestToolBudgetTable(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		want MCPToolBudget
	}{
		{"index_repository", nil, MCPToolBudgetLong},
		{"reindex_repository", nil, MCPToolBudgetLong},
		// It answers "accepted" before its deadline and indexes on.
		{"track_repository", nil, MCPToolBudgetDefault},
		{"enrich_churn", nil, MCPToolBudgetLong},
		{"enrich_releases", nil, MCPToolBudgetLong},
		{"reconcile_checkouts", nil, MCPToolBudgetLong},
		{"set_primary_checkout", nil, MCPToolBudgetLong},
		{"untrack_repository", nil, MCPToolBudgetLong},
		{"generate_wiki", nil, MCPToolBudgetLong},
		{"generate_docs", nil, MCPToolBudgetLong},
		{"export_graph", nil, MCPToolBudgetLong},
		{"find_clones", nil, MCPToolBudgetLong},
		{"run_inspections", nil, MCPToolBudgetLong},
		{"audit_health", nil, MCPToolBudgetLong},
		{"ask", nil, MCPToolBudgetLong},
		{"critique_review", nil, MCPToolBudgetLong},
		{"analyze", map[string]any{"kind": "dead_code"}, MCPToolBudgetLong},
		{"analyze", map[string]any{"kind": "sast"}, MCPToolBudgetLong},
		{"analyze", map[string]any{"kind": "health_score"}, MCPToolBudgetLong},
		{"analyze", map[string]any{"kind": "retrieval_log"}, MCPToolBudgetDefault},
		{"analyze", nil, MCPToolBudgetDefault},
		{"search_symbols", map[string]any{"assist": "deep"}, MCPToolBudgetLong},
		{"search_symbols", map[string]any{"assist": "on"}, MCPToolBudgetDefault},
		{"review", map[string]any{"use_llm": true}, MCPToolBudgetLong},
		{"review", map[string]any{"use_llm": false}, MCPToolBudgetDefault},
		{"review_pack", map[string]any{"use_llm": "true"}, MCPToolBudgetLong},
		{"triage_prs", map[string]any{"use_llm": true}, MCPToolBudgetLong},
		{"triage_prs", nil, MCPToolBudgetDefault},
		{"find_usages", nil, MCPToolBudgetDefault},
		{"edit_file", nil, MCPToolBudgetDefault},
		{"get_architecture", nil, MCPToolBudgetDefault},
		{"detect_changes", nil, MCPToolBudgetDefault},
	}
	for _, tc := range cases {
		if got := ToolBudget(tc.name, tc.args); got != tc.want {
			t.Errorf("ToolBudget(%s, %v) = %s, want %s", tc.name, tc.args, got, tc.want)
		}
	}
}

// A long tool must exist in the dispatch catalogue, so a rename cannot drop a
// tool out of the class without a failing test.
func TestLongBudgetToolsAreCatalogued(t *testing.T) {
	for _, name := range LongBudgetTools() {
		if _, known := ToolDispatchClass(name); !known {
			t.Errorf("long-budget tool %q is not in the dispatch catalogue", name)
		}
	}
}

func TestLongToolCallTimeoutEnv(t *testing.T) {
	cases := []struct {
		raw  string
		want time.Duration
	}{
		{"", DefaultMCPLongToolCallTimeout},
		{"90s", 90 * time.Second},
		{"off", 0},
		{"0", 0},
		{"soon", DefaultMCPLongToolCallTimeout},
		{"-5m", DefaultMCPLongToolCallTimeout},
	}
	for _, tc := range cases {
		t.Setenv(MCPLongToolCallTimeoutEnv, tc.raw)
		if got := MCPLongToolCallTimeout(); got != tc.want {
			t.Errorf("%s=%q: got %s, want %s", MCPLongToolCallTimeoutEnv, tc.raw, got, tc.want)
		}
	}
}

func TestMCPToolCallBudget(t *testing.T) {
	t.Setenv(MCPLongToolCallTimeoutEnv, "")
	if got := MCPToolCallBudget(MCPToolBudgetDefault, time.Minute); got != time.Minute {
		t.Fatalf("default class = %s, want 1m", got)
	}
	if got := MCPToolCallBudget(MCPToolBudgetLong, time.Minute); got != DefaultMCPLongToolCallTimeout {
		t.Fatalf("long class = %s, want %s", got, DefaultMCPLongToolCallTimeout)
	}
	if got := MCPToolCallBudget(MCPToolBudgetLong, 0); got != 0 {
		t.Fatalf("long class with an unbounded default = %s, want unbounded", got)
	}
	t.Setenv(MCPLongToolCallTimeoutEnv, "10s")
	if got := MCPToolCallBudget(MCPToolBudgetLong, time.Minute); got != time.Minute {
		t.Fatalf("long budget below the default = %s, want the default", got)
	}
	t.Setenv(MCPLongToolCallTimeoutEnv, "off")
	if got := MCPToolCallBudget(MCPToolBudgetLong, time.Minute); got != 0 {
		t.Fatalf("long budget off = %s, want unbounded", got)
	}
}

func budgetTestReply(frame []byte) []byte {
	var envelope mcpRequestEnvelope
	_ = json.Unmarshal(frame, &envelope)
	return []byte(`{"jsonrpc":"2.0","id":` + string(envelope.ID) + `,"result":{"content":[]}}`)
}

func TestLaunchRequestLongToolOutlivesDefaultBudget(t *testing.T) {
	t.Setenv(MCPLongToolCallTimeoutEnv, "400ms")
	conn, reader, _ := startMCPConnectionTest(t, 50*time.Millisecond, func(ctx context.Context, frame []byte) ([]byte, error) {
		select {
		case <-time.After(150 * time.Millisecond):
			return budgetTestReply(frame), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	writeMCPTestFrame(t, conn, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"generate_wiki","arguments":{}}}`)
	response := readMCPTestResponse(t, conn, reader)
	if response.Error != nil {
		t.Fatalf("long tool was cut at the default budget: %#v", response.Error)
	}
}

// The admin tool has a long lifetime, but a client cancellation must still
// reach the in-flight call and return an unknown-delivery outcome.
func TestLaunchRequestLongAdminStillHonorsClientCancellation(t *testing.T) {
	const defaultBudget = 50 * time.Millisecond
	t.Setenv(MCPLongToolCallTimeoutEnv, "5s")
	for _, tool := range []string{"set_primary_checkout", "untrack_repository", "reconcile_checkouts"} {
		t.Run(tool, func(t *testing.T) {
			started := make(chan time.Duration, 1)
			canceled := make(chan error, 1)
			conn, reader, _ := startMCPConnectionTest(t, defaultBudget, func(ctx context.Context, _ []byte) ([]byte, error) {
				deadline, _ := ctx.Deadline()
				started <- time.Until(deadline)
				<-ctx.Done()
				canceled <- ctx.Err()
				return nil, ctx.Err()
			})
			frame := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":{}}}`, tool)
			writeMCPTestFrame(t, conn, frame)
			select {
			case remaining := <-started:
				if remaining <= defaultBudget {
					t.Fatalf("admin call has %s remaining, want more than %s", remaining, defaultBudget)
				}
			case <-time.After(time.Second):
				t.Fatal("admin call did not start")
			}
			writeMCPTestFrame(t, conn, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1,"reason":"test"}}`)
			response := readMCPTestResponse(t, conn, reader)
			if string(response.ID) != "1" || response.Error == nil || response.Error.Code != mcpRequestCancelledCode ||
				response.Error.Data["delivery_unknown"] != true || response.Error.Data["retryable"] != false {
				t.Fatalf("admin cancellation response = %#v", response)
			}
			select {
			case err := <-canceled:
				if err != context.Canceled {
					t.Fatalf("admin dispatcher ended with %v, want cancellation", err)
				}
			case <-time.After(time.Second):
				t.Fatal("admin dispatcher did not observe cancellation")
			}
		})
	}
}

func TestLaunchRequestFastToolKeepsDefaultBudget(t *testing.T) {
	t.Setenv(MCPLongToolCallTimeoutEnv, "400ms")
	conn, reader, _ := startMCPConnectionTest(t, 50*time.Millisecond, func(ctx context.Context, frame []byte) ([]byte, error) {
		select {
		case <-time.After(150 * time.Millisecond):
			return budgetTestReply(frame), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	writeMCPTestFrame(t, conn, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"find_usages","arguments":{}}}`)
	response := readMCPTestResponse(t, conn, reader)
	if response.Error == nil || response.Error.Code != mcpRequestTimeoutCode {
		t.Fatalf("fast tool response = %#v, want timeout", response.Error)
	}
	if response.Error.Data["deadline_ms"] != float64(50) {
		t.Fatalf("fast tool deadline_ms = %v, want 50", response.Error.Data["deadline_ms"])
	}
}

func TestLaunchRequestDeadlineReportsRequestBudget(t *testing.T) {
	t.Setenv(MCPLongToolCallTimeoutEnv, "300ms")
	conn, reader, _ := startMCPConnectionTest(t, 50*time.Millisecond, func(ctx context.Context, _ []byte) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	writeMCPTestFrame(t, conn, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"reconcile_checkouts","arguments":{}}}`)
	response := readMCPTestResponse(t, conn, reader)
	if response.Error == nil || response.Error.Code != mcpRequestTimeoutCode {
		t.Fatalf("response = %#v, want timeout", response.Error)
	}
	if response.Error.Data["deadline_ms"] != float64(300) {
		t.Fatalf("deadline_ms = %v, want the long budget 300", response.Error.Data["deadline_ms"])
	}
}

// budgetLoweringClassifier stands in for the product dispatcher: it lowers a
// facade name to a long budget the wire name alone would not get.
type budgetLoweringClassifier struct{}

func (budgetLoweringClassifier) DispatchClass(string, map[string]any) MCPDispatchClass {
	return MCPDispatchMutating
}

func (budgetLoweringClassifier) ToolBudget(name string, arguments map[string]any) MCPToolBudget {
	if name == "workspace_admin" && arguments["operation"] == "reindex" {
		return MCPToolBudgetLong
	}
	return MCPToolBudgetDefault
}

func TestLaunchRequestUsesDispatcherBudgetLowering(t *testing.T) {
	t.Setenv(MCPLongToolCallTimeoutEnv, "400ms")
	conn, reader, _ := startMCPConnectionWithHooksTest(t, 50*time.Millisecond, func(ctx context.Context, frame []byte) ([]byte, error) {
		select {
		case <-time.After(150 * time.Millisecond):
			return budgetTestReply(frame), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}, &mcpConnectionHooks{classify: budgetLoweringClassifier{}})
	writeMCPTestFrame(t, conn, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"workspace_admin","arguments":{"operation":"reindex"}}}`)
	if response := readMCPTestResponse(t, conn, reader); response.Error != nil {
		t.Fatalf("lowered long call was cut at the default budget: %#v", response.Error)
	}
}

func TestPrepareDispatchContextCarriesToolBudget(t *testing.T) {
	var envelope mcpRequestEnvelope
	if err := json.Unmarshal([]byte(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"analyze","arguments":{"kind":"clusters"}}}`), &envelope); err != nil {
		t.Fatal(err)
	}
	info := mcpDispatchRequestForContext(prepareMCPDispatchContext(t.Context(), "s", envelope, nil))
	if info.tool != "analyze" || info.budget != MCPToolBudgetLong || info.received.IsZero() {
		t.Fatalf("prepared info = %+v, want analyze/long with a receive time", info)
	}
}

func TestDaemonRefusalReachesOutcomeSink(t *testing.T) {
	var mu sync.Mutex
	var got []MCPToolOutcome
	SetMCPToolOutcomeSink(func(outcome MCPToolOutcome) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, outcome)
	})
	t.Cleanup(func() { SetMCPToolOutcomeSink(nil) })

	ctx := withMCPDispatchRequest(t.Context(), mcpDispatchRequestInfo{tool: "budget_sink_probe", budget: MCPToolBudgetLong, session: "s", received: time.Now()})
	reportRefusedMCPToolCall(ctx)
	reportRefusedMCPToolCall(withMCPDispatchRequest(t.Context(), mcpDispatchRequestInfo{session: "protocol"}))

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].Tool != "budget_sink_probe" || got[0].Outcome != MCPToolOutcomeRefused || got[0].Budget != MCPToolBudgetLong {
		t.Fatalf("sink saw %+v, want one refused long budget_sink_probe", got)
	}
}

// TestLongMutatingCallDoesNotTakeReserve: two long mutating calls may run for
// minutes. They must not hold the slots reserved for edits, so with readers
// filling every slot they can reach, an edit is still admitted at once.
func TestLongMutatingCallDoesNotTakeReserve(t *testing.T) {
	pool := testDispatchPool(8)
	for i := range 2 {
		session := fmt.Sprintf("long-%d", i)
		ctx := withMCPDispatchRequest(withMCPDispatchQueueWait(t.Context(), 0), mcpDispatchRequestInfo{
			class: MCPDispatchMutating, session: session, tool: "generate_wiki", budget: MCPToolBudgetLong,
		})
		grant, err := pool.acquire(ctx, MCPDispatchMutating, session)
		if err != nil {
			t.Fatalf("long mutating call %d: %v", i, err)
		}
		t.Cleanup(grant.complete)
	}
	readers := 0
	for i := range cap(pool.slots) {
		ctx := withMCPDispatchQueueWait(t.Context(), 0)
		grant, err := pool.acquire(ctx, MCPDispatchFast, fmt.Sprintf("reader-%d", i))
		if err != nil {
			break
		}
		t.Cleanup(grant.complete)
		readers++
	}
	if want := cap(pool.slots) - pool.reserve - 2; readers != want {
		t.Fatalf("readers admitted beside two long mutating calls = %d, want %d", readers, want)
	}
	takeScheduled(t, pool, MCPDispatchMutating, "editor")
	if status := pool.snapshot(); status.ReservedSlotsUsed != 1 {
		t.Fatalf("reserved slots used = %d, want 1 (the edit only)", status.ReservedSlotsUsed)
	}
}
