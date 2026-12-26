package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/daemon"
)

func codexBatchFixture(t *testing.T) (map[string]any, map[string]any) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Stop the project-config walk here even when TMPDIR is under a user's home.
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	t.Setenv("GORTEX_HOOK_LOG", filepath.Join(t.TempDir(), "hooks.jsonl"))
	t.Setenv("CODEX_HOME", t.TempDir())
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := "[mcp_servers.gortex]\ncommand = " + strconv.Quote(binary) + "\nargs = ['mcp']\n"
	if err := os.WriteFile(filepath.Join(os.Getenv("CODEX_HOME"), "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	probe := hookBatchHandshake
	t.Cleanup(func() { hookBatchHandshake = probe })
	hookBatchHandshake = func(string) daemon.HandshakeAck {
		return daemon.HandshakeAck{OK: true, HookBatchEvidence: "v2"}
	}
	path := filepath.Join(root, "file.txt")
	if err := os.WriteFile(path, []byte("new text"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{
		"operation": "batch", "options": map[string]any{"transaction_id": "tx1"},
		"changes": []any{map[string]any{"path": path, "old_string": "private old", "new_string": "new text"}},
	}
	event := map[string]any{
		"hook_event_name": "PreToolUse", "permission_mode": "acceptEdits", "session_id": "codex-session",
		"turn_id": "turn-1", "agent_id": "worker", "tool_use_id": "call-1", "cwd": root,
		"tool_name": "mcp__gortex__edit", "tool_input": args,
	}
	proof := map[string]any{
		"version": "v2", "transaction_id": "tx1", "disk_status": "committed", "graph_status": "pending",
		"files": []any{map[string]any{
			"path": path, "before_sha256": batchDigest([]byte("private old")), "after_sha256": batchDigest([]byte("new text")),
			"replacements": []any{map[string]any{"edit_index": 0, "offset": 0, "inserted_bytes": 8}},
		}},
	}
	return event, proof
}

func codexBatchHook(t *testing.T, event map[string]any, mode CodexMode) string {
	t.Helper()
	data := codexLocalizationPayload(t, event)
	return captureStdout(t, func() { runCodex(data, 0, mode) })
}

func TestCodexBatchAndNativeMutationFollowUp(t *testing.T) {
	for _, which := range []string{"verified", "advisory"} {
		t.Run(which, func(t *testing.T) {
			event, proof := codexBatchFixture(t)
			if which == "verified" {
				event["tool_input"].(map[string]any)["commit_evidence"] = "v2"
			}
			codexBatchHook(t, event, CodexModeEnrich)
			event["hook_event_name"] = "PostToolUse"
			response := map[string]any{"content": []any{}}
			if which == "verified" {
				response["_meta"] = map[string]any{"gortex/commit_evidence": proof}
			}
			event["tool_response"] = response
			codexBatchHook(t, event, CodexModeEnrich)

			root := event["cwd"].(string)
			delete(event, "tool_response")
			event["hook_event_name"] = "PreToolUse"
			event["tool_use_id"] = "single"
			event["tool_input"] = map[string]any{
				"operation": "file", "target": map[string]any{"file": filepath.Join(root, "single.go")},
				"match": "old", "replacement": "new",
			}
			codexBatchHook(t, event, CodexModeEnrich)
			event["tool_name"] = "apply_patch"
			event["tool_use_id"] = "patch"
			event["cwd"] = filepath.Join(root, "pkg")
			event["tool_input"] = map[string]any{"command": "*** Begin Patch\n*** Update File: native.go\n@@\n-old\n+new\n*** End Patch\n"}
			codexBatchHook(t, event, CodexModeEnrich)

			// Only the patch touched an indexed symbol. Missing it would silence the
			// entire follow-up whenever another edit switches on session attribution.
			changed := codexLocalizationPayload(t, map[string]any{
				"repo_root": root, "changed_files": []string{"file.txt", "single.go", "pkg/native.go"},
				"changed_symbols": []any{map[string]any{"id": "pkg/native.go::Patched"}},
			})
			srv := newFakeServer(map[string]string{
				"detect_changes": string(changed), "get_test_targets": "pkg/native_test.go::TestPatched",
				"check_guards": "no guard rule violations", "contracts": "matched: 0 pairs",
			})
			defer srv.Close()
			event["hook_event_name"] = "PostToolUse"
			event["tool_response"] = "Done!"
			payload := codexLocalizationPayload(t, event)
			out := captureStdout(t, func() { runCodex(payload, portFromURL(t, srv.URL)) })
			for _, want := range []string{"mutation follow-up", "1 symbol(s) across 3 file(s)", "pkg/native.go::Patched", "TestPatched"} {
				if !strings.Contains(out, want) {
					t.Fatalf("missing %q in mixed-session follow-up: %s", want, out)
				}
			}
		})
	}
}

func TestCodexNativeWriteHeadersAndPreviews(t *testing.T) {
	event, _ := codexBatchFixture(t)
	root := event["cwd"].(string)
	event["tool_name"] = "gortex__edit_file"
	event["tool_input"] = map[string]any{"path": "preview.go", "dry_run": true}
	codexBatchHook(t, event, CodexModeEnrich)
	event["tool_input"] = map[string]any{"path": "single.go"}
	codexBatchHook(t, event, CodexModeEnrich)
	event["tool_name"] = "apply_patch"
	event["tool_input"] = map[string]any{"command": strings.Join([]string{
		"*** Begin Patch", "*** Add File: a b.go", "+*** Update File: not-a-target.go",
		"*** Update File: old.go", "*** Move to: new.go", "@@", "-removed", "+added",
		"*** Delete File: gone.go", "*** End Patch",
	}, "\r\n")}
	codexBatchHook(t, event, CodexModeEnrich)
	st := loadSessionState("codex-session")
	want := []string{"single.go", filepath.Join(root, "a b.go"), filepath.Join(root, "old.go"), filepath.Join(root, "new.go"), filepath.Join(root, "gone.go")}
	if len(st.WrittenPaths) != len(want) {
		t.Fatalf("unexpected patch targets: %v", st.WrittenPaths)
	}
	for _, path := range want {
		if main, sub := st.writersOf(path); main || !sub {
			t.Fatalf("missing subagent credit for %q: %+v", path, st)
		}
	}
}

func TestCodexBatchAttribution(t *testing.T) {
	for _, version := range []string{"v1", "v2"} {
		t.Run(version, func(t *testing.T) {
			event, proof := codexBatchFixture(t)
			mode := CodexModeRewrite
			if version == "v1" {
				// An explicit request works even without rewrite permission.
				mode = CodexModeEnrich
				event["tool_name"] = "gortex__batch_edit"
				event["permission_mode"] = "default"
				event["tool_input"] = map[string]any{"edits": event["tool_input"].(map[string]any)["changes"], "commit_evidence": version}
				proof["version"] = version
				delete(proof, "graph_status")
			}
			out := codexBatchHook(t, event, mode)
			if version == "v2" {
				hso := decodeHookOutput(t, out).HookSpecificOutput
				if hso == nil || hso.PermissionDecision != "allow" || hso.UpdatedInput["commit_evidence"] != version ||
					hso.UpdatedInput["options"].(map[string]any)["transaction_id"] != "tx1" {
					t.Fatalf("expected a lossless, explicitly allowed rewrite: %s", out)
				}
				event["tool_input"] = hso.UpdatedInput
			} else if out != "" {
				t.Fatalf("explicit v1 changed permissions: %s", out)
			}
			if st := loadSessionState("codex-session"); len(st.WrittenPaths) != 0 {
				t.Fatal("credited the attempt before commit")
			}
			event["hook_event_name"] = "PostToolUse"
			event["tool_response"] = map[string]any{"content": []any{}, "_meta": map[string]any{"gortex/commit_evidence": proof}}
			for range 2 {
				if got := codexBatchHook(t, event, mode); got != "" {
					t.Fatalf("unexpected output: %s", got)
				}
			}
			st := loadSessionState("codex-session")
			path := filepath.Join(event["cwd"].(string), "file.txt")
			main, sub := st.writersOf(path)
			if main || !sub || len(st.WrittenPaths) != 1 || st.WrittenPaths[0] != path || len(st.VerifiedEdits) != 1 ||
				st.VerifiedEdits[0].AgentID != "worker" || len(st.CodexBatches) != 0 {
				t.Fatalf("wrong verified subagent credit: %+v", st)
			}
			data, err := os.ReadFile(sessionStatePath("codex-session"))
			if err != nil || strings.Contains(string(data), "private old") || strings.Contains(string(data), "new text") || strings.Contains(string(data), "replacements") {
				t.Fatalf("unexpected proof/source retained: %v %s", err, data)
			}
		})
	}
}

func TestCodexBatchRewriteGuards(t *testing.T) {
	for _, which := range []string{"default", "plan", "advisory", "review", "remote", "foreign", "old daemon", "unknown daemon", "other server", "preview", "status", "explicit", "unsupported"} {
		t.Run(which, func(t *testing.T) {
			event, _ := codexBatchFixture(t)
			mode := CodexModeRewrite
			args := event["tool_input"].(map[string]any)
			switch which {
			case "default", "plan":
				event["permission_mode"] = which
			case "advisory":
				mode = CodexModeEnrich
			case "review":
				event["review_only"] = true
			case "remote":
				event["tool_target_is_remote"] = true
			case "foreign":
				event["tool_name"] = "mcp__other__edit"
			case "old daemon", "unknown daemon":
				hookBatchHandshake = func(string) daemon.HandshakeAck {
					return daemon.HandshakeAck{OK: true, HookBatchEvidence: map[string]string{"unknown daemon": "future"}[which]}
				}
			case "other server":
				config := []byte("[mcp_servers.gortex]\ncommand = 'some-wrapper'\nargs = ['mcp']\n")
				if err := os.WriteFile(filepath.Join(os.Getenv("CODEX_HOME"), "config.toml"), config, 0o600); err != nil {
					t.Fatal(err)
				}
			case "preview":
				args["dry_run"] = true
			case "status":
				args["options"].(map[string]any)["status_only"] = true
			case "explicit":
				args["options"].(map[string]any)["commit_evidence"] = "v1"
			case "unsupported":
				args["commit_evidence"] = "unsupported"
			}
			if got := codexBatchHook(t, event, mode); got != "" {
				t.Fatalf("unexpected automatic approval: %s", got)
			}
			st := loadSessionState("codex-session")
			switch which {
			case "preview", "status", "review", "remote", "foreign", "explicit":
				if len(st.WrittenPaths) != 0 {
					t.Fatalf("unexpected pre-execution path credit: %v", st.WrittenPaths)
				}
			default:
				if len(st.WrittenPaths) != 1 || st.WrittenPaths[0] != filepath.Join(event["cwd"].(string), "file.txt") || len(st.VerifiedEdits) != 0 {
					t.Fatalf("expected only an unverified path: %+v", st)
				}
			}
		})
	}
}

func TestCodexBatchIgnoresUnpairedOrNoncommittingResult(t *testing.T) {
	for _, which := range []string{"tool_use_id", "agent_id", "session_id", "tool_name", "arguments", "error", "text", "replay", "rollback", "version", "transaction", "race"} {
		t.Run(which, func(t *testing.T) {
			event, proof := codexBatchFixture(t)
			args := event["tool_input"].(map[string]any)
			args["commit_evidence"] = "v2"
			codexBatchHook(t, event, CodexModeEnrich)
			event["hook_event_name"] = "PostToolUse"
			response := map[string]any{"content": []any{}, "_meta": map[string]any{"gortex/commit_evidence": proof}}
			event["tool_response"] = response
			switch which {
			case "tool_use_id", "agent_id", "session_id":
				event[which] = "other"
			case "tool_name":
				event[which] = "gortex__edit"
			case "arguments":
				args["allow_parse_errors"] = true
			case "error":
				response["isError"] = true
			case "text":
				data, _ := json.Marshal(proof)
				event["tool_response"] = string(data)
			case "replay":
				delete(response, "_meta")
				response["structuredContent"] = proof
			case "rollback":
				proof["disk_status"] = "rolled_back"
			case "version":
				proof["version"] = "v1"
			case "transaction":
				proof["transaction_id"] = "other"
			case "race":
				if err := os.WriteFile(filepath.Join(event["cwd"].(string), "file.txt"), []byte("new edit"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			codexBatchHook(t, event, CodexModeEnrich)
			for _, id := range []string{"codex-session", "other"} {
				if st := loadSessionState(id); len(st.WrittenPaths) != 0 || len(st.VerifiedEdits) != 0 {
					t.Fatalf("unexpected credit: %+v", st)
				}
			}
		})
	}
}
