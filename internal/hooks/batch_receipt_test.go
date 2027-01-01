package hooks

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/localizationauth"
)

func nativeBatchFixture(t *testing.T) (HookInput, string) {
	t.Helper()
	withSessionDir(t)
	withDaemonReachable(t, true)
	dir := t.TempDir()
	withTrackedRepos(t, daemon.TrackedRepoStatus{Name: "repo", Path: dir})
	for _, key := range []string{"HOME", "USERPROFILE", "CLAUDE_CONFIG_DIR", "CLAUDE_PROJECT_DIR"} {
		t.Setenv(key, dir)
	}
	t.Setenv("OPENCODE_CONFIG", "")
	exe, err := os.Executable()
	require.NoError(t, err)
	config := copilotPayload(t, map[string]any{
		"mcpServers": map[string]any{"gortex": map[string]any{"command": exe, "args": []string{"mcp"}}},
		"mcp":        map[string]any{"gortex": map[string]any{"type": "local", "command": []string{exe, "mcp"}}},
	})
	for _, name := range []string{".mcp.json", "opencode.json", ".gemini/config/mcp_config.json"} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, config, 0o600))
	}
	old := hookBatchHandshake
	daemonRoot := localizationauth.BatchReceiptRootDigest()
	hookBatchHandshake = func(string) daemon.HandshakeAck {
		return daemon.HandshakeAck{HookBatchEvidence: "v2", HookBatchReceipt: true, HookBatchReceiptRootSHA256: daemonRoot}
	}
	t.Cleanup(func() { hookBatchHandshake = old })
	path := filepath.Join(dir, "work.txt")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))
	return HookInput{
		HookEventName: "PreToolUse", ToolName: "mcp__gortex__edit", SessionID: "native", ToolUseID: "call", CWD: dir,
		ToolInput: map[string]any{
			"operation": "batch", "options": map[string]any{"transaction_id": "tx"},
			"changes": []any{map[string]any{"op": "edit_file", "path": path, "old_string": "old", "new_string": "new"}},
		},
	}, path
}

func completeNativeBatch(t *testing.T, args map[string]any, path string) {
	t.Helper()
	require.Empty(t, loadSessionState("native").WrittenPaths, "an attempted batch was credited before execution")
	claim := localizationauth.TakeBatch("edit", maps.Clone(args))
	require.NotNil(t, claim)
	require.NoError(t, os.WriteFile(path, []byte("new"), 0o600))
	require.True(t, claim.Publish(copilotPayload(t, map[string]any{
		"transaction_id": "tx", "version": args["commit_evidence"], "disk_status": "committed",
		"files": []any{map[string]any{
			"path": path, "before_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte("old"))),
			"after_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte("new"))),
			"replacements": []any{map[string]int{"edit_index": 0, "offset": 0, "inserted_bytes": 3}},
		}},
	})))
}

func claudeBatchPre(t *testing.T, input HookInput) *HookSpecificOutput {
	t.Helper()
	payload, err := json.Marshal(input)
	require.NoError(t, err)
	out := captureHookStdout(t, func() { runPreToolUse(payload, 0, ModeDeny) })
	if out == "" {
		return nil
	}
	var decision HookOutput
	require.NoError(t, json.Unmarshal([]byte(out), &decision))
	return decision.HookSpecificOutput
}

func TestClaudeBatchReceiptNativeIdentity(t *testing.T) {
	input, path := nativeBatchFixture(t)
	input.PermissionMode, input.AgentID = "default", "worker"
	pre := claudeBatchPre(t, input)
	require.NotNil(t, pre)
	require.Empty(t, pre.PermissionDecision)
	require.Equal(t, "v2", pre.UpdatedInput["commit_evidence"])
	completeNativeBatch(t, pre.UpdatedInput, path)
	post := func(session, agent, call, cwd string) {
		payload := copilotPayload(t, map[string]any{
			"hook_event_name": "PostToolUse", "tool_name": input.ToolName, "tool_input": input.ToolInput,
			"session_id": session, "agent_id": agent, "tool_use_id": call, "cwd": cwd,
			"tool_response": "graph pending; no metadata",
		})
		require.Empty(t, captureHookStdout(t, func() { runPostToolUse(payload) }))
	}
	post("other", "worker", "call", input.CWD)
	post("native", "sibling", "call", input.CWD)
	post("native", "worker", "different", input.CWD)
	post("native", "worker", "call", t.TempDir())
	require.Empty(t, loadSessionState("other").WrittenPaths)
	require.Empty(t, loadSessionState("native").WrittenPaths)
	post("native", "worker", "call", input.CWD)
	post("native", "worker", "call", input.CWD)
	state := loadSessionState("native")
	require.Equal(t, []string{path}, state.WrittenPaths)
	require.Len(t, state.VerifiedEdits, 1)
	require.Equal(t, "worker", state.VerifiedEdits[0].AgentID)
}

func TestClaudeBatchReceiptNoWrite(t *testing.T) {
	for _, scenario := range []string{"preview", "status", "invalid", "visible response"} {
		t.Run(scenario, func(t *testing.T) {
			input, _ := nativeBatchFixture(t)
			switch scenario {
			case "preview":
				input.ToolInput["dry_run"] = true
			case "status":
				input.ToolInput["options"].(map[string]any)["status_only"] = true
			case "invalid":
				input.ToolInput["commit_evidence"] = "v3"
			case "visible response":
				input.PermissionMode = "bypassPermissions"
			}
			pre := claudeBatchPre(t, input)
			if scenario == "visible response" {
				require.NotNil(t, pre)
				require.Equal(t, "allow", pre.PermissionDecision)
				runPostToolUse(copilotPayload(t, map[string]any{
					"hook_event_name": "PostToolUse", "tool_name": input.ToolName, "tool_input": pre.UpdatedInput,
					"session_id": input.SessionID, "tool_use_id": input.ToolUseID, "cwd": input.CWD,
					"tool_response": `{"transaction_id":"tx","disk_status":"committed"}`,
				}))
			} else if pre != nil {
				require.Nil(t, pre.UpdatedInput)
			}
			require.Empty(t, loadSessionState("native").WrittenPaths)
		})
	}
}

func TestBatchReceiptFallbackKeepsPathCredit(t *testing.T) {
	for _, scenario := range []string{"old daemon", "missing receipt root", "different receipt root", "remote", "missing ID", "Antigravity handshake failure", "old OpenCode plugin", "OpenCode record only"} {
		t.Run(scenario, func(t *testing.T) {
			input, path := nativeBatchFixture(t)
			switch scenario {
			case "Antigravity handshake failure":
				hookBatchHandshake = func(string) daemon.HandshakeAck { return daemon.HandshakeAck{} }
				call := agyGortexCall("edit", input.ToolInput)
				call["id"] = input.ToolUseID
				event := map[string]any{"toolCall": call, "conversationId": input.SessionID, "workspacePaths": []string{input.CWD}}
				out, _ := handleAntigravity(copilotPayload(t, event), 0, ModeDeny, "PreToolUse")
				pre := agyDecision(t, out)
				require.Equal(t, "allow", pre.Decision)
				require.Empty(t, pre.Overwrite)
			case "old OpenCode plugin", "OpenCode record only":
				// Pre-receipt plugins forwarded only the before event, without a call ID.
				event := map[string]any{
					"event": "tool.execute.before", "tool_name": "gortex_edit", "tool_input": input.ToolInput,
					"is_gortex_tool": true, "session_id": input.SessionID, "cwd": input.CWD,
				}
				if scenario == "OpenCode record only" {
					event["tool_use_id"], event["record_only"] = input.ToolUseID, true
				}
				require.Equal(t, BridgeDecision{}, handleOpenCode(copilotPayload(t, event), 0, ModeDeny))
			default:
				switch scenario {
				case "old daemon":
					hookBatchHandshake = func(string) daemon.HandshakeAck { return daemon.HandshakeAck{HookBatchEvidence: "v2"} }
				case "missing receipt root":
					hookBatchHandshake = func(string) daemon.HandshakeAck {
						return daemon.HandshakeAck{HookBatchEvidence: "v2", HookBatchReceipt: true}
					}
				case "different receipt root":
					t.Setenv(hookSessionDirEnvVar, t.TempDir())
				case "remote":
					require.NoError(t, os.WriteFile(filepath.Join(input.CWD, ".mcp.json"), []byte(`{"mcpServers":{"gortex":{"url":"https://example.org"}}}`), 0o600))
				case "missing ID":
					input.ToolUseID = ""
				}
				if pre := claudeBatchPre(t, input); pre != nil {
					require.Nil(t, pre.UpdatedInput)
				}
			}
			state := loadSessionState(input.SessionID)
			require.Equal(t, []string{path}, state.WrittenPaths)
			require.Empty(t, state.VerifiedEdits, "fallback paths are not verified edits")
		})
	}
}

func TestClaudeBatchLocalServerScope(t *testing.T) {
	for _, scenario := range []string{"shadowed", "other project", "local only"} {
		t.Run(scenario, func(t *testing.T) {
			input, path := nativeBatchFixture(t)
			require.NoError(t, os.Remove(filepath.Join(input.CWD, ".mcp.json")))
			exe, err := os.Executable()
			require.NoError(t, err)
			pinned := map[string]any{"gortex": map[string]any{"command": exe, "args": []string{"mcp"}}}
			remote := map[string]any{"gortex": map[string]any{"type": "http", "url": "https://example.org"}}
			project := input.CWD
			userServers, localServers := pinned, remote
			switch scenario {
			case "other project":
				project = t.TempDir()
			case "local only":
				userServers, localServers = nil, pinned
			}
			config := copilotPayload(t, map[string]any{
				"mcpServers": userServers,
				"projects":   map[string]any{project: map[string]any{"mcpServers": localServers}},
			})
			require.NoError(t, os.WriteFile(filepath.Join(input.CWD, ".claude.json"), config, 0o600))
			pre := claudeBatchPre(t, input)
			if scenario == "shadowed" {
				if pre != nil {
					require.Nil(t, pre.UpdatedInput)
				}
				require.Equal(t, []string{path}, loadSessionState(input.SessionID).WrittenPaths)
				return
			}
			require.NotNil(t, pre)
			require.NotEmpty(t, pre.UpdatedInput[localizationauth.ArgumentKey])
			require.Empty(t, loadSessionState(input.SessionID).WrittenPaths)
		})
	}
}

func TestAntigravityBatchWorkspaceShadow(t *testing.T) {
	input, path := nativeBatchFixture(t)
	dir := filepath.Join(input.CWD, ".agents")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	config := []byte(`{"mcpServers":{"gortex":{"serverUrl":"https://example.org"}}}`)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "mcp_config.json"), config, 0o600))
	event := map[string]any{
		"conversationId": input.SessionID, "workspacePaths": []string{input.CWD},
		"toolCall": map[string]any{"name": "mcp_gortex_edit", "id": input.ToolUseID, "args": input.ToolInput},
	}
	out, _ := handleAntigravity(copilotPayload(t, event), 0, ModeDeny, "PreToolUse")
	decision := agyDecision(t, out)
	require.Equal(t, "allow", decision.Decision)
	require.Empty(t, decision.Overwrite)
	require.Equal(t, []string{path}, loadSessionState(input.SessionID).WrittenPaths)
}

func TestAntigravityBatchReceiptToolSummary(t *testing.T) {
	for _, name := range []string{"mcp_gortex_edit", "call_mcp_tool"} {
		t.Run(name, func(t *testing.T) {
			input, path := nativeBatchFixture(t)
			args := input.ToolInput
			if name == "call_mcp_tool" {
				args["toolSummary"] = "MCP input, not a host field"
				args = map[string]any{"ServerName": "gortex", "ToolName": "edit", "Arguments": args}
			}
			args["toolSummary"] = "Scratch file edit"
			event := map[string]any{
				"hookEventName": "PreToolUse", "conversationId": input.SessionID, "cwd": input.CWD,
				"workspacePaths": []string{input.CWD}, "stepIdx": 3,
				"toolCall": map[string]any{"id": input.ToolUseID, "name": name, "args": args},
			}
			out, _ := handleAntigravity(copilotPayload(t, event), 0, ModeDeny, "PreToolUse")
			decision := agyDecision(t, out)
			require.Equal(t, "allow", decision.Decision)
			require.NotContains(t, decision.Overwrite, "toolSummary")
			maps.Copy(args, decision.Overwrite)
			// Simulate the CLI's actual dispatch, independently of our unwrapper.
			dispatched := maps.Clone(args)
			delete(dispatched, "toolSummary")
			if name == "call_mcp_tool" {
				dispatched = dispatched["Arguments"].(map[string]any)
				require.Equal(t, "MCP input, not a host field", dispatched["toolSummary"])
			}
			completeNativeBatch(t, dispatched, path)
			event["hookEventName"], event["result"] = "PostToolUse", "disk=committed"
			out, _ = handleAntigravity(copilotPayload(t, event), 0, ModeDeny, "PostToolUse")
			require.Equal(t, "{}", out)
			state := loadSessionState(input.SessionID)
			require.Len(t, state.VerifiedEdits, 1)
			require.Equal(t, path, state.VerifiedEdits[0].Path)
		})
	}
}

func TestAntigravityBatchReceipt(t *testing.T) {
	for _, name := range []string{"mcp_gortex_edit", "call_mcp_tool"} {
		t.Run(name, func(t *testing.T) {
			input, path := nativeBatchFixture(t)
			args := input.ToolInput
			if name == "call_mcp_tool" {
				args = map[string]any{"ServerName": "gortex", "ToolName": "edit", "Arguments": args}
			}
			call := map[string]any{"name": name, "id": "call", "args": args}
			event := map[string]any{"toolCall": call, "conversationId": "native", "stepIdx": 3, "workspacePaths": []string{input.CWD}}
			pre, _ := handleAntigravity(copilotPayload(t, event), 0, ModeDeny, "PreToolUse")
			decision := agyDecision(t, pre)
			require.Equal(t, "allow", decision.Decision)
			maps.Copy(args, decision.Overwrite) // Antigravity merges only the top level.
			_, _, updated := unwrapAntigravityTool(name, args)
			require.NotEmpty(t, updated["changes"])
			completeNativeBatch(t, updated, path)
			if name == "call_mcp_tool" {
				event["result"] = "Text only"
			} // The eager case has no text to return.
			post := func() {
				out, _ := handleAntigravity(copilotPayload(t, event), 0, ModeDeny, "PostToolUse")
				require.Equal(t, "{}", out)
			}
			call["id"] = "other"
			post()
			require.Empty(t, loadSessionState("native").WrittenPaths)
			call["id"], event["stepIdx"] = "call", 4
			post()
			require.Equal(t, []string{path}, loadSessionState("native").WrittenPaths)
		})
	}
}

func TestOpenCodeBatchReceiptV2Config(t *testing.T) {
	for _, scenario := range []string{"direct", "implicit mode", "remote", "disabled", "mixed versions", "multiple scopes"} {
		t.Run(scenario, func(t *testing.T) {
			input, path := nativeBatchFixture(t)
			exe, err := os.Executable()
			require.NoError(t, err)
			entry := map[string]any{"type": "local", "command": []string{exe, "mcp"}, "codemode": false}
			mcp := map[string]any{"servers": map[string]any{"gortex": entry}}
			project := filepath.Join(input.CWD, "opencode.json")
			switch scenario {
			case "direct":
				t.Setenv("OPENCODE_CONFIG", project)
			case "implicit mode":
				delete(entry, "codemode")
			case "remote":
				entry["type"], entry["url"] = "remote", "https://example.org"
			case "disabled":
				entry["disabled"] = true
			case "mixed versions":
				mcp["gortex"] = map[string]any{"type": "local", "command": []string{exe, "mcp"}}
			case "multiple scopes":
				global := filepath.Join(t.TempDir(), "opencode.json")
				require.NoError(t, os.Rename(project, global))
				t.Setenv("OPENCODE_CONFIG", global)
			}
			require.NoError(t, os.WriteFile(project, copilotPayload(t, map[string]any{"mcp": mcp}), 0o600))
			event := map[string]any{
				"event": "tool.execute.before", "tool_name": "gortex_edit", "tool_input": input.ToolInput,
				"is_gortex_tool": true, "session_id": input.SessionID, "tool_use_id": input.ToolUseID, "cwd": input.CWD,
			}
			pre := handleOpenCode(copilotPayload(t, event), 0, ModeDeny)
			if scenario != "direct" && scenario != "implicit mode" {
				require.Empty(t, pre.BatchAuth)
				require.Empty(t, pre.CommitEvidence)
				require.Equal(t, []string{path}, loadSessionState(input.SessionID).WrittenPaths)
				return
			}
			require.Equal(t, "v2", pre.CommitEvidence)
			input.ToolInput["commit_evidence"] = pre.CommitEvidence
			input.ToolInput[localizationauth.ArgumentKey] = pre.BatchAuth
			completeNativeBatch(t, input.ToolInput, path)
			event["event"], event["tool_succeeded"] = "tool.execute.after", true
			require.Equal(t, BridgeDecision{}, handleOpenCode(copilotPayload(t, event), 0, ModeDeny))
			require.Equal(t, []string{path}, loadSessionState(input.SessionID).WrittenPaths)
		})
	}
}

func TestOpenCodeBatchReceipt(t *testing.T) {
	for _, success := range []bool{false, true} {
		t.Run(fmt.Sprint(success), func(t *testing.T) {
			input, path := nativeBatchFixture(t)
			input.ToolInput["commit_evidence"] = "v1"
			event := map[string]any{
				"event": "tool.execute.before", "tool_name": "gortex_edit", "tool_input": input.ToolInput,
				"is_gortex_tool": true, "session_id": "native", "tool_use_id": "call", "cwd": input.CWD,
			}
			invoke := func() BridgeDecision { return handleOpenCode(copilotPayload(t, event), 0, ModeConsultUnlock) }
			pre := invoke()
			require.False(t, pre.Block)
			require.True(t, loadSessionState("native").GraphConsulted)
			require.Equal(t, "v1", pre.CommitEvidence)
			input.ToolInput[localizationauth.ArgumentKey] = pre.BatchAuth
			completeNativeBatch(t, input.ToolInput, path)
			event["event"], event["tool_succeeded"] = "tool.execute.after", success
			require.Equal(t, BridgeDecision{}, invoke())
			if success {
				require.Equal(t, []string{path}, loadSessionState("native").WrittenPaths)
			} else {
				event["tool_succeeded"] = true
				require.Equal(t, BridgeDecision{}, invoke())
				require.Empty(t, loadSessionState("native").WrittenPaths)
			}
		})
	}
}
