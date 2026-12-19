package hooks

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/daemon"
)

// #2405: a session that was already running when Gortex was installed has
// no Gortex MCP tools registered — its tool list was fixed at startup.
// The PreToolUse hook must not hard-deny its native Read in that state:
// the redirect names tools the session cannot call, leaving no way to
// read the file. The stand-down mirrors the daemon-outage one (#486):
// drop to advisory, surface one notice per session, then go quiet.
//
// Tool presence is proven, never assumed from silence: either the hook
// itself observed a Gortex MCP tool call from the session, or the daemon
// reports a registered agent MCP session for the workspace. Only a
// positive daemon answer of "no agent session registered" stands the
// deny down; an unanswered probe keeps enforcement live.

func stubToolsRegisteredProbe(t *testing.T, present, known bool) {
	t.Helper()
	old := toolsRegisteredProbeFn
	toolsRegisteredProbeFn = func(string) (bool, bool) { return present, known }
	t.Cleanup(func() { toolsRegisteredProbeFn = old })
}

func TestPreToolUseToolsAbsentStandsDownReadDeny(t *testing.T) {
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	stubIndexedFile(t, true, 9) // would hard-deny if enforcement were live
	withDaemonReachable(t, true)
	stubToolsRegisteredProbe(t, false, true) // daemon: no agent MCP session registered

	first := captureHookStdout(t, func() { runPreToolUse(preToolReadPayload(t, "sess-toolless"), 0, ModeDeny) })
	if strings.Contains(first, `"deny"`) || strings.Contains(first, "BLOCKED") {
		t.Fatalf("tool-less session must not be hard-denied: %q", first)
	}
	if !strings.Contains(first, "not registered") {
		t.Fatalf("first stood-down call should carry the once-per-session tools-absent notice: %q", first)
	}

	second := captureHookStdout(t, func() { runPreToolUse(preToolReadPayload(t, "sess-toolless"), 0, ModeDeny) })
	if strings.Contains(second, `"deny"`) || strings.Contains(second, "BLOCKED") {
		t.Fatalf("tool-less session must stay stood down: %q", second)
	}
	if strings.Contains(second, "not registered") {
		t.Fatalf("tools-absent notice must fire once per session, not per call: %q", second)
	}
}

func TestPreToolUseToolsPresentKeepsReadDeny(t *testing.T) {
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	stubIndexedFile(t, true, 9)
	withDaemonReachable(t, true)
	// Even with the daemon reporting no registered agent session, a
	// Gortex MCP call observed by the hook itself proves the tools.
	stubToolsRegisteredProbe(t, false, true)

	first := captureHookStdout(t, func() { runPreToolUse(preToolReadPayload(t, "sess-tooled"), 0, ModeDeny) })
	if !strings.Contains(first, toolsAbsentNotice) {
		t.Fatalf("expected cached absence before MCP observation: %q", first)
	}

	// The hook observes a Gortex MCP tool call from this session: the
	// session has the tools, so the Read deny must stay hard.
	mcpPayload := mustJSON(t, map[string]any{
		"hook_event_name": "PreToolUse",
		"tool_name":       "mcp__gortex__read",
		"tool_input":      map[string]any{"target": map[string]any{"symbol": "pkg/foo.go::Bar"}},
		"cwd":             repoFixtureRoot,
		"session_id":      "sess-tooled",
	})
	captureHookStdout(t, func() { runPreToolUse(mcpPayload, 0, ModeDeny) })

	out := captureHookStdout(t, func() { runPreToolUse(preToolReadPayload(t, "sess-tooled"), 0, ModeDeny) })
	if !strings.Contains(out, "deny") {
		t.Fatalf("session with Gortex tools observed must keep the hard Read deny: %q", out)
	}
}

func TestPreToolUseToolsProbeUnknownKeepsDeny(t *testing.T) {
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	stubIndexedFile(t, true, 9)
	withDaemonReachable(t, true)
	stubToolsRegisteredProbe(t, false, false) // probe could not answer

	out := captureHookStdout(t, func() { runPreToolUse(preToolReadPayload(t, "sess-probe-unknown"), 0, ModeDeny) })
	if !strings.Contains(out, "deny") {
		t.Fatalf("an unanswered tools probe must keep the hard Read deny: %q", out)
	}
}

func TestPreToolUseToolsRegisteredProbePresentKeepsDeny(t *testing.T) {
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	stubIndexedFile(t, true, 9)
	withDaemonReachable(t, true)
	stubToolsRegisteredProbe(t, true, true) // daemon: an agent MCP session is registered

	out := captureHookStdout(t, func() { runPreToolUse(preToolReadPayload(t, "sess-probe-present"), 0, ModeDeny) })
	if !strings.Contains(out, "deny") {
		t.Fatalf("a registered agent MCP session must keep the hard Read deny: %q", out)
	}
}

func TestPreToolUseToolsAbsentWithoutSessionKeepsDeny(t *testing.T) {
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	stubIndexedFile(t, true, 9)
	withDaemonReachable(t, true)
	stubToolsRegisteredProbe(t, false, true)

	// No session_id: the hook can neither record MCP observation nor
	// dedupe a notice, so it cannot prove tool-lessness — enforcement
	// stays live, mirroring the daemon-outage no-session contract.
	out := captureHookStdout(t, func() { runPreToolUse(preToolReadPayload(t, ""), 0, ModeDeny) })
	if !strings.Contains(out, "deny") {
		t.Fatalf("session-less call must keep the hard Read deny: %q", out)
	}
}

func TestSessionToolsProbeOnce(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		present, known, absent bool
	}{
		{"absent", false, true, true},
		{"present", true, true, false},
		{"unanswered", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(hookSessionDirEnvVar, t.TempDir())
			old := toolsRegisteredProbeFn
			t.Cleanup(func() { toolsRegisteredProbeFn = old })
			calls := 0
			toolsRegisteredProbeFn = func(string) (bool, bool) {
				calls++
				return tc.present, tc.known
			}
			for range 3 {
				if got := sessionToolsAbsent("cached", repoFixtureRoot); got != tc.absent {
					t.Fatalf("absent = %v, want %v", got, tc.absent)
				}
			}
			if calls != 1 {
				t.Fatalf("probe ran %d times", calls)
			}
		})
	}
}

func TestSessionToolsProbeRetriesUnknownAfterTTL(t *testing.T) {
	withSessionDir(t)
	old := toolsRegisteredProbeFn
	t.Cleanup(func() { toolsRegisteredProbeFn = old })
	calls := 0
	toolsRegisteredProbeFn = func(string) (bool, bool) {
		calls++
		return false, calls > 1
	}

	const id = "unanswered"
	for range 2 {
		if sessionToolsAbsent(id, repoFixtureRoot) || calls != 1 {
			t.Fatalf("expected one unanswered probe and continued enforcement, calls = %d", calls)
		}
	}
	if !updateToolsState(id, func(st *toolsState) bool {
		if st.UnknownSince.IsZero() {
			t.Fatal("unanswered probe did not record its start time")
		}
		st.UnknownSince = time.Now().Add(-toolsAbsentTTL)
		return true
	}) {
		t.Fatal("could not expire unanswered probe")
	}
	if !sessionToolsAbsent(id, repoFixtureRoot) || calls != 2 {
		t.Fatalf("expected confirmed absence on retry, calls = %d", calls)
	}
}

func TestSessionToolsProbeConcurrentObservation(t *testing.T) {
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	old := toolsRegisteredProbeFn
	t.Cleanup(func() { toolsRegisteredProbeFn = old })
	started, resume := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	toolsRegisteredProbeFn = func(string) (bool, bool) {
		if calls.Add(1) == 1 {
			close(started)
			<-resume
		}
		return false, true
	}
	done := make(chan bool, 1)
	go func() { done <- sessionToolsAbsent("shared", repoFixtureRoot) }()
	<-started
	if sessionToolsAbsent("shared", repoFixtureRoot) {
		t.Error("stood down while the probe was pending")
	}
	markGortexMCPSeen("shared")
	updateSessionState("shared", func(st *sessionState) bool {
		st.GraphConsulted = true
		return true
	})
	close(resume)
	if <-done || sessionToolsAbsent("shared", repoFixtureRoot) || calls.Load() != 1 {
		t.Fatalf("expected one probe and continued enforcement, calls = %d", calls.Load())
	}
	if st := loadSessionState("shared"); !st.GraphConsulted {
		t.Fatalf("probe clobbered concurrent updates: %+v", st)
	}
}

func TestSessionToolsProbeStaleSessionWriter(t *testing.T) {
	withSessionDir(t)
	old := toolsRegisteredProbeFn
	t.Cleanup(func() { toolsRegisteredProbeFn = old })
	calls := 0
	toolsRegisteredProbeFn = func(string) (bool, bool) {
		calls++
		return false, true
	}

	// Replay the unlocked adaptive-nudge read/modify/write across both
	// the reservation and the later positive observation.
	stale := loadSessionState("shared")
	if !sessionToolsAbsent("shared", repoFixtureRoot) {
		t.Fatal("expected initial stand-down")
	}
	stale.NonSymbolicStreak++
	saveSessionState("shared", stale)
	if !sessionToolsAbsent("shared", repoFixtureRoot) || calls != 1 {
		t.Fatalf("stale write lost cached absence or reservation, probes = %d", calls)
	}
	stale = loadSessionState("shared")
	markGortexMCPSeen("shared")
	stale.NonSymbolicStreak++
	saveSessionState("shared", stale)
	if sessionToolsAbsent("shared", repoFixtureRoot) || calls != 1 {
		t.Fatalf("stale write lost MCP evidence, probes = %d", calls)
	}
}

func TestSessionToolsProbeRequiresReservation(t *testing.T) {
	dir := filepath.Join(withSessionDir(t), "mcp-tools")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	old := toolsRegisteredProbeFn
	t.Cleanup(func() { toolsRegisteredProbeFn = old })
	toolsRegisteredProbeFn = func(string) (bool, bool) {
		t.Fatal("probed without a persisted reservation")
		return false, true
	}
	check := func(id string) {
		t.Helper()
		for range 3 {
			if sessionToolsAbsent(id, repoFixtureRoot) {
				t.Fatal("stood down without a persisted reservation")
			}
		}
	}
	t.Run("lock timeout", func(t *testing.T) {
		withSessionStateLockWait(t, 10*time.Millisecond)
		release, ok := lockStateFile(filepath.Join(dir, sessionStateLockName), time.Second)
		if !ok {
			t.Fatal("could not lock tools state")
		}
		defer release()
		check("busy")
	})
	t.Run("atomic write failure", func(t *testing.T) {
		failToolsWrite(t)
		check("unwritable")
	})
}

func failToolsWrite(t *testing.T) {
	t.Helper()
	old := writeToolsState
	t.Cleanup(func() { writeToolsState = old })
	writeToolsState = func(string, []byte, os.FileMode) error {
		return errors.New("atomic write failed")
	}
}

func TestSessionToolsObservationFailure(t *testing.T) {
	for _, failure := range []string{"lock timeout", "atomic write", "both writes"} {
		t.Run(failure, func(t *testing.T) {
			withSessionDir(t)
			stubToolsRegisteredProbe(t, false, true)
			const id = "observed"
			if !sessionToolsAbsent(id, repoFixtureRoot) {
				t.Fatal("expected cached absence")
			}
			path := toolsStatePath(id)
			marker := path + ".seen.json"
			t.Run("observe", func(t *testing.T) {
				if failure == "lock timeout" {
					withSessionStateLockWait(t, 10*time.Millisecond)
					release, ok := lockStateFile(filepath.Join(filepath.Dir(path), sessionStateLockName), time.Second)
					if !ok {
						t.Fatal("could not lock tools state")
					}
					defer release()
				} else {
					failToolsWrite(t)
					if failure == "both writes" {
						if err := os.Mkdir(marker, 0755); err != nil {
							t.Fatal(err)
						}
						defer os.Remove(marker)
					}
				}
				markGortexMCPSeen(id)
			})
			if failure == "both writes" {
				t.Run("recovery write still fails", func(t *testing.T) {
					failToolsWrite(t)
					if sessionToolsAbsent(id, repoFixtureRoot) {
						t.Fatal("cached absence won before observation could be persisted")
					}
				})
			} else {
				if _, err := os.Stat(marker); err != nil {
					t.Fatalf("missing cross-process observation: %v", err)
				}
			}
			for range 2 {
				if sessionToolsAbsent(id, repoFixtureRoot) {
					t.Fatal("failed observation left cached absence authoritative")
				}
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("recovered observation left a marker")
			}
		})
	}
}

func TestSessionToolsObservationFailureAcrossProcesses(t *testing.T) {
	const id = "lost-observation"
	const childDir = "GORTEX_TEST_FAILED_OBSERVATION_DIR"
	if dir := os.Getenv(childDir); dir != "" {
		t.Setenv(hookSessionDirEnvVar, dir)
		markGortexMCPSeen(id)
		if _, ok := pendingToolsSeen.Load(toolsStatePath(id)); !ok {
			t.Fatal("expected both observation writes to fail")
		}
		return // hook exits with its only copy of the observation
	}

	dir := withSessionDir(t)
	stubIndexedFile(t, true, 9)
	withDaemonReachable(t, true)
	stubToolsRegisteredProbe(t, false, true)
	read := func() string {
		return captureHookStdout(t, func() { runPreToolUse(preToolReadPayload(t, id), 0, ModeDeny) })
	}
	if out := read(); !strings.Contains(out, toolsAbsentNotice) {
		t.Fatalf("expected initial stand-down: %q", out)
	}

	// Make the directory unavailable even when the test runs as root.
	stateDir := filepath.Dir(toolsStatePath(id))
	if err := os.Rename(stateDir, stateDir+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stateDir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSessionToolsObservationFailureAcrossProcesses$")
	cmd.Env = append(os.Environ(), childDir+"="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("observation process: %v: %s", err, out)
	}
	if err := os.Remove(stateDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(stateDir+".saved", stateDir); err != nil {
		t.Fatal(err)
	}

	calls := 0
	toolsRegisteredProbeFn = func(string) (bool, bool) {
		calls++
		return true, true
	}
	if out := read(); strings.Contains(out, "deny") || calls != 0 {
		t.Fatalf("fresh absence should still be cached: %q, probes = %d", out, calls)
	}
	// Advance the evidence age without waiting or aging the retention mtime.
	if !updateToolsState(id, func(st *toolsState) bool {
		st.AbsentSince = time.Now().Add(-toolsAbsentTTL)
		return true
	}) {
		t.Fatal("could not expire cached absence")
	}
	for range 3 {
		if out := read(); !strings.Contains(out, `"deny"`) || calls != 1 {
			t.Fatalf("expected enforcement after one refresh: %q, probes = %d", out, calls)
		}
	}
}

func TestSessionToolsRefreshLegacyAbsence(t *testing.T) {
	withSessionDir(t)
	for _, known := range []bool{true, false} {
		id := fmt.Sprintf("legacy-%t", known)
		if !updateToolsState(id, func(st *toolsState) bool {
			*st = toolsState{ProbeID: "old", ToolsAbsent: true, ToolsAbsentNotified: true}
			return true
		}) {
			t.Fatal("could not seed legacy absence")
		}
		old := toolsRegisteredProbeFn
		t.Cleanup(func() { toolsRegisteredProbeFn = old })
		calls := 0
		toolsRegisteredProbeFn = func(cwd string) (bool, bool) {
			calls++
			if calls > 1 || sessionToolsAbsent(id, cwd) {
				t.Fatal("pending refresh must suppress stale absence and further probes")
			}
			return false, known
		}
		for range 3 {
			if sessionToolsAbsent(id, repoFixtureRoot) != known || calls != 1 {
				t.Fatalf("expected one refresh, known = %v, probes = %d", known, calls)
			}
			if toolsAbsentNoticeOnce(id) != "" {
				t.Fatal("refresh repeated the session notice")
			}
		}
	}
}

func TestSessionToolsActiveRetention(t *testing.T) {
	withSessionDir(t)
	stubToolsRegisteredProbe(t, false, true)
	markGortexMCPSeen("observed")
	if !sessionToolsAbsent("cached", repoFixtureRoot) {
		t.Fatal("expected absence")
	}
	age := func(path string, d time.Duration) {
		t.Helper()
		then := time.Now().Add(-d)
		if err := os.Chtimes(path, then, then); err != nil {
			t.Fatal(err)
		}
	}
	markGortexMCPSeen("idle")
	for _, id := range []string{"observed", "cached", "idle"} {
		age(toolsStatePath(id), sessionStateTTL+time.Hour)
	}
	markGortexMCPSeen("observed")
	if !sessionToolsAbsent("cached", repoFixtureRoot) {
		t.Fatal("lost cached decision")
	}
	dir := filepath.Dir(toolsStatePath("cached"))
	for i := range sessionStateHardCap {
		path := filepath.Join(dir, fmt.Sprintf("older-%d.json", i))
		if err := os.WriteFile(path, []byte("{}"), 0644); err != nil {
			t.Fatal(err)
		}
		age(path, time.Hour)
	}
	markGortexMCPSeen("trigger")
	if _, err := os.Stat(toolsStatePath("idle")); !os.IsNotExist(err) {
		t.Fatal("expected expired record to be pruned")
	}
	records, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(records) != sessionStateHardCap {
		t.Fatalf("expected pruning to hard cap, records = %d, err = %v", len(records), err)
	}
	stubToolsRegisteredProbe(t, true, true)
	if !sessionToolsAbsent("cached", repoFixtureRoot) {
		t.Fatal("evicted active cached absence")
	}
	stubToolsRegisteredProbe(t, false, true)
	if sessionToolsAbsent("observed", repoFixtureRoot) {
		t.Fatal("evicted active positive evidence")
	}
}

func TestSessionToolsProbeEvictedReservation(t *testing.T) {
	withSessionDir(t)
	old := toolsRegisteredProbeFn
	t.Cleanup(func() { toolsRegisteredProbeFn = old })
	calls := 0
	toolsRegisteredProbeFn = func(cwd string) (bool, bool) {
		calls++
		if calls == 2 {
			return true, true
		}
		if calls > 2 {
			t.Fatal("unexpected additional probe")
		}
		path := toolsStatePath("shared")
		then := time.Now().Add(-2 * sessionStateTTL)
		if err := os.Chtimes(path, then, then); err != nil {
			t.Fatal(err)
		}
		markGortexMCPSeen("trigger")
		if sessionToolsAbsent("shared", cwd) {
			t.Fatal("replacement probe should preserve enforcement")
		}
		return false, true
	}
	first := sessionToolsAbsent("shared", repoFixtureRoot)
	second := sessionToolsAbsent("shared", repoFixtureRoot)
	if first || second || calls != 2 {
		t.Fatalf("stale response replaced newer evidence, calls = %d", calls)
	}
}

func TestSessionToolsIDCollision(t *testing.T) {
	withSessionDir(t)
	stubToolsRegisteredProbe(t, false, true)
	if !sessionToolsAbsent("team/a", repoFixtureRoot) {
		t.Fatal("expected initial absence")
	}
	stubToolsRegisteredProbe(t, true, true)
	if sessionToolsAbsent("team_a", repoFixtureRoot) {
		t.Fatal("distinct session inherited cached absence")
	}
	markGortexMCPSeen("team_a")
	if !sessionToolsAbsent("team/a", repoFixtureRoot) {
		t.Fatal("distinct session overwrote cached absence")
	}
}

func TestToolsRegisteredInStatus(t *testing.T) {
	if present, known := toolsRegisteredInStatus(daemon.StatusResponse{}, repoFixtureRoot); present || !known {
		t.Fatal("an empty session list should establish absence")
	}
	if _, known := toolsRegisteredInStatus(daemon.StatusResponse{Sessions: 1}, repoFixtureRoot); known {
		t.Fatal("missing session details must preserve enforcement")
	}
	base := t.TempDir()
	repo := filepath.Join(base, "gortex")
	fork := repo + "-fork"
	front, back := filepath.Join(repo, "frontend"), filepath.Join(repo, "backend")
	for _, dir := range []string{front, back, fork} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	httpStatus := daemon.StatusResponse{Sessions: 1, MCPSessions: []daemon.MCPSessionStatus{{ClientName: "http", Cwd: repo}}}
	if present, known := toolsRegisteredInStatus(httpStatus, repo); known && !present {
		t.Fatal("a Streamable HTTP MCP session must preserve enforcement")
	}
	roots := []daemon.TrackedRepoStatus{{Path: repo}, {Path: fork}}
	check := func(t *testing.T, hook, agent string, wantAbsent bool) {
		t.Helper()
		resp := daemon.StatusResponse{TrackedRepos: roots, Sessions: 1,
			MCPSessions: []daemon.MCPSessionStatus{{ClientName: "claude-code", Cwd: agent}}}
		present, known := toolsRegisteredInStatus(resp, hook)
		if (known && !present) != wantAbsent {
			t.Fatalf("hook %q agent %q: present=%v known=%v, want absent=%v", hook, agent, present, known, wantAbsent)
		}
	}
	check(t, front, back, false)
	check(t, repo, back, false)
	check(t, back, repo, false)
	check(t, "", repo, false)
	check(t, repo, "", false)
	check(t, repo, filepath.Join(base, "missing"), false)
	check(t, repo, fork, true)
	check(t, fork, repo, true)
	t.Run("alias", func(t *testing.T) {
		alias := filepath.Join(base, "alias")
		if err := os.Symlink(repo, alias); err != nil {
			t.Skip(err)
		}
		check(t, front, filepath.Join(alias, "backend"), false)
		check(t, alias, fork, true)
	})
}

func TestPreToolUseToolsAbsentSearch(t *testing.T) {
	for tool, pattern := range map[string]string{"Grep": "handleFoo", "Glob": "**/*.go"} {
		t.Run(tool, func(t *testing.T) {
			t.Setenv(hookSessionDirEnvVar, t.TempDir())
			withDaemonReachable(t, true)
			stubTrackedScope(t, true)
			stubToolsRegisteredProbe(t, false, true)
			payload := mustJSON(t, map[string]any{
				"hook_event_name": "PreToolUse", "tool_name": tool,
				"tool_input": map[string]any{"pattern": pattern},
				"cwd":        repoFixtureRoot, "session_id": "search",
			})
			run := func() string {
				return captureHookStdout(t, func() { runPreToolUse(payload, 0, ModeDeny) })
			}
			if out := run(); strings.Contains(out, "deny") || !strings.Contains(out, toolsAbsentNotice) {
				t.Fatalf("expected advisory, got %q", out)
			}
			markGortexMCPSeen("search")
			if out := run(); !strings.Contains(out, `"deny"`) {
				t.Fatalf("MCP observation must restore deny, got %q", out)
			}
		})
	}
}
