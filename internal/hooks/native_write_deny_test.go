package hooks

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var nativeWriteTools = []string{"Edit", "Write", "MultiEdit"}

// nativeWriteFixture tracks a real primary checkout with linked worktrees.
// Every a.go is indexed, including the worktrees' copies; nothing else is.
func nativeWriteFixture(t *testing.T) linkedCheckoutFixture {
	t.Helper()
	withSessionDir(t)
	withEditBlocking(t, false)
	withDaemonReachable(t, true)
	stubToolsRegisteredProbe(t, true, true)
	f := newLinkedCheckoutFixture(t)
	stubTrackedRepos(t, f.primary)
	stubFileIndexScopeBy(t, func(_, path string) fileIndexStatus {
		if filepath.Base(path) == "a.go" {
			return indexedStatus(1)
		}
		return indexedStatus(0)
	})
	return f
}

func runNativeWrite(t *testing.T, mode Mode, tool, cwd, path string) HookSpecificOutput {
	t.Helper()
	payload := mustJSON(t, map[string]any{
		"hook_event_name": "PreToolUse",
		"session_id":      "native-write",
		"tool_name":       tool,
		"cwd":             cwd,
		"tool_input":      map[string]any{"file_path": path},
	})
	out := captureHookStdout(t, func() { runPreToolUse(payload, 0, mode) })
	if out == "" {
		return HookSpecificOutput{}
	}
	hso := decodeHookOutput(t, out).HookSpecificOutput
	require.NotNil(t, hso, out)
	return *hso
}

// requireUngoverned checks the answer a write gets where nothing blocks it:
// advice for Edit and Write, and silence for MultiEdit.
func requireUngoverned(t *testing.T, tool string, got HookSpecificOutput) {
	t.Helper()
	if tool == "MultiEdit" {
		require.Equal(t, HookSpecificOutput{}, got)
		return
	}
	require.Empty(t, got.PermissionDecision, tool)
	require.Contains(t, got.AdditionalContext, tool+" of ")
	require.NotContains(t, got.AdditionalContext, "BLOCKED")
}

func TestDenyModeBlocksNativeWritesOfIndexedSource(t *testing.T) {
	f := nativeWriteFixture(t)
	target := filepath.Join(f.primary, "a.go")
	for _, tool := range nativeWriteTools {
		t.Run(tool, func(t *testing.T) {
			for name, call := range map[string][2]string{
				"from the root":           {f.primary, target},
				"relative":                {f.primary, "a.go"},
				"from a subdirectory":     {filepath.Join(f.primary, "pkg"), target},
				"from another repository": {t.TempDir(), target},
				"from a linked worktree":  {f.target, target},
			} {
				got := runNativeWrite(t, ModeDeny, tool, call[0], call[1])
				require.Equal(t, "deny", got.PermissionDecision, name)
				require.Contains(t, got.PermissionDecisionReason, "BLOCKED: "+tool+" of ", name)
				require.Contains(t, got.PermissionDecisionReason, "edit(operation:", name)
				require.Contains(t, got.PermissionDecisionReason, editBlockingEnvVar+"=0", name)
				require.Empty(t, got.AdditionalContext, name)
			}
		})
	}
}

func TestDenyModeAllowsOtherNativeWrites(t *testing.T) {
	f := nativeWriteFixture(t)
	for _, tool := range nativeWriteTools {
		t.Run(tool, func(t *testing.T) {
			for name, call := range map[string][2]string{
				"new file":       {f.primary, filepath.Join(f.primary, "new.go")},
				"data file":      {f.primary, filepath.Join(f.primary, "a.txt")},
				"untracked repo": {f.primary, filepath.Join(t.TempDir(), "a.go")},
			} {
				require.Equal(t, HookSpecificOutput{}, runNativeWrite(t, ModeDeny, tool, call[0], call[1]), name)
			}
			for name, cwd := range map[string]string{
				"linked worktree from the primary": f.primary,
				"linked worktree from itself":      f.target,
			} {
				got := runNativeWrite(t, ModeDeny, tool, cwd, filepath.Join(f.target, "a.go"))
				requireUngoverned(t, tool, got)
				if tool != "MultiEdit" {
					require.Contains(t, got.AdditionalContext, worktreeViewSelector(f.target), name)
				}
			}
		})
	}

	t.Run("linked worktree tracked directly", func(t *testing.T) {
		stubTrackedRepos(t, f.primary, f.target)
		for _, tool := range nativeWriteTools {
			requireUngoverned(t, tool, runNativeWrite(t, ModeDeny, tool, f.target, "a.go"))
		}
	})
	t.Run("embedded linked worktree", func(t *testing.T) {
		primary, worktree := worktreeFixture(t)
		stubTrackedRepos(t, primary)
		stubIndexedFile(t, true, 1)
		for _, tool := range nativeWriteTools {
			got := runNativeWrite(t, ModeDeny, tool, worktree, filepath.Join(worktree, "src", "new.py"))
			require.Empty(t, got.PermissionDecision, tool)
			got = runNativeWrite(t, ModeDeny, tool, worktree, filepath.Join(primary, "src", "app.py"))
			require.Equal(t, "deny", got.PermissionDecision, tool)
		}
	})
}

func TestOtherModesKeepNativeWritesAdvisory(t *testing.T) {
	f := nativeWriteFixture(t)
	for _, mode := range []Mode{ModeEnrich, ModeConsultUnlock, ModeAdaptiveNudge} {
		for _, tool := range nativeWriteTools {
			t.Run(mode.String()+"/"+tool, func(t *testing.T) {
				// Past the nudge threshold, so a write counted as a denied
				// fallback would show here.
				for range nudgeThreshold + 1 {
					requireUngoverned(t, tool, runNativeWrite(t, mode, tool, f.primary, "a.go"))
				}
			})
		}
	}
}

func TestDenyModeNativeWriteOptOut(t *testing.T) {
	f := nativeWriteFixture(t)
	for _, value := range []string{"0", "false", "no", "off"} {
		t.Setenv(editBlockingEnvVar, value)
		for _, tool := range nativeWriteTools {
			requireUngoverned(t, tool, runNativeWrite(t, ModeDeny, tool, f.primary, "a.go"))
		}
	}
}

func TestDenyModeKeepsShellWritesAdvisory(t *testing.T) {
	f := nativeWriteFixture(t)
	call := HookInput{ToolName: "Bash", CWD: f.primary, ToolInput: map[string]any{"command": "sed -i 's/a/b/' a.go"}}
	result := ModeDeny.evaluateToolCall(call, false, 0)
	require.False(t, result.deny)
	require.Contains(t, result.context, "A shell write goes around the graph")
}

func TestDenyModeNativeWritesStandDown(t *testing.T) {
	f := nativeWriteFixture(t)
	t.Run("tools absent", func(t *testing.T) {
		stubToolsRegisteredProbe(t, false, true)
		for i, tool := range nativeWriteTools {
			got := runNativeWrite(t, ModeDeny, tool, f.primary, "a.go")
			require.Empty(t, got.PermissionDecision, tool)
			require.Equal(t, i == 0, got.AdditionalContext == toolsAbsentNotice, tool)
		}
	})
	t.Run("daemon down", func(t *testing.T) {
		withDaemonReachable(t, false)
		for _, tool := range nativeWriteTools {
			require.Empty(t, runNativeWrite(t, ModeDeny, tool, f.primary, "a.go").PermissionDecision, tool)
		}
	})
	t.Run("writes refused for the checkout", func(t *testing.T) {
		st := indexedStatus(1)
		st.ReadOnly, st.MutationKnown = true, true
		stubFileIndexScope(t, st)
		for _, tool := range nativeWriteTools {
			got := runNativeWrite(t, ModeDeny, tool, f.primary, "a.go")
			require.Empty(t, got.PermissionDecision, tool)
			require.Contains(t, got.AdditionalContext, "native reads and edits are allowed", tool)
		}
	})
}

// A refused write changed nothing, so the Stop briefing must not claim it.
func TestRefusedNativeWriteIsNotCredited(t *testing.T) {
	f := nativeWriteFixture(t)
	target := filepath.Join(f.primary, "a.go")
	for _, tool := range nativeWriteTools {
		require.Equal(t, "deny", runNativeWrite(t, ModeDeny, tool, f.primary, target).PermissionDecision)
	}
	require.Empty(t, loadSessionState("native-write").WrittenPaths)

	runNativeWrite(t, ModeEnrich, "Edit", f.primary, target)
	require.Equal(t, []string{target}, loadSessionState("native-write").WrittenPaths)

	t.Run("antigravity", func(t *testing.T) {
		withSessionDir(t)
		payload := agyPayload(t, "agy", map[string]any{
			"workspacePaths": []string{f.primary}, "stepIdx": 1,
			"toolCall": map[string]any{"name": "write_to_file", "args": map[string]any{"TargetFile": target}},
		})
		require.Equal(t, "deny", agyDecision(t, mustAgy(t, payload, ModeDeny)).Decision)
		require.Empty(t, loadSessionState("agy").WrittenPaths)
		mustAgy(t, payload, ModeEnrich)
		require.Equal(t, []string{target}, loadSessionState("agy").WrittenPaths)
	})
}

func TestDenyModeBlocksNativeWritesOnOtherHosts(t *testing.T) {
	f := nativeWriteFixture(t)
	hosts := map[string]func(t *testing.T, mode Mode, path string) string{
		"copilot create": func(t *testing.T, mode Mode, path string) string {
			out, _ := handleCopilot(mustJSON(t, map[string]any{
				"hookEventName": "preToolUse", "sessionId": "s", "cwd": f.primary,
				"toolName": "create", "toolArgs": map[string]any{"path": path},
			}), 0, mode)
			return out
		},
		"copilot edit": func(t *testing.T, mode Mode, path string) string {
			out, _ := handleCopilot(mustJSON(t, map[string]any{
				"hookEventName": "preToolUse", "sessionId": "s", "cwd": f.primary,
				"toolName": "edit", "toolArgs": map[string]any{"path": path},
			}), 0, mode)
			return out
		},
		"kimi Edit": func(t *testing.T, mode Mode, path string) string {
			setHookCWD(f.primary)
			defer setHookCWD("")
			return captureHookStdout(t, func() {
				runKimiPreToolUse("Edit", map[string]any{"file_path": path}, "s", 0, mode)
			})
		},
		"opencode edit": func(t *testing.T, mode Mode, path string) string {
			return string(mustJSON(t, handleOpenCode(mustJSON(t, map[string]any{
				"event": "tool.execute.before", "session_id": "s", "cwd": f.primary,
				"tool_name": "edit", "tool_input": map[string]any{"file_path": path},
			}), 0, mode)))
		},
		"pi Write": func(t *testing.T, mode Mode, path string) string {
			return string(mustJSON(t, handlePi(mustJSON(t, map[string]any{
				"event": "tool_call", "session_id": "s", "cwd": f.primary,
				"tool_name": "Write", "tool_input": map[string]any{"file_path": path},
			}), 0, mode)))
		},
		"antigravity replace_file_content": func(t *testing.T, mode Mode, path string) string {
			out, _ := handleAntigravity(mustJSON(t, map[string]any{
				"conversationId": "s", "workspacePaths": []string{f.primary},
				"toolCall": map[string]any{"name": "replace_file_content", "args": map[string]any{"TargetFile": path}},
			}), 0, mode, "PreToolUse")
			return out
		},
	}
	for name, run := range hosts {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, run(t, ModeDeny, filepath.Join(f.primary, "a.go")), "BLOCKED: ")
			require.NotContains(t, run(t, ModeDeny, filepath.Join(f.primary, "new.go")), "BLOCKED: ")
			require.NotContains(t, run(t, ModeDeny, filepath.Join(f.target, "a.go")), "BLOCKED: ")
			require.NotContains(t, run(t, ModeEnrich, filepath.Join(f.primary, "a.go")), "BLOCKED: ")
		})
	}
}

func TestCodexDenyBlocksPatchesOfIndexedSource(t *testing.T) {
	f := nativeWriteFixture(t)
	run := func(t *testing.T, mode CodexMode, lines ...string) HookSpecificOutput {
		t.Helper()
		patch := "*** Begin Patch\n" + strings.Join(lines, "\n") + "\n*** End Patch\n"
		payload := mustJSON(t, map[string]any{
			"hook_event_name": "PreToolUse", "session_id": "codex-patch", "cwd": f.primary,
			"tool_name": "apply_patch", "tool_input": map[string]any{"command": patch},
		})
		out := captureHookStdout(t, func() { runCodex(payload, 0, mode) })
		if out == "" {
			return HookSpecificOutput{}
		}
		hso := decodeHookOutput(t, out).HookSpecificOutput
		require.NotNil(t, hso, out)
		return *hso
	}
	update := []string{"*** Update File: a.go", "@@", "-func Target() {}", "+func Target() int { return 1 }"}
	create := []string{"*** Add File: new.go", "+package fixture"}

	for name, lines := range map[string][]string{
		"update":                  update,
		"new file and update":     append(append([]string{}, create...), update...),
		"add over an indexed one": {"*** Add File: a.go", "+package fixture"},
	} {
		got := run(t, CodexModeDeny, lines...)
		require.Equal(t, "deny", got.PermissionDecision, name)
		require.Contains(t, got.PermissionDecisionReason, "edit(operation:", name)
	}
	require.Empty(t, loadSessionState("codex-patch").WrittenPaths, "a refused patch wrote nothing")

	for name, lines := range map[string][]string{
		"new file":         create,
		"deletion":         {"*** Delete File: a.go"},
		"linked worktree":  {"*** Update File: " + filepath.Join(f.target, "a.go"), "@@", "-func Target() {}", "+func Other() {}"},
		"header in a diff": {"*** Update File: notes.txt", "@@", "+*** Update File: a.go"},
	} {
		require.Equal(t, HookSpecificOutput{}, run(t, CodexModeDeny, lines...), name)
	}
	for _, mode := range []CodexMode{CodexModeEnrich, CodexModeRewrite, CodexModeSuppress} {
		require.Equal(t, HookSpecificOutput{}, run(t, mode, update...), mode.String())
	}
	require.Contains(t, loadSessionState("codex-patch").WrittenPaths, filepath.Join(f.primary, "a.go"))

	withDaemonReachable(t, false)
	require.Equal(t, HookSpecificOutput{}, run(t, CodexModeDeny, update...), "daemon down")
}

// GORTEX_HOOK_BLOCK_EDIT keeps the reach it had before deny governed writes.
func TestEditBlockingLeavesMultiEditToDeny(t *testing.T) {
	f := nativeWriteFixture(t)
	withEditBlocking(t, true)
	require.Equal(t, HookSpecificOutput{}, runNativeWrite(t, ModeConsultUnlock, "MultiEdit", f.primary, "a.go"))
	require.Equal(t, HookSpecificOutput{}, runNativeWrite(t, ModeDeny, "MultiEdit", f.target, "a.go"))
	require.Equal(t, "deny", runNativeWrite(t, ModeDeny, "MultiEdit", f.primary, "a.go").PermissionDecision)
	require.Equal(t, "deny", runNativeWrite(t, ModeConsultUnlock, "Edit", f.primary, "a.go").PermissionDecision)
}
