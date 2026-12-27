package hooks

import (
	"errors"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/daemon"
)

func TestNormalizeOMPEvent(t *testing.T) {
	cases := []struct {
		name       string
		in         BridgeEvent
		wantEvent  string
		wantTool   string
		wantGortex bool
		wantKey    string
		wantVal    string
	}{
		{
			name:     "maps raw OMP built-in read and path alias",
			in:       BridgeEvent{Event: "tool_call", ToolName: "read", ToolInput: map[string]any{"path": "a.go"}},
			wantTool: "Read", wantKey: "file_path", wantVal: "a.go",
		},
		{
			name:     "maps OMP shell and powershell to Bash with cmd alias",
			in:       BridgeEvent{ToolName: "shell", ToolInput: map[string]any{"cmd": "go test ./..."}},
			wantTool: "Bash", wantKey: "command", wantVal: "go test ./...",
		},
		{
			name:     "maps powershell to Bash with script alias",
			in:       BridgeEvent{ToolName: "powershell", ToolInput: map[string]any{"script": "ls"}},
			wantTool: "Bash", wantKey: "command", wantVal: "ls",
		},
		{
			name:     "maps find and ls to Glob with glob alias",
			in:       BridgeEvent{ToolName: "find", ToolInput: map[string]any{"glob": "**/*.go"}},
			wantTool: "Glob", wantKey: "pattern", wantVal: "**/*.go",
		},
		{
			name:     "maps ls to Glob with query alias",
			in:       BridgeEvent{ToolName: "ls", ToolInput: map[string]any{"query": "internal"}},
			wantTool: "Glob", wantKey: "pattern", wantVal: "internal",
		},
		{
			name:     "maps grep filePath alias into path for scope_gate",
			in:       BridgeEvent{ToolName: "grep", ToolInput: map[string]any{"filePath": "/tmp/outside.go", "name": "foo"}},
			wantTool: "Grep", wantKey: "path", wantVal: "/tmp/outside.go",
		},
		{
			name:     "maps find file_path alias into path and falls back pattern to path",
			in:       BridgeEvent{ToolName: "find", ToolInput: map[string]any{"file_path": "internal/hooks"}},
			wantTool: "Glob", wantKey: "pattern", wantVal: "internal/hooks",
		},
		{
			name:     "maps OMP subagent to Task",
			in:       BridgeEvent{ToolName: "subagent"},
			wantTool: "Task",
		},
		{
			name:     "already-normalized name is a no-op",
			in:       BridgeEvent{ToolName: "Read", ToolInput: map[string]any{"file_path": "keep.go", "path": "ignored.go"}},
			wantTool: "Read", wantKey: "file_path", wantVal: "keep.go",
		},
		{
			name:       "strips OMP single-underscore mcp__gortex_ prefix with surrounding whitespace",
			in:         BridgeEvent{ToolName: "  mcp__gortex_edit  "},
			wantTool:   "edit",
			wantGortex: true,
		},
		{
			name:       "strips mcp_gortex_ prefix",
			in:         BridgeEvent{ToolName: "mcp_gortex_explore"},
			wantTool:   "explore",
			wantGortex: true,
		},
		{
			name:       "strips double-underscore mcp__gortex__ prefix",
			in:         BridgeEvent{ToolName: "mcp__gortex__search"},
			wantTool:   "search",
			wantGortex: true,
		},
		{
			name:       "rejects empty bare name after mcp__gortex__ prefix",
			in:         BridgeEvent{ToolName: "mcp__gortex__"},
			wantTool:   "mcp__gortex__",
			wantGortex: false,
		},
		{
			name:       "preserves bare Gortex tool when IsGortexTool is already true",
			in:         BridgeEvent{ToolName: "edit", IsGortexTool: true, ToolInput: map[string]any{"path": "a.go"}},
			wantTool:   "edit",
			wantGortex: true,
		},
		{
			name:      "maps raw OMP event names input and session_stop",
			in:        BridgeEvent{Event: "session_stop"},
			wantEvent: "stop",
		},
		{
			name:      "maps raw OMP input event to prompt",
			in:        BridgeEvent{Event: "input"},
			wantEvent: "prompt",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := tc.in
			normalizeOMPEvent(&ev, true)
			if tc.wantEvent != "" && ev.Event != tc.wantEvent {
				t.Fatalf("Event=%q, want %q", ev.Event, tc.wantEvent)
			}
			if ev.ToolName != tc.wantTool || ev.IsGortexTool != tc.wantGortex {
				t.Fatalf("got (%q, isGortex=%v), want (%q, isGortex=%v)",
					ev.ToolName, ev.IsGortexTool, tc.wantTool, tc.wantGortex)
			}
			if tc.wantKey != "" {
				if got := ev.ToolInput[tc.wantKey]; got != tc.wantVal {
					t.Fatalf("ToolInput[%q]=%v, want %q", tc.wantKey, got, tc.wantVal)
				}
			}
		})
	}
}

func TestOhMyPiSessionOrientation(t *testing.T) {
	prev := ActiveAgent()
	t.Cleanup(func() { SetAgent(prev) })
	SetAgent("omp")
	withDaemonReachable(t, true)
	withFakeStatus(t, func() (*daemon.StatusResponse, error) {
		return &daemon.StatusResponse{Ready: true}, nil
	})

	for _, event := range []string{"session_start", "before_compact"} {
		got := handleOhMyPi(mustJSON(t, BridgeEvent{Event: event}), 0, ModeDeny).Orientation
		for _, want := range []string{
			"mcp-gortex <command> --help",
			`mcp-gortex explore -j '{"operation":"task","task":"..."}'`,
			`await gortex.explore({operation:"task",task:"..."})`, "help://eval/gortex",
			`"new_user_task":true`, `operation:"localize"`, `"options":{"continue_task":true}`,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: missing %q in orientation: %s", event, want, got)
			}
		}
		if strings.Contains(got, "mcp__gortex_") || strings.Contains(got, "Do not call host Read, Grep, Glob, or Bash") {
			t.Errorf("%s: orientation conflicts with the OMP command interface: %s", event, got)
		}
	}
}

func TestOhMyPiIndexedReadAdvisesWithoutClaimingABlock(t *testing.T) {
	withDaemonReachable(t, true)
	stubFileIndexScope(t, indexedStatus(14))
	stubFileOutline(t, &hookFileSummary{Symbols: []summaryNode{
		{Name: "runtimeConfig", Kind: "variable", StartLine: 24},
	}}, true)
	payload := []byte(`{"event":"tool_call","tool_name":"read","tool_input":{"path":"nuxt.config.ts"},"cwd":"/repo"}`)

	allowed := handleOhMyPi(payload, 0, ModeEnrich)
	if allowed.Block || allowed.Reason != "" {
		t.Fatalf("enrich refused the native read: %+v", allowed)
	}
	for _, want := range []string{"Read allowed", "14 symbols indexed", "runtimeConfig — nuxt.config.ts:24"} {
		if !strings.Contains(allowed.AdditionalContext, want) {
			t.Errorf("missing %q in advisory: %q", want, allowed.AdditionalContext)
		}
	}
	for _, unwanted := range []string{"BLOCKED", "Call `explore` first", "restart the session"} {
		if strings.Contains(allowed.AdditionalContext, unwanted) {
			t.Errorf("allowed read got a denial instruction: %q", allowed.AdditionalContext)
		}
	}

	denied := handleOhMyPi(payload, 0, ModeDeny)
	if !denied.Block || !strings.Contains(denied.Reason, "BLOCKED") || denied.AdditionalContext != "" {
		t.Fatalf("deny mode lost the real refusal: %+v", denied)
	}
}

func TestOhMyPiConsultUnlockSearch(t *testing.T) {
	prev := ActiveAgent()
	t.Cleanup(func() { SetAgent(prev) })
	SetAgent(AgentOhMyPi)
	withSessionDir(t)
	withDaemonReachable(t, true)
	stubTrackedRepos(t, trackedFixtureRoot)
	stubTrackedScope(t, true)
	probe := stubProbe(t, []grepSymbolHit{{Name: "Parse", FilePath: "parser.go", Line: 7}}, nil)
	call := func(mode Mode, name string, input map[string]any) BridgeDecision {
		return handleOhMyPi(mustJSON(t, BridgeEvent{
			Event: "tool_call", SessionID: "consult-search", CWD: trackedFixtureRoot,
			ToolName: name, ToolInput: input,
		}), 0, mode)
	}

	grep := map[string]any{"pattern": "Parse"}
	if got := call(ModeConsultUnlock, "grep", grep); !got.Block || !strings.Contains(got.Reason, "consult-unlock") || strings.Contains(got.Reason, "mcp__gortex_") {
		t.Fatalf("tracked Grep before consultation: %+v", got)
	}
	call(ModeConsultUnlock, "mcp__gortex_explore", map[string]any{"operation": "task", "task": "Find Parse"})
	got := call(ModeConsultUnlock, "grep", grep)
	if got.Block || got.Reason != "" || !strings.Contains(got.AdditionalContext, "Grep allowed") ||
		strings.Contains(got.AdditionalContext, "BLOCKED") || len(probe.calls) != 0 {
		t.Fatalf("expected tracked-scope advice after consultation, got %+v, probes %v", got, probe.calls)
	}

	// A shell search uses the symbol probe even in consult-unlock. Its
	// softened result should be the same evidence as a direct enrichment.
	shell := map[string]any{"command": "rg Parse"}
	unlocked := call(ModeConsultUnlock, "bash", shell)
	enriched := call(ModeEnrich, "bash", shell)
	if unlocked != enriched || enriched.Block || enriched.Reason != "" ||
		!strings.Contains(enriched.AdditionalContext, "Parse — parser.go:7") || strings.Contains(enriched.AdditionalContext, "BLOCKED") {
		t.Fatalf("inconsistent search advice: consult-unlock=%+v enrich=%+v", unlocked, enriched)
	}
}

func TestHandleOhMyPi_FailsOpenAndRoutesValidEvent(t *testing.T) {
	if got := handleOhMyPi([]byte("{bad"), 0, ModeDeny); got != (BridgeDecision{}) {
		t.Fatalf("expected empty decision on invalid JSON, got %+v", got)
	}
	// Unknown/empty event routes cleanly through handleBridgeEvent without panicking.
	if got := handleOhMyPi([]byte(`{"event":"unknown_phase","tool_name":"read","tool_input":{"path":"a.go"}}`), 0, ModeDeny); got != (BridgeDecision{}) {
		t.Fatalf("expected empty decision on unknown event, got %+v", got)
	}
}

func TestNormalizeOMPEvent_GrepGlobScopeTargetPath(t *testing.T) {
	ev := BridgeEvent{
		Event:     "tool_call",
		ToolName:  "grep",
		ToolInput: map[string]any{"filePath": "/outside/dir", "search": "needle"},
		CWD:       "/tracked/repo",
	}
	normalizeOMPEvent(&ev, true)
	if got, _ := hookScopeTargetPath(ev.ToolName, ev.ToolInput); got != "/outside/dir" {
		t.Fatalf("hookScopeTargetPath(Grep) = %q, want /outside/dir", got)
	}
	if got := ev.ToolInput["pattern"]; got != "needle" {
		t.Fatalf("ToolInput[pattern] = %v, want needle", got)
	}
}

func TestSetAgent_OhMyPiCanonicalIdentity(t *testing.T) {
	prev := ActiveAgent()
	t.Cleanup(func() { SetAgent(prev) })
	for _, alias := range []string{"omp", "oh-my-pi", "ohmypi", "OMP"} {
		SetAgent(alias)
		if got := ActiveAgent(); got != AgentOhMyPi {
			t.Fatalf("SetAgent(%q) -> %q, want %q", alias, got, AgentOhMyPi)
		}
	}
}

func TestNormalizeOMPEventRespectsExplicitForeignTool(t *testing.T) {
	ev := BridgeEvent{ToolName: "mcp__gortex_shadow_read"}
	normalizeOMPEvent(&ev, false)
	if ev.IsGortexTool || ev.ToolName != "mcp__gortex_shadow_read" {
		t.Fatalf("foreign tool was treated as Gortex: %+v", ev)
	}
}

func TestOMPStatusDecision(t *testing.T) {
	for _, tc := range []struct {
		status *daemon.StatusResponse
		err    error
		want   string
	}{
		{status: &daemon.StatusResponse{Ready: true}, want: "ready"},
		{status: &daemon.StatusResponse{}, want: "indexing"},
		{err: errors.New("probe failed"), want: "unreachable"},
	} {
		if got := ompStatusDecision(tc.status, tc.err); got.DaemonState != tc.want {
			t.Errorf("daemon_state = %q, want %q", got.DaemonState, tc.want)
		}
	}
}
