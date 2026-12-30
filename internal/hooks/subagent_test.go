package hooks

import (
	"encoding/json"
	"strings"
	"testing"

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

// Claude Code 2.1.63 renamed Task to Agent. Context from PreToolUse reaches the
// session that spawns a subagent, so only SubagentStart may print the briefing.
func TestSubagentGetsItsTaskContext(t *testing.T) {
	for _, tool := range []string{"Task", "Agent"} {
		t.Run(tool, func(t *testing.T) {
			spawn, start := subagentSession(t, tool, "function foo internal/foo.go:1")

			if out := spawn("call-1", "prompt-1", "Explore", "Refactor auth"); out != "" {
				t.Errorf("the spawning session got hook output: %s", out)
			}
			if got := start("agent-1", "prompt-1", "Explore"); !strings.Contains(got, "internal/foo.go:1") {
				t.Errorf("the subagent got no task context: %q", got)
			}
			if got := start("agent-2", "prompt-1", "Explore"); got != "" {
				t.Errorf("a later subagent got a used briefing: %s", got)
			}
		})
	}
}

func TestSubagentBriefingNeedsAMatchingSpawn(t *testing.T) {
	spawn, start := subagentSession(t, "Agent", "function foo internal/foo.go:1")
	spawn("call-1", "prompt-1", "Explore", "Refactor auth")

	if got := start("agent-1", "prompt-1", "Plan"); got != "" {
		t.Errorf("another agent type got the briefing: %s", got)
	}
	if got := start("agent-2", "prompt-2", "Explore"); got != "" {
		t.Errorf("another prompt got the briefing: %s", got)
	}
}

func TestSubagentWithoutTypeIsGeneralPurpose(t *testing.T) {
	spawn, start := subagentSession(t, "Agent", "function foo internal/foo.go:1")
	spawn("call-1", "prompt-1", "", "Refactor auth")

	if got := start("agent-1", "prompt-1", "general-purpose"); !strings.Contains(got, "internal/foo.go:1") {
		t.Errorf("the subagent got no task context: %q", got)
	}
}

func TestParallelSubagentsGetLabelledBriefings(t *testing.T) {
	spawn, start := subagentSession(t, "Agent", "function foo internal/foo.go:1")
	spawn("call-1", "prompt-1", "Explore", "Refactor auth")
	spawn("call-2", "prompt-1", "Explore", "Trace billing")

	for _, agent := range []string{"agent-1", "agent-2"} {
		got := start(agent, "prompt-1", "Explore")
		for _, task := range []string{"### Refactor auth", "### Trace billing"} {
			if strings.Count(got, task) != 1 {
				t.Errorf("%s: want %q once:\n%s", agent, task, got)
			}
		}
	}
	if got := start("agent-3", "prompt-1", "Explore"); got != "" {
		t.Errorf("the briefings outlived their subagents: %s", got)
	}
}

func TestHookInstalledTwiceBriefsTheSubagentOnce(t *testing.T) {
	spawn, start := subagentSession(t, "Agent", "function foo internal/foo.go:1")
	spawn("call-1", "prompt-1", "Explore", "Refactor auth")
	spawn("call-1", "prompt-1", "Explore", "Refactor auth")

	if got := start("agent-1", "prompt-1", "Explore"); strings.Count(got, "### Refactor auth") != 1 {
		t.Errorf("want the task once, got: %q", got)
	}
	if got := start("agent-1", "prompt-1", "Explore"); got != "" {
		t.Errorf("the second hook briefed the subagent again: %s", got)
	}
}

func TestSubagentWithoutMatchingSymbolsGetsNoBriefing(t *testing.T) {
	spawn, start := subagentSession(t, "Agent", "")
	spawn("call-1", "prompt-1", "Explore", "Write a haiku")

	if got := start("agent-1", "prompt-1", "Explore"); got != "" {
		t.Errorf("want no output, got: %s", got)
	}
}

func TestSubagentBriefingNamesSymbolsFromLongOneLineJSON(t *testing.T) {
	spawn, start := subagentSession(t, "Agent", `{"blast_radius":{"warning":"`+strings.Repeat("x", 400)+`"},"relevant_symbols":[`+
		`{"id":"src/dates.ts::formatDate","kind":"function","signature":"function formatDate(date: Date): string","start_line":5},`+
		`{"id":"src/dates.ts::formatDate#param:date@0","kind":"param","start_line":5},`+
		`{"id":"src/dates.ts::DateFormat","kind":"type","start_line":9}]}`)
	spawn("call-1", "prompt-1", "Explore", "Find date formatting")

	got := start("agent-1", "prompt-1", "Explore")
	want := "- src/dates.ts::formatDate (line 5): function formatDate(date: Date): string\n- src/dates.ts::DateFormat (line 9): type\n"
	if !strings.HasSuffix(got, want) {
		t.Errorf("want the briefing to end with:\n%s\ngot:\n%s", want, got)
	}
}

func subagentSession(t *testing.T, tool, symbols string) (spawn func(callID, promptID, agentType, description string) string, start func(agentID, promptID, agentType string) string) {
	t.Helper()
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	srv := newFakeServer(map[string]string{
		"graph_stats":   `{"total_nodes":1,"total_edges":0,"by_language":{"go":1}}`,
		"smart_context": symbols,
	})
	t.Cleanup(srv.Close)
	port := portFromURL(t, srv.URL)
	cwd := t.TempDir()

	spawn = func(callID, promptID, agentType, description string) string {
		toolInput := map[string]any{"description": description, "prompt": "Rename SessionStore across the codebase"}
		if agentType != "" {
			toolInput["subagent_type"] = agentType
		}
		data := mustJSON(t, map[string]any{
			"hook_event_name": "PreToolUse", "session_id": "session", "prompt_id": promptID, "cwd": cwd,
			"tool_name": tool, "tool_use_id": callID, "tool_input": toolInput, "permission_mode": "auto",
		})
		return captureStdout(t, func() { runPreToolUse(data, port, ModeDeny) })
	}
	start = func(agentID, promptID, agentType string) string {
		data := mustJSON(t, map[string]any{
			"hook_event_name": "SubagentStart", "session_id": "session", "prompt_id": promptID, "cwd": cwd,
			"agent_id": agentID, "agent_type": agentType,
		})
		out := captureStdout(t, func() { runSubagentStart(data) })
		if out == "" {
			return ""
		}
		var parsed HookOutput
		if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed.HookSpecificOutput == nil {
			t.Fatalf("invalid hook output (%v): %s", err, out)
		}
		if parsed.HookSpecificOutput.HookEventName != "SubagentStart" || parsed.HookSpecificOutput.PermissionDecision != "" {
			t.Errorf("unexpected hook output: %s", out)
		}
		return parsed.HookSpecificOutput.AdditionalContext
	}
	return spawn, start
}
