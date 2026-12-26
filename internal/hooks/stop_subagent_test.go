package hooks

import (
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// agentWrite is one write tool call. subagent is empty for the main agent,
// whose payload carries no agent_id; a subagent's carries the parent's
// session_id and its own agent_id.
type agentWrite struct {
	subagent string
	tool     string
	file     string
}

// runWrites replays the PreToolUse payloads of writes in one session.
func runWrites(t *testing.T, port int, session, cwd string, writes ...agentWrite) {
	t.Helper()
	for _, w := range writes {
		payload := map[string]any{
			"hook_event_name": "PreToolUse", "session_id": session, "cwd": cwd,
			"tool_name": w.tool, "tool_input": map[string]any{"file_path": w.file},
		}
		if w.subagent != "" {
			payload["agent_id"] = w.subagent
		}
		captureStdout(t, func() { runPreToolUse(mustJSON(t, payload), port, ModeEnrich) })
	}
}

// stopServer answers detect_changes with changes, as a diff of root.
func stopServer(t *testing.T, root, changes string) int {
	t.Helper()
	withSessionDir(t)
	changes = strings.TrimSuffix(changes, "}") + `,"repo_root":` + strconv.Quote(filepath.ToSlash(root)) + `}`
	return newScriptedFakeServer(t, func(tool string, _ int) string {
		switch tool {
		case "detect_changes":
			return changes
		case "get_test_targets":
			return stopTests
		}
		return ""
	}).port(t)
}

// A subagent shares its parent's session_id, so its edits used to be reported
// to the main agent as "your edits" (#2155).
func TestStopBriefingNamesTheAgentThatEdited(t *testing.T) {
	root := t.TempDir()
	foo, bar := filepath.Join(root, "internal", "foo.go"), filepath.Join(root, "internal", "bar.go")
	const (
		you     = "- edited by you: "
		sub     = "- edited by a subagent: "
		youBoth = "- edited by you and a subagent: "
	)
	cases := []struct {
		name   string
		writes []agentWrite
		want   []string
		absent []string
	}{
		{
			name:   "one each",
			writes: []agentWrite{{"", "Edit", foo}, {"sub-1", "Edit", bar}},
			want: []string{"**Edits this session:** 2 symbol(s) across 2 file(s)",
				you + "`internal/foo.go`\n", sub + "`internal/bar.go`\n", "links to this session's uncommitted edits"},
			absent: []string{"Your edits", "your uncommitted edits", youBoth},
		},
		{
			name:   "subagents only",
			writes: []agentWrite{{"sub-1", "Edit", foo}, {"sub-2", "Write", bar}},
			want: []string{"**Subagent edits this session:** 2 symbol(s) across 2 file(s)",
				sub + "`internal/bar.go`, `internal/foo.go`\n"},
			absent: []string{"Your edits", you, youBoth},
		},
		{
			name:   "one file by both, main agent first",
			writes: []agentWrite{{"", "Edit", foo}, {"sub-1", "Edit", foo}, {"", "Edit", bar}},
			want:   []string{youBoth + "`internal/foo.go`\n", you + "`internal/bar.go`\n"},
			absent: []string{sub},
		},
		{
			name:   "one file by both, subagent first",
			writes: []agentWrite{{"sub-1", "Edit", foo}, {"", "Edit", foo}, {"sub-1", "Edit", bar}},
			want:   []string{youBoth + "`internal/foo.go`\n", sub + "`internal/bar.go`\n"},
			absent: []string{you},
		},
		{
			name: "one file by both, spelled differently",
			writes: []agentWrite{{"", "Edit", foo}, {"sub-1", "mcp__gortex__edit_file", "internal/foo.go"},
				{"", "Edit", bar}},
			want:   []string{youBoth + "`internal/foo.go`\n", you + "`internal/bar.go`\n"},
			absent: []string{sub},
		},
		{
			name:   "subagent and another session",
			writes: []agentWrite{{"sub-1", "Edit", foo}},
			want: []string{"**Subagent edits this session:** 1 symbol(s) across 1 file(s)",
				sub + "`internal/foo.go`\n", "not attributed to this session:_ `internal/bar.go`"},
			absent: []string{you, youBoth},
		},
		{
			name:   "main agent only",
			writes: []agentWrite{{"", "Edit", foo}, {"", "Edit", bar}},
			want:   []string{"**Your edits this session:** 2 symbol(s) across 2 file(s)", "links to your uncommitted edits"},
			absent: []string{"edited by"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			port := stopServer(t, root, stopFooBarChanges)
			runWrites(t, port, "s", root, tc.writes...)
			briefing := stopHook(t, port, "s", root)
			for _, want := range tc.want {
				if !strings.Contains(briefing, want) {
					t.Errorf("briefing missing %q:\n%s", want, briefing)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(briefing, absent) {
					t.Errorf("briefing must not say %q:\n%s", absent, briefing)
				}
			}
		})
	}
}

// While the graph lags, Stop stays silent (#2766), while the mutation briefing
// (PostToolUse) lists the changed files one by one with their writer labels.
func TestStopBriefingNamesTheAgentThatEditedWhileRelationsLag(t *testing.T) {
	root := t.TempDir()
	port := stopServer(t, root, `{"changed_files":["a.go","b.go","c.go"],"graph_freshness":"pending"}`)
	runWrites(t, port, "s", root,
		agentWrite{"", "Edit", filepath.Join(root, "a.go")},
		agentWrite{"sub-1", "Edit", filepath.Join(root, "b.go")},
		agentWrite{"", "Edit", filepath.Join(root, "c.go")},
		agentWrite{"sub-1", "Edit", filepath.Join(root, "c.go")})

	if got := stopHook(t, port, "s", root); got != "" {
		t.Errorf("Stop must stay silent while relations lag (#2766):\n%s", got)
	}
	briefing := buildMutationBriefing(port, sessionScope{SessionID: "s", CWD: root})
	want := "- `a.go`\n- `b.go` (edited by a subagent)\n- `c.go` (edited by you and a subagent)\n"
	if !strings.Contains(briefing, want) {
		t.Errorf("briefing missing\n%sgot:\n%s", want, briefing)
	}
}

// Answered before git listed the files (files_pending), Stop stays silent
// (#2766), while the mutation briefing (PostToolUse) lists the session's own
// writes instead and labels them the same way.
func TestStopBriefingNamesTheAgentThatEditedWhileFilesPending(t *testing.T) {
	root := t.TempDir()
	port := stopServer(t, root, `{"changed_files":[],"changed_symbols":[],"complete":false,"graph_status":"pending","files_pending":true}`)
	runWrites(t, port, "s", root,
		agentWrite{"", "Edit", filepath.Join(root, "a.go")},
		agentWrite{"sub-1", "Edit", filepath.Join(root, "b.go")},
		agentWrite{"", "Edit", filepath.Join(root, "c.go")},
		agentWrite{"sub-1", "Edit", filepath.Join(root, "c.go")})

	if got := stopHook(t, port, "s", root); got != "" {
		t.Errorf("Stop must stay silent while files_pending (#2766):\n%s", got)
	}
	briefing := buildMutationBriefing(port, sessionScope{SessionID: "s", CWD: root})
	want := "- `a.go`\n- `b.go` (edited by a subagent)\n- `c.go` (edited by you and a subagent)\n"
	if !strings.Contains(briefing, "before listing the changed files") || !strings.Contains(briefing, want) {
		t.Errorf("briefing missing\n%sgot:\n%s", want, briefing)
	}
}

// The diff is the same, but whose it is changed: that is a new report.
func TestStopBriefingEmitsAgainWhenTheEditorChanges(t *testing.T) {
	root := t.TempDir()
	foo := filepath.Join(root, "internal", "foo.go")
	port := stopServer(t, root, stopFooChanges)
	runWrites(t, port, "s", root, agentWrite{"sub-1", "Edit", foo})
	if first := stopHook(t, port, "s", root); !strings.Contains(first, "Subagent edits this session") {
		t.Fatalf("first Stop must report the subagent's edit:\n%s", first)
	}
	if repeat := stopHook(t, port, "s", root); repeat != "" {
		t.Fatalf("an unchanged report was repeated:\n%s", repeat)
	}
	runWrites(t, port, "s", root, agentWrite{"", "Edit", foo})
	if second := stopHook(t, port, "s", root); !strings.Contains(second, "edited by you and a subagent: `internal/foo.go`") {
		t.Errorf("the main agent's edit was not reported:\n%s", second)
	}
}

// At the cap a new path is dropped, but an agent writing a recorded path is
// still credited with it.
func TestRecordSessionWriteTargets_CreditsAgentsAtTheCap(t *testing.T) {
	withSessionDir(t)
	seed := make([]string, sessionWrittenPathsCap)
	for i := range seed {
		seed[i] = "f" + strconv.Itoa(i) + ".go"
	}
	saveSessionState("s", sessionState{WrittenPaths: seed})
	recordSessionWriteTargets(HookInput{SessionID: "s", AgentID: "sub-1", ToolName: "mcp__gortex__batch_edit",
		ToolInput: map[string]any{"edits": []any{
			map[string]any{"path": "new.go"},
			map[string]any{"path": "f0.go"},
		}}})

	st := loadSessionState("s")
	if len(st.WrittenPaths) != sessionWrittenPathsCap || !st.WrittenPathsTruncated {
		t.Errorf("cap not enforced: %d paths, truncated %v", len(st.WrittenPaths), st.WrittenPathsTruncated)
	}
	mainToo, ok := st.SubagentPaths["f0.go"]
	if !ok || !mainToo || len(st.SubagentPaths) != 1 {
		t.Errorf("SubagentPaths = %v, want f0.go credited to both agents", st.SubagentPaths)
	}
}

// withSessionStateLockWait sets how long a hook waits for the session lock.
func withSessionStateLockWait(t *testing.T, wait time.Duration) {
	t.Helper()
	previous := sessionStateLockWait
	sessionStateLockWait = wait
	t.Cleanup(func() { sessionStateLockWait = previous })
}

// Parallel subagents record into their parent's session at the same time, each
// from its own hook process. No write may be lost or credited to another agent.
func TestRecordSessionWriteTargets_KeepsConcurrentAgentsWrites(t *testing.T) {
	withSessionDir(t)
	withSessionStateLockWait(t, 30*time.Second)
	const agents = 16
	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		want    = []string{"shared.go"}
		wantSub = map[string]bool{"shared.go": true}
	)
	for i := range agents {
		path, agentID := "f"+strconv.Itoa(i)+".go", ""
		want = append(want, path)
		if i%2 == 1 {
			agentID = "sub-" + strconv.Itoa(i)
			wantSub[path] = false
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for _, file := range []string{path, "shared.go"} {
				recordSessionWriteTargets(HookInput{SessionID: "s", AgentID: agentID, ToolName: "Edit",
					ToolInput: map[string]any{"file_path": file}})
			}
		}()
	}
	close(start)
	wg.Wait()

	st := loadSessionState("s")
	slices.Sort(want)
	slices.Sort(st.WrittenPaths)
	if !slices.Equal(st.WrittenPaths, want) {
		t.Errorf("WrittenPaths = %v, want %v", st.WrittenPaths, want)
	}
	if !maps.Equal(st.SubagentPaths, wantSub) {
		t.Errorf("SubagentPaths = %v, want %v", st.SubagentPaths, wantSub)
	}
}

// A lock nobody releases must not cost a write its record.
func TestRecordSessionWriteTargets_SavesWhenTheLockIsHeld(t *testing.T) {
	dir := withSessionDir(t)
	withSessionStateLockWait(t, 10*time.Millisecond)
	release, ok := lockStateFile(filepath.Join(dir, sessionStateLockName), time.Second)
	if !ok {
		t.Fatal("could not take the session lock")
	}
	defer release()
	recordSessionWriteTargets(HookInput{SessionID: "s", ToolName: "Edit", ToolInput: map[string]any{"file_path": "a.go"}})
	if got := loadSessionState("s").WrittenPaths; !slices.Equal(got, []string{"a.go"}) {
		t.Errorf("WrittenPaths = %v, want [a.go]", got)
	}
}

// Past the cap the unattributed files may be a subagent's, not only yours.
func TestRenderUnattributedFiles_NamesWhoseEditsTheCapDropped(t *testing.T) {
	attr := attribution{Unattributed: []string{"a.go"}, Capped: true}
	if got := renderUnattributedFiles(attr); !strings.Contains(got, "some of your own edits may be listed above") {
		t.Errorf("without subagents:\n%s", got)
	}
	attr.OwnedFiles, attr.SubagentFiles = []string{"b.go"}, []string{"b.go"}
	if got := renderUnattributedFiles(attr); !strings.Contains(got, "some of this session's edits may be listed above") {
		t.Errorf("with subagents:\n%s", got)
	}
}
