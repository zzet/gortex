package hooks

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/profiles"
)

func TestEnrichTask_NoBridge_Silent(t *testing.T) {
	result := enrichTask(map[string]any{
		"description": "Audit session hook",
		"prompt":      "Look at how PreCompact works",
	}, 1) // port 1: guaranteed closed
	if result.context != "" {
		t.Errorf("expected silent result when bridge unreachable, got: %q", result.context)
	}
	if result.deny {
		t.Error("enrichTask must never deny")
	}
}

func TestEnrichTask_EmptyTask_Silent(t *testing.T) {
	result := enrichTask(map[string]any{}, 0)
	if result.context != "" || result.deny {
		t.Errorf("expected empty result for empty task, got: %+v", result)
	}
}

func TestEnrichTask_Briefing(t *testing.T) {
	srv := newFakeServer(map[string]string{
		"graph_stats":        `{"total_nodes":610,"total_edges":3519,"by_language":{"go":500,"markdown":50,"yaml":10}}`,
		"smart_context":      "function enrichRead internal/hooks/pretooluse.go:106\nfunction runPreCompact internal/hooks/precompact.go:33",
		"get_symbol_history": "method Server.handleHook internal/mcp/tools.go:2000 (edits=2)",
	})
	defer srv.Close()
	port := portFromURL(t, srv.URL)

	result := enrichTask(map[string]any{
		"description": "Subagent briefing hook",
		"prompt":      "Add a PreToolUse Task matcher that injects graph orientation",
	}, port)

	if result.deny {
		t.Fatal("enrichTask must not deny Task invocations")
	}
	if result.context == "" {
		t.Fatal("expected briefing, got empty")
	}
	if !strings.Contains(result.context, "Subagent briefing") {
		t.Errorf("missing briefing header:\n%s", result.context)
	}
	if !strings.Contains(result.context, "610 nodes, 3519 edges") {
		t.Errorf("missing stats summary:\n%s", result.context)
	}
	if !strings.Contains(result.context, "enrichRead") {
		t.Errorf("missing smart_context symbols:\n%s", result.context)
	}
	if !strings.Contains(result.context, "handleHook") {
		t.Errorf("missing recent modifications:\n%s", result.context)
	}

	// Compact workflow guidance must be inlined because subagents don't see CLAUDE.md.
	for _, needle := range []string{
		"`explore`",
		"`search`",
		"`read`",
		"`relations`",
		"`trace`",
		"`change`",
		"`edit`",
		"`refactor`",
		"`capabilities`",
	} {
		if !strings.Contains(result.context, needle) {
			t.Errorf("briefing missing Gortex tool guidance for %q:\n%s", needle, result.context)
		}
	}
}

// TestEnrichTask_AlwaysIncludesToolGuidance ensures the compact workflow is
// present even when smart_context and history return nothing. Subagents must
// not be able to reach a state where they receive stats but no guidance to
// use graph tools over Read/Grep.
func TestEnrichTask_AlwaysIncludesToolGuidance(t *testing.T) {
	srv := newFakeServer(map[string]string{
		"graph_stats": `{"total_nodes":1,"total_edges":0,"by_language":{"go":1}}`,
	})
	defer srv.Close()
	port := portFromURL(t, srv.URL)

	result := enrichTask(map[string]any{
		"description": "x",
		"prompt":      "y",
	}, port)
	if result.context == "" {
		t.Fatal("expected briefing")
	}
	if !strings.Contains(result.context, "MUST use Gortex MCP tools instead of Read/Grep/Glob") {
		t.Errorf("tool guidance header missing:\n%s", result.context)
	}
	if got := strings.Count(result.context, profiles.WorktreeBranchRoutingPolicy); got != 1 {
		t.Errorf("subagent briefing embeds canonical worktree policy %d times, want once", got)
	}
}

func TestEnrichTask_OnlyStats_StillBriefs(t *testing.T) {
	// smart_context and get_symbol_history may return nothing early in a session;
	// as long as graph_stats works we should still emit orientation.
	srv := newFakeServer(map[string]string{
		"graph_stats": `{"total_nodes":100,"total_edges":200,"by_language":{"go":100}}`,
	})
	defer srv.Close()
	port := portFromURL(t, srv.URL)

	result := enrichTask(map[string]any{
		"description": "x",
		"prompt":      "y",
	}, port)
	if result.context == "" {
		t.Fatal("expected briefing with just stats, got empty")
	}
	if !strings.Contains(result.context, "100 nodes, 200 edges") {
		t.Errorf("missing stats summary:\n%s", result.context)
	}
}

func TestSubagentGetsItsTaskContext(t *testing.T) {
	for _, tool := range []string{"Task", "Agent"} {
		t.Run(tool, func(t *testing.T) {
			session := newSubagentSession(t, tool)
			if out := session.request("call-1", "auth"); out != "" {
				t.Errorf("the spawning session got hook output: %s", out)
			}
			session.launch("call-1", "agent-1")

			if got := session.start("agent-1"); !strings.Contains(got, "symbols for auth") {
				t.Errorf("the subagent got no task context: %q", got)
			}
			if got := session.start("agent-1"); got != "" {
				t.Errorf("the subagent got its briefing twice: %s", got)
			}
		})
	}
}

func TestDeniedLaunchLeavesNoBriefingForALaterSubagent(t *testing.T) {
	session := newSubagentSession(t, "Agent")
	session.request("denied", "auth")
	session.request("allowed", "billing")
	session.launch("allowed", "agent-1")

	got := session.start("agent-1")
	if !strings.Contains(got, "symbols for billing") || strings.Contains(got, "auth") {
		t.Errorf("want only the briefing for billing, got: %q", got)
	}
	if got := session.start("agent-2"); got != "" {
		t.Errorf("an unidentified subagent got the denied briefing: %s", got)
	}
}

func TestParallelSubagentsGetOnlyTheirOwnBriefing(t *testing.T) {
	session := newSubagentSession(t, "Agent")
	session.request("call-1", "auth")
	session.request("call-2", "billing")
	session.launch("call-2", "agent-2")
	session.launch("call-1", "agent-1")

	first, second := session.start("agent-1"), session.start("agent-2")
	if !strings.Contains(first, "symbols for auth") || strings.Contains(first, "billing") {
		t.Errorf("agent-1: want only auth, got: %q", first)
	}
	if !strings.Contains(second, "symbols for billing") || strings.Contains(second, "auth") {
		t.Errorf("agent-2: want only billing, got: %q", second)
	}
}

func TestSubagentStartWaitsForItsLaunch(t *testing.T) {
	session := newSubagentSession(t, "Agent")
	setSubagentLaunchWait(t, 10*time.Second)
	session.request("call-1", "auth")
	launched := make(chan struct{})
	go func() {
		defer close(launched)
		time.Sleep(50 * time.Millisecond)
		session.launch("call-1", "agent-1")
	}()

	got := session.start("agent-1")
	<-launched
	if !strings.Contains(got, "symbols for auth") {
		t.Errorf("the subagent got no task context: %q", got)
	}
}

func TestForegroundSubagentGetsNoBriefing(t *testing.T) {
	for name, makeForeground := range map[string]func(*testing.T, *subagentSession){
		"run_in_background is false": func(_ *testing.T, session *subagentSession) {
			session.toolInput["run_in_background"] = false
		},
		"background tasks are disabled": func(t *testing.T, _ *subagentSession) {
			t.Setenv("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS", "1")
		},
	} {
		t.Run(name, func(t *testing.T) {
			session := newSubagentSession(t, "Agent")
			makeForeground(t, session)
			session.reply = func(task string) string {
				t.Errorf("looked up %q for a briefing that can't be delivered", task)
				return task
			}
			session.request("call-1", "auth")

			if got := session.start("agent-1"); got != "" {
				t.Errorf("want no output, got: %s", got)
			}
		})
	}
}

func TestForegroundLaunchWithoutTheFlagDelaysNoSubagent(t *testing.T) {
	session := newSubagentSession(t, "Agent")
	startPromptly := func(agentID string) {
		t.Helper()
		began := time.Now()
		if got := session.start(agentID); got != "" {
			t.Errorf("%s: want no briefing, got: %s", agentID, got)
		}
		if took := time.Since(began); took >= time.Second {
			t.Errorf("%s was held up for %v", agentID, took)
		}
	}

	session.request("foreground", "auth")
	startPromptly("agent-1")
	session.finish("foreground", "agent-1")

	setSubagentLaunchWait(t, 2*time.Second)
	startPromptly("agent-2")

	session.request("background", "billing")
	session.launch("background", "agent-3")
	if got := session.start("agent-3"); !strings.Contains(got, "symbols for billing") || strings.Contains(got, "auth") {
		t.Errorf("agent-3: want only billing, got: %q", got)
	}
}

func TestSubagentBriefingNamesSymbolsFromLongOneLineJSON(t *testing.T) {
	session := newSubagentSession(t, "Agent")
	session.reply = func(string) string {
		return `{"blast_radius":{"warning":"` + strings.Repeat("x", 400) + `"},"relevant_symbols":[` +
			`{"id":"src/dates.ts::formatDate","kind":"function","signature":"function formatDate(date: Date): string","start_line":5},` +
			`{"id":"src/dates.ts::formatDate#param:date@0","kind":"param","start_line":5},` +
			`{"id":"src/dates.ts::DateFormat","kind":"type","start_line":9}]}`
	}
	session.request("call-1", "dates")
	session.launch("call-1", "agent-1")

	got := session.start("agent-1")
	want := "\n\n- src/dates.ts::formatDate (line 5): function formatDate(date: Date): string\n- src/dates.ts::DateFormat (line 9): type\n"
	if !strings.HasSuffix(got, want) {
		t.Errorf("want the briefing to end with:%s\ngot:\n%s", want, got)
	}
}

type subagentSession struct {
	t         *testing.T
	tool      string
	cwd       string
	port      int
	toolInput map[string]any
	reply     func(task string) string
}

func setSubagentLaunchWait(t *testing.T, wait time.Duration) {
	previous := subagentLaunchWait
	subagentLaunchWait = wait
	t.Cleanup(func() { subagentLaunchWait = previous })
}

func newSubagentSession(t *testing.T, tool string) *subagentSession {
	t.Helper()
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	t.Setenv("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS", "")
	session := &subagentSession{
		t: t, tool: tool, cwd: t.TempDir(),
		toolInput: map[string]any{"subagent_type": "Explore"},
		reply:     func(task string) string { return "symbols for " + task },
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		text := `{"total_nodes":1}`
		if strings.HasSuffix(r.URL.Path, "/smart_context") {
			var body struct {
				Arguments struct {
					Task string `json:"task"`
				} `json:"arguments"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			text = session.reply(body.Arguments.Task)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"content": []map[string]any{{"type": "text", "text": text}}})
	}))
	t.Cleanup(srv.Close)
	session.port = portFromURL(t, srv.URL)
	return session
}

func (s *subagentSession) payload(event string, fields map[string]any) []byte {
	fields["hook_event_name"], fields["session_id"], fields["prompt_id"], fields["cwd"] = event, "session", "prompt", s.cwd
	return mustJSON(s.t, fields)
}

func (s *subagentSession) request(callID, task string) string {
	s.toolInput["description"] = task
	data := s.payload("PreToolUse", map[string]any{
		"tool_name": s.tool, "tool_use_id": callID, "tool_input": s.toolInput, "permission_mode": "auto",
	})
	return captureStdout(s.t, func() { runPreToolUse(data, s.port, ModeDeny) })
}

func (s *subagentSession) launch(callID, agentID string) {
	s.respond(callID, agentID, "async_launched")
}

func (s *subagentSession) finish(callID, agentID string) {
	s.respond(callID, agentID, "completed")
}

func (s *subagentSession) respond(callID, agentID, status string) {
	runPostToolUse(s.payload("PostToolUse", map[string]any{
		"tool_name": s.tool, "tool_use_id": callID,
		"tool_response": map[string]any{"status": status, "agentId": agentID},
	}))
}

func (s *subagentSession) start(agentID string) string {
	data := s.payload("SubagentStart", map[string]any{"agent_id": agentID, "agent_type": "Explore"})
	out := captureStdout(s.t, func() { runSubagentStart(data) })
	if out == "" {
		return ""
	}
	var parsed HookOutput
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed.HookSpecificOutput == nil {
		s.t.Fatalf("invalid hook output (%v): %s", err, out)
	}
	if parsed.HookSpecificOutput.HookEventName != "SubagentStart" || parsed.HookSpecificOutput.PermissionDecision != "" {
		s.t.Errorf("unexpected hook output: %s", out)
	}
	return parsed.HookSpecificOutput.AdditionalContext
}
