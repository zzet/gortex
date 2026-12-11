package hooks

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/daemon"
)

func subagentTurnChangeSet() string {
	return `{
	"changed_files":["internal/main.go","internal/sub.go","other/sibling.go"],
	"changed_symbols":[
		{"id":"gortex/internal/main.go::MainFn","name":"MainFn","kind":"function","file_path":"gortex/internal/main.go"},
		{"id":"gortex/internal/sub.go::SubFn","name":"SubFn","kind":"function","file_path":"gortex/internal/sub.go"},
		{"id":"gortex/other/sibling.go::SiblingFn","name":"SiblingFn","kind":"function","file_path":"gortex/other/sibling.go"}
	],
	"risk":"HIGH","summary":"3 symbols touched",
	"scope":"all","repo":"gortex","repo_root":"` + jsonPathFixture(repoFixtureRoot) + `"
}`
}

// TestRunPostTask_AttributesMainAgentAndSubagentEdits runs a turn with one
// main-agent edit and one subagent edit (plus an unrelated sibling edit) and
// verifies that the Stop-hook diagnostics report attributes each correctly.
func TestRunPostTask_AttributesMainAgentAndSubagentEdits(t *testing.T) {
	configureLocalizationTerminalTestHome(t)
	withSessionDir(t)
	withTrackedRepos(t, daemon.TrackedRepoStatus{Prefix: "gortex", Path: repoFixtureRoot})
	t.Setenv("GORTEX_DAEMON_SOCKET", filepath.Join(t.TempDir(), "none.sock"))

	prevReachable := daemonReachableFn
	daemonReachableFn = func() bool { return false }
	t.Cleanup(func() { daemonReachableFn = prevReachable })

	srv := newRecordingFakeServer(map[string]string{
		"detect_changes":        subagentTurnChangeSet(),
		"get_test_targets":      "internal/main_test.go TestMainFn\ninternal/sub_test.go TestSubFn\n",
		"explain_change_impact": `{"risk":"MEDIUM","summary":"2 symbols","total_affected":3}`,
	})
	defer srv.Close()
	port := portFromURL(t, srv.URL)

	// 1. Main agent edits internal/main.go.
	mainEdit := mustJSON(t, map[string]any{
		"hook_event_name": "PreToolUse",
		"session_id":      "sess-parent",
		"cwd":             repoFixtureRoot,
		"tool_name":       "Edit",
		"tool_input":      map[string]any{"file_path": filepath.Join(repoFixtureRoot, "internal", "main.go")},
	})
	captureStdout(t, func() { runPreToolUse(mainEdit, port, ModeEnrich) })

	// 2. Subagent starts, edits internal/sub.go, and stops.
	subStart := mustJSON(t, map[string]any{
		"hook_event_name": "SubagentStart",
		"session_id":      "sess-parent",
		"agent_id":        "sub-worker",
		"cwd":             repoFixtureRoot,
	})
	captureStdout(t, func() { runSubagentStart(subStart) })

	subEdit := mustJSON(t, map[string]any{
		"hook_event_name": "PreToolUse",
		"session_id":      "sess-parent",
		"agent_id":        "sub-worker",
		"cwd":             repoFixtureRoot,
		"tool_name":       "Edit",
		"tool_input":      map[string]any{"file_path": filepath.Join(repoFixtureRoot, "internal", "sub.go")},
	})
	captureStdout(t, func() { runPreToolUse(subEdit, port, ModeEnrich) })

	subStop := mustJSON(t, map[string]any{
		"hook_event_name": "SubagentStop",
		"session_id":      "sess-parent",
		"agent_id":        "sub-worker",
		"cwd":             repoFixtureRoot,
	})
	captureStdout(t, func() { runSubagentStop(subStop) })

	// Persisted session state keeps main-agent and subagent writes distinct.
	st := loadSessionState("sess-parent")
	if !reflect.DeepEqual(st.WrittenPaths, []string{filepath.Join(repoFixtureRoot, "internal", "main.go")}) {
		t.Fatalf("WrittenPaths = %v, want only main.go", st.WrittenPaths)
	}
	if !reflect.DeepEqual(st.SubagentWrittenPaths["sub-worker"], []string{filepath.Join(repoFixtureRoot, "internal", "sub.go")}) {
		t.Fatalf("SubagentWrittenPaths[sub-worker] = %v, want only sub.go", st.SubagentWrittenPaths["sub-worker"])
	}

	// 3. Parent session Stop hook runs diagnostics.
	stopData := mustJSON(t, map[string]any{
		"hook_event_name":  "Stop",
		"stop_hook_active": false,
		"session_id":       "sess-parent",
		"cwd":              repoFixtureRoot,
	})
	out := captureStdout(t, func() { runPostTask(stopData, port) })
	if out == "" {
		t.Fatal("expected Stop diagnostics briefing")
	}

	for _, want := range []string{
		"Post-Task Diagnostics",
		"Your edits this session:** 1 symbol(s) across 1 file(s)",
		"plus 1 symbol(s) across 1 file(s) from subagents",
		"Main-agent edits:** `internal/main.go`",
		"Subagent edits in this session:",
		"subagent `sub-worker`: `internal/sub.go` (1 symbol(s))",
		"Also dirty, not attributed to this session:_ `other/sibling.go`",
		"risk `MEDIUM`",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("briefing missing %q\n---\n%s", want, out)
		}
	}

	// Downstream test targets cover both main-agent and subagent symbols from
	// this session, but exclude the unrelated sibling session's file.
	testCalls := srv.argsFor("get_test_targets")
	if len(testCalls) != 1 {
		t.Fatalf("expected 1 get_test_targets call, got %d", len(testCalls))
	}
	gotIDs, _ := testCalls[0]["ids"].(string)
	for _, wantID := range []string{"gortex/internal/main.go::MainFn", "gortex/internal/sub.go::SubFn"} {
		if !strings.Contains(gotIDs, wantID) {
			t.Errorf("get_test_targets ids missing %q: %s", wantID, gotIDs)
		}
	}
	if strings.Contains(gotIDs, "sibling.go") {
		t.Errorf("get_test_targets leaked sibling session symbol: %s", gotIDs)
	}
}

// TestRunPostTask_SubagentOnlyEditsAttributedToParent verifies that when only
// a subagent edited files during the turn, the parent session's Stop report
// attributes those edits to the subagent rather than staying silent or falling
// back to an unattributed whole-tree scan.
func TestRunPostTask_SubagentOnlyEditsAttributedToParent(t *testing.T) {
	withSessionDir(t)
	withTrackedRepos(t, daemon.TrackedRepoStatus{Prefix: "gortex", Path: repoFixtureRoot})

	recordSessionWriteTargets(HookInput{
		SessionID: "sess-delegated",
		AgentID:   "sub-only",
		ToolName:  "Edit",
		ToolInput: map[string]any{"file_path": filepath.Join(repoFixtureRoot, "internal", "sub.go")},
	})

	srv := newRecordingFakeServer(map[string]string{
		"detect_changes":        subagentTurnChangeSet(),
		"get_test_targets":      "internal/sub_test.go TestSubFn\n",
		"explain_change_impact": `{"risk":"LOW","summary":"1 symbol","total_affected":1}`,
	})
	defer srv.Close()

	stopData := mustJSON(t, map[string]any{
		"hook_event_name":  "Stop",
		"stop_hook_active": false,
		"session_id":       "sess-delegated",
		"cwd":              repoFixtureRoot,
	})
	out := captureStdout(t, func() { runPostTask(stopData, portFromURL(t, srv.URL)) })
	if out == "" {
		t.Fatal("expected Stop briefing for subagent-only edits")
	}

	for _, want := range []string{
		"Post-Task Diagnostics",
		"Your edits this session:** 0 symbol(s) across 0 file(s)",
		"plus 1 symbol(s) across 1 file(s) from subagents",
		"subagent `sub-only`: `internal/sub.go` (1 symbol(s))",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("briefing missing %q\n---\n%s", want, out)
		}
	}
	if strings.Contains(out, "Main-agent edits:") {
		t.Errorf("should not print Main-agent edits when main agent wrote nothing:\n%s", out)
	}
}

// TestAttributeChanges_SubagentStopScopesToOwnEdits verifies that a Stop hook
// invoked for a specific subagent (non-empty agent_id) attributes only that
// subagent's edits and does not claim the parent agent's edits as its own.
func TestAttributeChanges_SubagentStopScopesToOwnEdits(t *testing.T) {
	withSessionDir(t)
	withTrackedRepos(t, daemon.TrackedRepoStatus{Prefix: "gortex", Path: repoFixtureRoot})

	recordSessionWriteTargets(HookInput{
		SessionID: "sess-split",
		ToolName:  "Edit",
		ToolInput: map[string]any{"file_path": filepath.Join(repoFixtureRoot, "internal", "main.go")},
	})
	recordSessionWriteTargets(HookInput{
		SessionID: "sess-split",
		AgentID:   "sub-a",
		ToolName:  "Edit",
		ToolInput: map[string]any{"file_path": filepath.Join(repoFixtureRoot, "internal", "sub.go")},
	})

	changes := &changeSet{
		ChangedFiles: []string{"internal/main.go", "internal/sub.go"},
		ChangedSymbols: []changedSymbol{
			{ID: "gortex/internal/main.go::MainFn", FilePath: "gortex/internal/main.go"},
			{ID: "gortex/internal/sub.go::SubFn", FilePath: "gortex/internal/sub.go"},
		},
		Repo:     "gortex",
		RepoRoot: repoFixtureRoot,
	}

	got := attributeChanges(sessionScope{SessionID: "sess-split", AgentID: "sub-a", CWD: repoFixtureRoot}, changes)
	if !got.Attributed {
		t.Fatal("expected subagent attribution to resolve")
	}
	if !reflect.DeepEqual(got.OwnedFiles, []string{"internal/sub.go"}) {
		t.Errorf("subagent OwnedFiles = %v, want [internal/sub.go]", got.OwnedFiles)
	}
	if !reflect.DeepEqual(got.Unattributed, []string{"internal/main.go"}) {
		t.Errorf("subagent Unattributed = %v, want [internal/main.go]", got.Unattributed)
	}
	if len(got.OwnedSymbols) != 1 || got.OwnedSymbols[0].ID != "gortex/internal/sub.go::SubFn" {
		t.Errorf("subagent OwnedSymbols = %+v, want only SubFn", got.OwnedSymbols)
	}
}
