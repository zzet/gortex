package hooks

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLocalizationTerminalHookAllowsExplicitChangeContinuation(t *testing.T) {
	configureLocalizationTerminalTestHome(t)
	identity := beginTestLocalizationTurn(t, "same-user-change", "prompt", t.TempDir())
	if !markLocalizationTerminal(identity, localizationTerminalContractV2) {
		t.Fatal("could not retain terminal localization")
	}
	briefing := rulePreamble()
	if !strings.Contains(briefing, "location-only") || !strings.Contains(briefing, "options:{continue_task:true}") {
		t.Error("SessionStart guidance does not distinguish location-only from explicit same-request continuation")
	}

	tool := gortexMCPToolPrefix + "explore"
	const task = "Drop stale candidates when Storage.Load refreshes its index"
	ordinary := preToolPayload(t, tool, "ordinary-task", identity, map[string]any{
		"operation": "task", "task": task,
	})
	output := captureHookStdout(t, func() { runPreToolUse(ordinary, 0, ModeDeny) })
	var decoded HookOutput
	if err := json.Unmarshal([]byte(output), &decoded); err != nil {
		t.Fatalf("decode PreToolUse output: %v; output=%q", err, output)
	}
	permission := decoded.HookSpecificOutput
	if permission == nil || permission.PermissionDecision != "deny" || permission.PermissionDecisionReason != localizationTerminalDenyReason {
		t.Fatalf("ordinary navigation did not receive the terminal denial: %q", output)
	}

	captureTerminalAuthToken(t, identity, tool, "explicit-continuation", map[string]any{
		"operation": "task", "task": task, "options": map[string]any{"continue_task": true},
	})
	if !hasLocalizationTerminal(identity) {
		t.Fatal("PreToolUse dropped the marker before the server accepted the continuation")
	}
}
