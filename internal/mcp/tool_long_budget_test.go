package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/progress"
)

func budgetRequest(name string, args map[string]any) mcplib.CallToolRequest {
	return mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: name, Arguments: args}}
}

func slowBudgetHandler(d time.Duration) func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	return func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		select {
		case <-time.After(d):
			return mcplib.NewToolResultText("done"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// TestBoundToolHandlerLongBudget: a long-class tool outlives the default
// firewall bound; a default-class tool with the same handler is still cut.
func TestBoundToolHandlerLongBudget(t *testing.T) {
	t.Setenv(daemon.MCPLongToolCallTimeoutEnv, "2s")
	srv, _ := setupTestServer(t)
	srv.ToolCallTimeout = 100 * time.Millisecond

	res, err := srv.runBoundToolHandler(context.Background(), budgetRequest("generate_wiki", nil), slowBudgetHandler(400*time.Millisecond))
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.False(t, res.IsError, "long-class call was cut at the default bound: %s", toolText(res))

	res, err = srv.runBoundToolHandler(context.Background(), budgetRequest("find_usages", nil), slowBudgetHandler(400*time.Millisecond))
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.True(t, res.IsError)
	assert.Contains(t, toolText(res), "deadline")
}

// TestFastToolKeepsSixtySeconds: without any override, default-class tools
// keep the 60 s bound and long-class tools get 15 minutes.
func TestFastToolKeepsSixtySeconds(t *testing.T) {
	t.Setenv(ToolCallTimeoutEnv, "")
	t.Setenv(daemon.MCPLongToolCallTimeoutEnv, "")
	srv := &Server{}
	budget := func(name string) time.Duration {
		return toolCallBudgetTimeout(withToolCallBudget(context.Background(), srv.ToolBudget(name, nil)), srv.toolCallTimeout())
	}
	assert.Equal(t, DefaultToolCallTimeout, budget("find_usages"))
	assert.Equal(t, DefaultToolCallTimeout, budget("edit_file"))
	assert.Equal(t, daemon.DefaultMCPLongToolCallTimeout, budget("generate_wiki"))
	assert.Equal(t, daemon.DefaultMCPLongToolCallTimeout, budget("reconcile_checkouts"))
	// Resources and prompts carry no budget class and keep the default.
	assert.Equal(t, DefaultToolCallTimeout, toolCallBudgetTimeout(context.Background(), srv.toolCallTimeout()))
}

// TestFacadeCallsShareLegacyBudget: a facade call is bounded like the legacy
// tool it lowers to.
func TestFacadeCallsShareLegacyBudget(t *testing.T) {
	srv, _ := setupTestServer(t)
	cases := []struct {
		name string
		args map[string]any
		want daemon.MCPToolBudget
	}{
		{"workspace_admin", map[string]any{"operation": "reindex"}, daemon.MCPToolBudgetLong},
		{"workspace_admin", map[string]any{"operation": "untrack"}, daemon.MCPToolBudgetLong},
		{"workspace_admin", map[string]any{"operation": "track"}, daemon.MCPToolBudgetDefault},
		{"workspace_admin", map[string]any{"operation": "save_scope"}, daemon.MCPToolBudgetDefault},
		{"analyze", map[string]any{"kind": "dead_code"}, daemon.MCPToolBudgetLong},
		{"analyze", map[string]any{"kind": "clones"}, daemon.MCPToolBudgetLong},
		{"analyze", map[string]any{"kind": "health"}, daemon.MCPToolBudgetLong},
		{"analyze", map[string]any{"options": map[string]any{"kind": "inspections"}}, daemon.MCPToolBudgetLong},
		{"analyze", map[string]any{"kind": "dead_code", "options": map[string]any{"kind": "retrieval_log"}}, daemon.MCPToolBudgetLong},
		{"analyze", map[string]any{"kind": "processes"}, daemon.MCPToolBudgetDefault},
		{"analyze", map[string]any{"kind": "retrieval_log"}, daemon.MCPToolBudgetDefault},
		{"review", map[string]any{"operation": "critique"}, daemon.MCPToolBudgetLong},
		{"review", map[string]any{"operation": "diff_context"}, daemon.MCPToolBudgetDefault},
		{"review", map[string]any{"operation": "pack", "options": map[string]any{"use_llm": true}}, daemon.MCPToolBudgetLong},
		{"review", map[string]any{"operation": "pack", "options": map[string]any{"use_llm": true}, "use_llm": false}, daemon.MCPToolBudgetDefault},
		{"search_symbols", map[string]any{"assist": "deep"}, daemon.MCPToolBudgetLong},
		{"search", map[string]any{"operation": "symbols", "options": map[string]any{"assist": "deep"}}, daemon.MCPToolBudgetDefault},
		{"search", map[string]any{"operation": "symbols", "kind": "dead_code", "use_llm": true}, daemon.MCPToolBudgetDefault},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, srv.ToolBudget(tc.name, tc.args), "%s %v", tc.name, tc.args)
	}
}

func TestAnalyzeBudgetKindSelectionDoesNotAllocate(t *testing.T) {
	srv, _ := setupTestServer(t)
	for _, args := range []map[string]any{
		{"kind": "retrieval_log"},
		{"options": map[string]any{"kind": "inspections"}},
	} {
		allocations := testing.AllocsPerRun(100, func() {
			srv.ToolBudget("analyze", args)
		})
		assert.Zero(t, allocations, "%v", args)
	}
}

// Every analyze kind the expensive-analysis gate admits one at a time is a
// whole-graph pass, so it must also be long.
func TestExpensiveAnalyzeKindsAreLongBudget(t *testing.T) {
	for kind := range expensiveAnalyzeKinds {
		assert.True(t, daemon.IsLongBudgetAnalyzeKind(kind), "expensive analyze kind %q is not long", kind)
	}
}

// TestAskRunsUnderLongBudget: ask is admitted in the slow lane and its
// handler (and so its model loop) runs under the long budget, not 60 s.
func TestAskRunsUnderLongBudget(t *testing.T) {
	t.Setenv(ToolCallTimeoutEnv, "")
	t.Setenv(daemon.MCPLongToolCallTimeoutEnv, "")
	class, known := daemon.ToolDispatchClass("ask")
	require.True(t, known)
	assert.Equal(t, daemon.MCPDispatchSlow, class)

	srv, _ := setupTestServer(t)
	srv.ToolCallTimeout = 0
	var remaining time.Duration
	_, err := srv.runBoundToolHandler(context.Background(), budgetRequest("ask", map[string]any{"question": "q"}),
		func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			if deadline, ok := ctx.Deadline(); ok {
				remaining = time.Until(deadline)
			}
			return mcplib.NewToolResultText("{}"), nil
		})
	require.NoError(t, err)
	assert.Greater(t, remaining, 2*time.Minute, "ask ran under a %s deadline", remaining)
}

type recordedProgress struct {
	at       time.Time
	progress float64
	message  string
}

type progressRecorder struct {
	mu    sync.Mutex
	notes []recordedProgress
}

func (r *progressRecorder) SendNotificationToClient(_ context.Context, method string, params map[string]any) error {
	if method != "notifications/progress" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	value, _ := params["progress"].(float64)
	message, _ := params["message"].(string)
	r.notes = append(r.notes, recordedProgress{at: time.Now(), progress: value, message: message})
	return nil
}

func (r *progressRecorder) snapshot() []recordedProgress {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedProgress(nil), r.notes...)
}

func setProgressCadence(t *testing.T, interval, gap time.Duration) {
	t.Helper()
	oldInterval, oldGap := longCallProgressInterval, callProgressMinGap
	longCallProgressInterval, callProgressMinGap = interval, gap
	t.Cleanup(func() { longCallProgressInterval, callProgressMinGap = oldInterval, oldGap })
}

// TestLongCallProgressInterval: a long call with a progress token gets ticks
// no further apart than the heartbeat allows, on one strictly increasing
// counter shared with the handler's own stage reports; after the call returns
// nothing more is sent.
func TestLongCallProgressInterval(t *testing.T) {
	const interval = 40 * time.Millisecond
	setProgressCadence(t, interval, 5*time.Millisecond)
	rec := &progressRecorder{}
	req := budgetRequest("generate_wiki", nil)
	req.Params.Meta = &mcplib.Meta{ProgressToken: "tok"}

	srv := &Server{}
	ctx, stop := startCallProgress(context.Background(), req, rec)
	assert.Equal(t, ctx, srv.progressCtx(ctx, req), "an index-style progressCtx must reuse the call's reporter")
	start := time.Now()
	progress.FromContext(ctx).Report("stage-a", 1, 2)
	time.Sleep(300 * time.Millisecond)
	progress.FromContext(ctx).Report("stage-b", 2, 2)
	time.Sleep(20 * time.Millisecond)
	stop()
	sent := len(rec.snapshot())
	progress.FromContext(ctx).Report("after-return", 0, 0)
	time.Sleep(3 * interval)

	notes := rec.snapshot()
	require.Equal(t, sent, len(notes), "progress was sent after the call returned")
	require.GreaterOrEqual(t, len(notes), 4, "notes: %+v", notes)
	assert.Equal(t, "stage-a (1/2)", notes[0].message)
	last := start
	for i, note := range notes {
		if i > 0 {
			assert.Greater(t, note.progress, notes[i-1].progress, "progress must strictly increase")
		}
		// Heartbeat interval plus its half-interval ticker, with slack for a
		// loaded test machine.
		assert.LessOrEqual(t, note.at.Sub(last), 4*interval, "gap before note %d (%s)", i, note.message)
		last = note.at
	}
}

func TestCallProgressNeedsAToken(t *testing.T) {
	rec := &progressRecorder{}
	ctx := context.Background()
	got, stop := startCallProgress(ctx, budgetRequest("generate_wiki", nil), rec)
	defer stop()
	assert.Equal(t, ctx, got)
	progress.FromContext(got).Report("stage", 0, 0)
	assert.Empty(t, rec.snapshot())
}

func readQueryLogRows(t *testing.T, path string) []queryLogRecord {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	var rows []queryLogRecord
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		var row queryLogRecord
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &row))
		rows = append(rows, row)
	}
	require.NoError(t, scanner.Err())
	return rows
}

// TestToolLatencyRecordPerOutcome: every tool call writes one latency row
// with its outcome, including the calls the firewall ends itself.
func TestToolLatencyRecordPerOutcome(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "query-log.jsonl")
	t.Setenv("GORTEX_QUERY_LOG", logPath)
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "")
	srv, _ := setupTestServer(t)
	srv.ToolCallTimeout = 100 * time.Millisecond
	bg := context.Background()

	_, err := srv.runBoundToolHandler(bg, budgetRequest("latency_ok", nil), slowBudgetHandler(0))
	require.NoError(t, err)
	_, err = srv.runBoundToolHandler(bg, budgetRequest("latency_error", nil),
		func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			return mcplib.NewToolResultError("no such symbol"), nil
		})
	require.NoError(t, err)
	_, err = srv.runBoundToolHandler(bg, budgetRequest("latency_timeout", nil), slowBudgetHandler(10*time.Second))
	require.NoError(t, err)

	cancelled, cancel := context.WithCancel(bg)
	time.AfterFunc(20*time.Millisecond, cancel)
	_, _ = srv.runBoundToolHandler(cancelled, budgetRequest("latency_abandoned", nil), slowBudgetHandler(10*time.Second))

	abandonedToolCalls.Add(maxAbandonedToolCalls)
	_, err = srv.runBoundToolHandler(bg, budgetRequest("latency_refused", nil), slowBudgetHandler(0))
	abandonedToolCalls.Add(-maxAbandonedToolCalls)
	require.NoError(t, err)

	srv.queryLog.Close()
	outcomes := map[string]string{}
	for _, row := range readQueryLogRows(t, logPath) {
		_, seen := outcomes[row.Tool]
		require.False(t, seen, "tool %s logged twice", row.Tool)
		outcomes[row.Tool] = row.Outcome
		assert.Equal(t, "default", row.Budget, row.Tool)
	}
	assert.Equal(t, map[string]string{
		"latency_ok":        daemon.MCPToolOutcomeOK,
		"latency_error":     daemon.MCPToolOutcomeError,
		"latency_timeout":   daemon.MCPToolOutcomeTimeout,
		"latency_abandoned": daemon.MCPToolOutcomeAbandoned,
		"latency_refused":   daemon.MCPToolOutcomeRefused,
	}, outcomes)
}

// TestLoggedCallNeverWaitsForItsSession: a row names the workspace its session
// already has. A call the firewall gave up on is logged without waiting for the
// session, which its handler may still hold, and one that ends after its client
// left does not bring the session back.
func TestLoggedCallNeverWaitsForItsSession(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "query-log.jsonl")
	t.Setenv("GORTEX_QUERY_LOG", logPath)
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "")
	srv, _ := setupTestServer(t)
	srv.ToolCallTimeout = 100 * time.Millisecond
	const session = "logged-call-session"
	ctx := WithSessionID(context.Background(), session)
	state := srv.sessionFor(ctx)
	state.mu.Lock()
	state.scopeResolved, state.scopeBound, state.scopeWorkspaceID = true, true, "workspace"
	state.mu.Unlock()

	_, err := srv.runBoundToolHandler(ctx, budgetRequest("logged_ok", nil), slowBudgetHandler(0))
	require.NoError(t, err)

	state.mu.Lock()
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		_, _ = srv.runBoundToolHandler(ctx, budgetRequest("logged_timeout", nil), slowBudgetHandler(10*time.Second))
	}()
	waited := false
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		waited = true
	}
	state.mu.Unlock()
	<-answered
	require.False(t, waited, "the timeout answer waited for the session")

	srv.sessions.release(session)
	_, err = srv.runBoundToolHandler(ctx, budgetRequest("logged_late", nil), slowBudgetHandler(0))
	require.NoError(t, err)
	assert.Nil(t, srv.sessions.peek(session))

	srv.queryLog.Close()
	workspaces := map[string]string{}
	for _, row := range readQueryLogRows(t, logPath) {
		workspaces[row.Tool] = row.Workspace
	}
	assert.Equal(t, map[string]string{"logged_ok": "workspace", "logged_timeout": "", "logged_late": ""}, workspaces)
}

// TestRetrievalToolLoggedOnce: a retrieval call keeps its question on the one
// row the firewall writes, now with an outcome and budget class.
func TestRetrievalToolLoggedOnce(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "query-log.jsonl")
	t.Setenv("GORTEX_QUERY_LOG", logPath)
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "")
	srv, _ := setupTestServer(t)

	callToolByName(t, srv, context.Background(), "search_symbols", map[string]any{"query": "Config"})
	srv.queryLog.Close()

	var rows []queryLogRecord
	for _, row := range readQueryLogRows(t, logPath) {
		if row.Tool == "search_symbols" {
			rows = append(rows, row)
		}
	}
	require.Len(t, rows, 1)
	assert.Equal(t, "Config", rows[0].Question)
	assert.Equal(t, daemon.MCPToolOutcomeOK, rows[0].Outcome)
	assert.Equal(t, "default", rows[0].Budget)
}

func TestRetrievalLogRollsUpEveryTool(t *testing.T) {
	rollup := newToolLatencyRollup()
	for _, row := range []queryLogRecord{
		{Tool: "edit_file", DurationMS: 10, Outcome: "ok"},
		{Tool: "edit_file", DurationMS: 30, Outcome: "error"},
		{Tool: "analyze", Operation: "dead_code", DurationMS: 900, Outcome: "timeout", Budget: "long"},
		{Tool: "workspace_admin", CanonicalTool: "reindex_repository", DurationMS: 50, Outcome: "ok", Budget: "long"},
	} {
		rollup.add(row)
	}
	rows := map[string]toolLatencyRow{}
	for _, row := range rollup.rows() {
		rows[row.Tool] = row
	}
	require.Contains(t, rows, "edit_file")
	assert.Equal(t, 2, rows["edit_file"].Count)
	assert.Equal(t, 30.0, rows["edit_file"].MaxMS)
	assert.Equal(t, map[string]int{"ok": 1, "error": 1}, rows["edit_file"].Outcomes)
	assert.Equal(t, "long", rows["analyze:dead_code"].Budget)
	assert.Contains(t, rows, "reindex_repository")
	assert.False(t, isRetrievalQueryRecord(queryLogRecord{Tool: "search_symbols", Outcome: "timeout"}))
	assert.True(t, isRetrievalQueryRecord(queryLogRecord{Tool: "search_symbols"}))
	assert.False(t, isRetrievalQueryRecord(queryLogRecord{Tool: "edit_file", Outcome: "ok"}))
}

// TestIndexHealthRefreshAdmittedAsBackground: once background work is closed
// the index_health refresh no longer starts; it is drained like every other
// detached pass instead of running on context.Background().
func TestIndexHealthRefreshAdmittedAsBackground(t *testing.T) {
	srv, _ := setupTestServer(t)
	srv.BeginBackgroundClose()
	srv.refreshIndexHealthInBackground()
	require.Never(t, func() bool {
		payload, _, _ := srv.indexHealthSnapshot()
		return payload != nil
	}, 300*time.Millisecond, 10*time.Millisecond, "index_health refreshed after background close")
	_, _, refreshing := srv.indexHealthSnapshot()
	assert.False(t, refreshing)
}
