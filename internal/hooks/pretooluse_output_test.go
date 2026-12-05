package hooks

import (
	"encoding/json"
	"testing"

	"github.com/zzet/gortex/internal/localizationauth"
)

func TestEmitPreToolUseNormalizesUpdatedInputByHost(t *testing.T) {
	rewrite := map[string]any{"operation": "localize", localizationauth.ArgumentKey: "test-receipt"}
	for _, tt := range []struct {
		name           string
		host           preToolUseHost
		permissionMode string
		decision       string
		updatedInput   map[string]any
		wantDecision   string
		wantUpdated    bool
	}{
		{name: "Claude default asks", host: preToolUseClaude, permissionMode: "default", updatedInput: rewrite, wantDecision: "ask", wantUpdated: true},
		{name: "Claude plan asks", host: preToolUseClaude, permissionMode: "plan", updatedInput: rewrite, wantDecision: "ask", wantUpdated: true},
		{name: "Claude acceptEdits allows", host: preToolUseClaude, permissionMode: "acceptEdits", updatedInput: rewrite, wantDecision: "allow", wantUpdated: true},
		{name: "Claude auto allows", host: preToolUseClaude, permissionMode: "auto", updatedInput: rewrite, wantDecision: "allow", wantUpdated: true},
		{name: "Claude bypassPermissions allows", host: preToolUseClaude, permissionMode: "bypassPermissions", updatedInput: rewrite, wantDecision: "allow", wantUpdated: true},
		{name: "Claude dontAsk leaves decision to host", host: preToolUseClaude, permissionMode: "dontAsk", updatedInput: rewrite, wantUpdated: true},
		{name: "Claude trimmed dontAsk leaves decision to host", host: preToolUseClaude, permissionMode: "  dontAsk  ", updatedInput: rewrite, wantUpdated: true},
		{name: "Claude dontAsk explicit allow", host: preToolUseClaude, permissionMode: "dontAsk", decision: "allow", updatedInput: rewrite, wantDecision: "allow", wantUpdated: true},
		{name: "Claude dontAsk explicit ask", host: preToolUseClaude, permissionMode: "dontAsk", decision: "ask", updatedInput: rewrite, wantDecision: "ask", wantUpdated: true},
		{name: "Codex decision-less rewrite allows", host: preToolUseCodex, updatedInput: rewrite, wantDecision: "allow", wantUpdated: true},
		{name: "Codex dontAsk rewrite allows", host: preToolUseCodex, permissionMode: "dontAsk", updatedInput: rewrite, wantDecision: "allow", wantUpdated: true},
		{name: "Codex explicit allow", host: preToolUseCodex, decision: "allow", updatedInput: rewrite, wantDecision: "allow", wantUpdated: true},
		{name: "Codex ask fails closed", host: preToolUseCodex, decision: "ask", updatedInput: rewrite, wantDecision: "deny"},
		{name: "Claude dontAsk deny discards rewrite", host: preToolUseClaude, permissionMode: "dontAsk", decision: "deny", updatedInput: rewrite, wantDecision: "deny"},
		{name: "Claude dontAsk defer discards rewrite", host: preToolUseClaude, permissionMode: "dontAsk", decision: "defer", updatedInput: rewrite, wantDecision: "defer"},
		{name: "Codex allow without rewrite restores prompt", host: preToolUseCodex, decision: "allow"},
		{name: "advisory without rewrite", host: preToolUseClaude},
	} {
		t.Run(tt.name, func(t *testing.T) {
			encoded := captureHookStdout(t, func() {
				emitPreToolUseForHost(tt.host, tt.permissionMode, HookOutput{HookSpecificOutput: &HookSpecificOutput{
					HookEventName:      "PreToolUse",
					PermissionDecision: tt.decision,
					UpdatedInput:       tt.updatedInput,
				}})
			})
			var output struct {
				HookSpecificOutput map[string]json.RawMessage `json:"hookSpecificOutput"`
			}
			if err := json.Unmarshal([]byte(encoded), &output); err != nil || output.HookSpecificOutput == nil {
				t.Fatalf("invalid PreToolUse output: %v\n%s", err, encoded)
			}
			hso := output.HookSpecificOutput
			rawDecision, hasDecision := hso["permissionDecision"]
			if hasDecision != (tt.wantDecision != "") {
				t.Fatalf("permissionDecision = %s, want decision %q with omission when empty", rawDecision, tt.wantDecision)
			}
			if hasDecision {
				var decision string
				if err := json.Unmarshal(rawDecision, &decision); err != nil || decision != tt.wantDecision {
					t.Fatalf("permissionDecision = %s, want %q", rawDecision, tt.wantDecision)
				}
			}
			rawUpdated, hasUpdated := hso["updatedInput"]
			if hasUpdated != tt.wantUpdated {
				t.Fatalf("updatedInput present = %v, want %v: %s", hasUpdated, tt.wantUpdated, encoded)
			}
			if hasUpdated {
				var updated map[string]any
				if err := json.Unmarshal(rawUpdated, &updated); err != nil || !equalJSONValue(updated, tt.updatedInput) {
					t.Fatalf("updatedInput = %s, want %#v", rawUpdated, tt.updatedInput)
				}
			}
		})
	}
}

func TestRunCodexLocalizationAuthRewriteAllowsInput(t *testing.T) {
	configureLocalizationTerminalTestHome(t)
	identity := beginTestLocalizationTurn(t, t.Name(), "prompt", t.TempDir())
	input := map[string]any{
		"operation": "localize",
		"task":      "literal symptom",
		"options":   map[string]any{"new_user_task": true, "keep": "value"},
	}
	payload := preToolPayload(t, gortexMCPToolPrefix+"explore", "tool-use", identity, input)
	encoded := captureHookStdout(t, func() { runCodex(payload, 0, CodexModeEnrich) })
	var output HookOutput
	if err := json.Unmarshal([]byte(encoded), &output); err != nil || output.HookSpecificOutput == nil {
		t.Fatalf("invalid Codex PreToolUse output: %v\n%s", err, encoded)
	}
	hso := output.HookSpecificOutput
	if hso.PermissionDecision != "allow" {
		t.Fatalf("Codex localization rewrite decision = %q, want allow", hso.PermissionDecision)
	}
	if token, ok := hso.UpdatedInput[localizationauth.ArgumentKey].(string); !ok || token == "" {
		t.Fatalf("Codex localization rewrite lost auth token: %#v", hso.UpdatedInput)
	}
	for key, want := range input {
		if got := hso.UpdatedInput[key]; !equalJSONValue(got, want) {
			t.Fatalf("updatedInput[%q] = %#v, want %#v", key, got, want)
		}
	}
}

func TestRunCodexLocalizationDenyDropsAuthRewrite(t *testing.T) {
	configureLocalizationTerminalTestHome(t)
	identity := beginTestLocalizationTurn(t, t.Name(), "prompt", t.TempDir())
	previousReachable := daemonReachableFn
	daemonReachableFn = func() bool { return true }
	t.Cleanup(func() { daemonReachableFn = previousReachable })

	payload := preToolPayload(t, gortexMCPToolPrefix+"read", "tool-use", identity, map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "internal/hooks/pretooluse.go"},
	})
	encoded := captureHookStdout(t, func() { runCodex(payload, 0, CodexModeDeny) })
	var output HookOutput
	if err := json.Unmarshal([]byte(encoded), &output); err != nil || output.HookSpecificOutput == nil {
		t.Fatalf("invalid Codex PreToolUse output: %v\n%s", err, encoded)
	}
	hso := output.HookSpecificOutput
	if hso.PermissionDecision != "deny" {
		t.Fatalf("Codex localization decision = %q, want deny", hso.PermissionDecision)
	}
	if hso.UpdatedInput != nil {
		t.Fatalf("Codex deny carried incompatible updatedInput: %#v", hso.UpdatedInput)
	}
}
