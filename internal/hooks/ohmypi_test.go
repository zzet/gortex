package hooks

import (
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/daemon"
)

func TestHandleOhMyPi_EnvelopeAndToolNormalization(t *testing.T) {
	withDaemonReachable(t, true)
	stubIndexedFile(t, true, 7)
	stubTrackedScope(t, true)
	stubPromptProbe(t, []grepSymbolHit{
		{Name: "ValidateToken", Kind: "function", FilePath: "internal/auth/token.go", Line: 42},
	})
	withFakeStatus(t, func() (*daemon.StatusResponse, error) {
		return &daemon.StatusResponse{
			Version: "1.0.0", Ready: true,
			TrackedRepos: []daemon.TrackedRepoStatus{{Name: "repo", Path: "/tmp/repo", Workspace: "repo", Nodes: 10}},
			Workspaces:   []daemon.WorkspaceSummary{{Slug: "repo"}},
		}, nil
	})

	t.Run("normalizes lowercase read with path key and blocks indexed source", func(t *testing.T) {
		payload := `{"event":"tool_call","tool_name":"read","tool_input":{"path":"internal/auth/token.go"},"cwd":"/tmp/repo"}`
		d := handleOhMyPi([]byte(payload), 0, ModeDeny)
		if !d.Block {
			t.Fatalf("indexed read was not blocked: %+v", d)
		}
		if !strings.Contains(d.Reason, `read(target:{symbol:`) {
			t.Fatalf("block reason must name graph replacement: %q", d.Reason)
		}
	})

	t.Run("normalizes find to Glob and blocks", func(t *testing.T) {
		payload := `{"event":"tool_call","tool_name":"find","tool_input":{"pattern":"*.go"},"cwd":"/tmp/repo"}`
		d := handleOhMyPi([]byte(payload), 0, ModeDeny)
		if !d.Block {
			t.Fatalf("find was not blocked: %+v", d)
		}
	})

	t.Run("detects prefixed and plain Gortex facade/legacy tools for consult-unlock", func(t *testing.T) {
		for _, tool := range []string{"mcp__gortex__search", "mcp_gortex_explore", "explore", "response", "search_symbols", "smart_context"} {
			sid := "omp-cu-" + tool
			call := `{"event":"tool_call","tool_name":"` + tool + `","tool_input":{"query":"X"},"cwd":"/tmp/repo","session_id":"` + sid + `"}`
			d := handleOhMyPi([]byte(call), 0, ModeConsultUnlock)
			if d.Block {
				t.Fatalf("gortex tool %s must never be blocked: %+v", tool, d)
			}
			// Subsequent read should now be downgraded to soft AdditionalContext, not blocked.
			read := `{"event":"tool_call","tool_name":"read","tool_input":{"path":"internal/auth/token.go"},"cwd":"/tmp/repo","session_id":"` + sid + `"}`
			d2 := handleOhMyPi([]byte(read), 0, ModeConsultUnlock)
			if d2.Block {
				t.Fatalf("consult-unlock did not unlock after %s: %+v", tool, d2)
			}
		}
	})

	t.Run("normalizes OMP tool names and argument aliases", func(t *testing.T) {
		cases := []struct {
			name     string
			in       BridgeEvent
			wantTool string
			wantKey  string
			wantVal  string
		}{
			{
				name:     "edit path -> file_path",
				in:       BridgeEvent{ToolName: "edit", ToolInput: map[string]any{"path": "a.go"}},
				wantTool: "Edit", wantKey: "file_path", wantVal: "a.go",
			},
			{
				name:     "read filePath -> file_path",
				in:       BridgeEvent{ToolName: "read", ToolInput: map[string]any{"filePath": "b.go"}},
				wantTool: "Read", wantKey: "file_path", wantVal: "b.go",
			},
			{
				name:     "grep query -> pattern",
				in:       BridgeEvent{ToolName: "grep", ToolInput: map[string]any{"query": "ValidateToken"}},
				wantTool: "Grep", wantKey: "pattern", wantVal: "ValidateToken",
			},
			{
				name:     "find glob -> pattern",
				in:       BridgeEvent{ToolName: "find", ToolInput: map[string]any{"glob": "**/*.go"}},
				wantTool: "Glob", wantKey: "pattern", wantVal: "**/*.go",
			},
			{
				name:     "shell cmd -> command",
				in:       BridgeEvent{ToolName: "shell", ToolInput: map[string]any{"cmd": "cat foo.go"}},
				wantTool: "Bash", wantKey: "command", wantVal: "cat foo.go",
			},
			{
				name:     "bash script -> command",
				in:       BridgeEvent{ToolName: "bash", ToolInput: map[string]any{"script": "rg Foo"}},
				wantTool: "Bash", wantKey: "command", wantVal: "rg Foo",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ev := tc.in
				normalizeOMPEvent(&ev)
				if ev.ToolName != tc.wantTool || ev.IsGortexTool {
					t.Fatalf("ToolName=%q IsGortexTool=%v, want %q/false", ev.ToolName, ev.IsGortexTool, tc.wantTool)
				}
				if got := ev.ToolInput[tc.wantKey]; got != tc.wantVal {
					t.Fatalf("ToolInput[%q]=%v, want %q", tc.wantKey, got, tc.wantVal)
				}
			})
		}

		// Canonical key takes precedence and unrelated tools are not modified.
		evCanon := BridgeEvent{ToolName: "read", ToolInput: map[string]any{"file_path": "canon.go", "path": "other.go"}}
		normalizeOMPEvent(&evCanon)
		if evCanon.ToolInput["file_path"] != "canon.go" {
			t.Fatalf("canonical file_path overwritten: %+v", evCanon.ToolInput)
		}
		evOther := BridgeEvent{ToolName: "subagent", ToolInput: map[string]any{"query": "keep"}}
		normalizeOMPEvent(&evOther)
		if evOther.ToolName != "Task" {
			t.Fatalf("subagent -> %q, want Task", evOther.ToolName)
		}
		if _, exists := evOther.ToolInput["pattern"]; exists {
			t.Fatalf("unrelated tool Task must not normalize query -> pattern: %+v", evOther.ToolInput)
		}
	})

	t.Run("session_start returns orientation and prompt returns symbol context", func(t *testing.T) {
		d1 := handleOhMyPi([]byte(`{"event":"session_start","cwd":"/tmp/repo"}`), 0, ModeDeny)
		if d1.Orientation == "" {
			t.Fatalf("expected non-empty orientation on session_start")
		}
		d2 := handleOhMyPi([]byte(`{"event":"prompt","prompt":"check ValidateToken","cwd":"/tmp/repo"}`), 0, ModeDeny)
		if !strings.Contains(d2.AdditionalContext, "ValidateToken") {
			t.Fatalf("expected prompt context to mention ValidateToken, got %q", d2.AdditionalContext)
		}
	})
}

func TestHandleOhMyPi_FailsOpenOnInvalidJSON(t *testing.T) {
	d := handleOhMyPi([]byte("{bad"), 0, ModeDeny)
	if d != (BridgeDecision{}) {
		t.Fatalf("expected empty decision on invalid JSON, got %+v", d)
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
