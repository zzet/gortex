package hooks

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gofrs/flock"

	"github.com/zzet/gortex/internal/daemon"
)

// scriptedFakeServer answers /v1/tools/{name} from a function of the tool name
// and how many times that tool was called before, so a test can change the
// daemon's answer between two Stop hooks. An empty answer is a 404.
type scriptedFakeServer struct {
	*httptest.Server
	mu    sync.Mutex
	calls map[string]int
}

func newScriptedFakeServer(t *testing.T, answer func(tool string, call int) string) *scriptedFakeServer {
	t.Helper()
	srv := &scriptedFakeServer{calls: map[string]int{}}
	srv.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := strings.CutPrefix(r.URL.Path, "/v1/tools/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		srv.mu.Lock()
		call := srv.calls[name]
		srv.calls[name]++
		srv.mu.Unlock()
		text := answer(name, call)
		if text == "" {
			http.NotFound(w, r)
			return
		}
		body, _ := json.Marshal(map[string]any{"content": []map[string]any{{"type": "text", "text": text}}})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (s *scriptedFakeServer) callCount(tool string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[tool]
}

func (s *scriptedFakeServer) port(t *testing.T) int {
	t.Helper()
	return portFromURL(t, s.URL)
}

const (
	stopFooChanges    = `{"changed_files":["internal/foo.go"],"changed_symbols":[{"id":"internal/foo.go::Foo","name":"Foo","kind":"function"}],"risk":"CRITICAL","summary":"1 symbol"}`
	stopFooBarChanges = `{"changed_files":["internal/foo.go","internal/bar.go"],"changed_symbols":[{"id":"internal/foo.go::Foo","name":"Foo","kind":"function"},{"id":"internal/bar.go::Bar","name":"Bar","kind":"function"}],"risk":"CRITICAL","summary":"2 symbols"}`
	stopNoChanges     = `{"changed_files":[],"changed_symbols":[],"risk":"NONE","summary":"no indexed symbols affected"}`
	stopTests         = "internal/foo_test.go TestFoo\n"
)

// stopContracts is a compact contracts answer with three orphan consumers, in
// the order given.
func stopContracts(rows ...string) string {
	return "matched: 0 pairs\norphan providers: 0\norphan consumers: 3\n" + strings.Join(rows, "\n") + "\n"
}

var stopOrphanRows = []string{
	"  [app] env::FIRESTORE_EMULATOR_HOST config.go:3",
	"  [app] env::HF_HUB_OFFLINE config.go:9",
	"  [app] env::STRIPE_TEST_SECRET billing.go:12",
}

// stopHook runs one Stop hook through runPostTask for session and returns
// the briefing it injected, or "" when it printed nothing.
func stopHook(t *testing.T, port int, session, cwd string) string {
	t.Helper()
	data := mustJSON(t, map[string]any{"hook_event_name": "Stop", "stop_hook_active": false, "session_id": session, "cwd": cwd})
	out := captureStdout(t, func() { runPostTask(data, port) })
	if out == "" {
		return ""
	}
	payload := decodeHookOutput(t, out)
	if payload.HookSpecificOutput == nil {
		t.Fatalf("Stop output carries no briefing: %s", out)
	}
	return payload.HookSpecificOutput.AdditionalContext
}

// The reported loop: nothing changed between two turns, and the second Stop
// still injected the same report, which the agent then answered.
func TestStopBriefingRepeatSuppressedForSameChangeSet(t *testing.T) {
	withSessionDir(t)
	srv := newScriptedFakeServer(t, func(tool string, _ int) string {
		switch tool {
		case "detect_changes":
			return stopFooChanges
		case "get_test_targets":
			return stopTests
		}
		return ""
	})
	cwd := t.TempDir()
	if first := stopHook(t, srv.port(t), "repeat-a", cwd); !strings.Contains(first, "internal/foo_test.go") {
		t.Fatalf("first Stop must report the change set:\n%s", first)
	}
	if second := stopHook(t, srv.port(t), "repeat-a", cwd); second != "" {
		t.Fatalf("an unchanged change set was reported again:\n%s", second)
	}
}

// The daemon lists repo-wide orphans in no fixed order; a reordering is not a
// new finding.
func TestStopBriefingRepeatSuppressedWhenContractOrderShuffles(t *testing.T) {
	withSessionDir(t)
	srv := newScriptedFakeServer(t, func(tool string, call int) string {
		switch tool {
		case "detect_changes":
			return stopFooChanges
		case "contracts":
			if call%2 == 0 {
				return stopContracts(stopOrphanRows[0], stopOrphanRows[1], stopOrphanRows[2])
			}
			return stopContracts(stopOrphanRows[2], stopOrphanRows[0], stopOrphanRows[1])
		}
		return ""
	})
	cwd := t.TempDir()
	if first := stopHook(t, srv.port(t), "shuffle-a", cwd); !strings.Contains(first, "HF_HUB_OFFLINE") {
		t.Fatalf("first Stop must show the contract orphans:\n%s", first)
	}
	if second := stopHook(t, srv.port(t), "shuffle-a", cwd); second != "" {
		t.Fatalf("reordered contract orphans were reported as new:\n%s", second)
	}
}

// A new edit is reported, but the repo-wide contract section the session has
// already seen is not repeated with it.
func TestStopBriefingContractsShownOncePerSession(t *testing.T) {
	withSessionDir(t)
	srv := newScriptedFakeServer(t, func(tool string, call int) string {
		switch tool {
		case "detect_changes":
			if call == 0 {
				return stopFooChanges
			}
			return stopFooBarChanges
		case "contracts":
			return stopContracts(stopOrphanRows...)
		}
		return ""
	})
	cwd := t.TempDir()
	first := stopHook(t, srv.port(t), "contracts-a", cwd)
	if !strings.Contains(first, "API Contract Issues") {
		t.Fatalf("first Stop must show the contract section:\n%s", first)
	}
	second := stopHook(t, srv.port(t), "contracts-a", cwd)
	if !strings.Contains(second, "2 symbol(s)") {
		t.Fatalf("a changed change set must be reported:\n%s", second)
	}
	if strings.Contains(second, "API Contract Issues") || strings.Contains(second, "STRIPE_TEST_SECRET") {
		t.Fatalf("unchanged repo-wide contract findings were repeated:\n%s", second)
	}
}

// Two Stop entries for one session (user and project settings) run at once;
// only one of them may emit the report.
func TestStopBriefingConcurrentDuplicateStopsEmitOnce(t *testing.T) {
	withSessionDir(t)
	srv := newScriptedFakeServer(t, func(tool string, _ int) string {
		if tool == "detect_changes" {
			return stopFooChanges
		}
		return ""
	})
	input := PostTaskInput{HookEventName: "Stop", SessionID: "dup-a", CWD: t.TempDir()}
	port := srv.port(t)
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		briefings []string
	)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, briefing := postTaskFindings(input, port)
			if briefing != "" {
				mu.Lock()
				briefings = append(briefings, briefing)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(briefings) != 1 {
		t.Fatalf("two concurrent Stops for one session emitted %d briefings, want 1", len(briefings))
	}
}

func TestKimiStopBriefingRepeatSuppressed(t *testing.T) {
	withSessionDir(t)
	srv := newScriptedFakeServer(t, func(tool string, _ int) string {
		if tool == "detect_changes" {
			return stopFooChanges
		}
		return ""
	})
	data := mustJSON(t, map[string]any{"hook_event_name": "Stop", "session_id": "kimi-repeat", "stop_hook_active": false, "cwd": t.TempDir()})
	if first := captureStdout(t, func() { runKimiStop(data, srv.port(t)) }); !strings.Contains(first, "Diagnostics") {
		t.Fatalf("first Kimi Stop must print the briefing: %q", first)
	}
	if second := captureStdout(t, func() { runKimiStop(data, srv.port(t)) }); second != "" {
		t.Fatalf("Kimi Stop repeated an unchanged report: %q", second)
	}
}

// The opt-out silences the briefing without asking the daemon anything, and
// the Stop hook still does its other work: the per-turn localization reset and
// the claim check.
func TestStopDiagnosticsOptOutKeepsTurnStateClearing(t *testing.T) {
	configureLocalizationTerminalTestHome(t)
	withSessionDir(t)
	t.Setenv(StopDiagnosticsEnvVar, "off")
	srv := newScriptedFakeServer(t, func(tool string, _ int) string {
		if tool == "detect_changes" {
			return stopFooChanges
		}
		return ""
	})
	identity, ok := beginLocalizationTurnWithProblem("optout-a", "prompt", "", t.TempDir(), "Title: storage incident\n\nload returns the wrong tenant.")
	if !ok {
		t.Fatal("beginLocalizationTurnWithProblem failed")
	}
	data := mustJSON(t, map[string]any{
		"hook_event_name": "Stop", "stop_hook_active": false,
		"session_id": identity.SessionID, "prompt_id": identity.PromptID, "cwd": identity.CWD,
	})
	if out := captureStdout(t, func() { runPostTask(data, srv.port(t)) }); out != "" {
		t.Fatalf("opted-out Stop still emitted diagnostics: %s", out)
	}
	if n := srv.callCount("detect_changes"); n != 0 {
		t.Fatalf("opted-out Stop still called detect_changes %d times", n)
	}
	state, ok := currentLocalizationTurnState(identity.SessionID, identity.PromptID, "", identity.CWD)
	if !ok || state.ProblemStatement != "" {
		t.Fatalf("opted-out Stop no longer clears the turn's problem statement: %#v, ok=%v", state, ok)
	}

	claim := claimCheckTestInput(t, "SYMBOLS:\n- flush")
	t.Setenv(StopDiagnosticsEnvVar, "off")
	raw, err := json.Marshal(claim)
	if err != nil {
		t.Fatal(err)
	}
	payload := decodeHookOutput(t, captureStdout(t, func() { runPostTask(raw, 0) }))
	if payload.Decision != "block" || !strings.Contains(payload.Reason, "claim_check") {
		t.Fatalf("the opt-out must not turn off the claim check: %#v", payload)
	}
}

// The report lands after the agent finished its turn, so it reads as a new
// instruction unless it says otherwise; the risk tier is fan-in, not a finding.
func TestStopBriefingWordingIsInformational(t *testing.T) {
	withSessionDir(t)
	withTrackedRepos(t, daemon.TrackedRepoStatus{Prefix: "gortex", Path: repoFixtureRoot})
	saveSessionState("wording-owned", sessionState{WrittenPaths: []string{filepath.Join(repoFixtureRoot, "internal", "foo.go")}})
	srv := newScriptedFakeServer(t, func(tool string, call int) string {
		switch tool {
		case "detect_changes":
			if call >= 2 {
				return `{"changed_files":["a.go"],"changed_symbols":[{"id":"a.go::A","name":"A","kind":"function"}],"risk":"LOW","complete":false,"graph_freshness":"pending","pending_file_count":1}`
			}
			return `{"changed_files":["internal/foo.go"],
				"changed_symbols":[{"id":"gortex/internal/foo.go::Foo","name":"Foo","kind":"function","file_path":"gortex/internal/foo.go"}],
				"risk":"CRITICAL","summary":"1","scope":"all","repo":"gortex","repo_root":"` + jsonPathFixture(repoFixtureRoot) + `"}`
		case "get_test_targets":
			return stopTests
		}
		return ""
	})
	port := srv.port(t)
	briefings := map[string]string{
		"attributed":   stopHook(t, port, "wording-owned", repoFixtureRoot),
		"unattributed": stopHook(t, port, "wording-tree", t.TempDir()),
	}
	for name, briefing := range briefings {
		if briefing == "" {
			t.Fatalf("%s: expected a briefing", name)
		}
		for _, imperative := range []string{"resolve any flagged item", "before handoff", "Run the tests above", "act on the ones"} {
			if strings.Contains(briefing, imperative) {
				t.Errorf("%s briefing still says %q:\n%s", name, imperative, briefing)
			}
		}
		for _, want := range []string{"risk `CRITICAL` (from caller fan-in, not a finding)", "No reply is needed"} {
			if !strings.Contains(briefing, want) {
				t.Errorf("%s briefing missing %q:\n%s", name, want, briefing)
			}
		}
	}
	if lagging := stopHook(t, port, "wording-lag", t.TempDir()); lagging != "" {
		t.Errorf("lagging: Stop must stay silent when relations lag (#2766):\n%s", lagging)
	}
}

func TestStopBriefingEmitsAgainWhenChangeSetChanges(t *testing.T) {
	withSessionDir(t)
	srv := newScriptedFakeServer(t, func(tool string, call int) string {
		if tool != "detect_changes" {
			return ""
		}
		if call == 0 {
			return stopFooChanges
		}
		return stopFooBarChanges
	})
	cwd := t.TempDir()
	if first := stopHook(t, srv.port(t), "change-a", cwd); first == "" {
		t.Fatal("first Stop must report")
	}
	if second := stopHook(t, srv.port(t), "change-a", cwd); !strings.Contains(second, "2 symbol(s)") {
		t.Fatalf("a new edit must be reported:\n%s", second)
	}
}

// A commit empties the change set; the same edit made again afterwards is a
// new change and is reported again.
func TestStopBriefingReportsAgainAfterTreeGoesClean(t *testing.T) {
	withSessionDir(t)
	srv := newScriptedFakeServer(t, func(tool string, call int) string {
		if tool != "detect_changes" {
			return ""
		}
		if call == 1 {
			return stopNoChanges
		}
		return stopFooChanges
	})
	cwd := t.TempDir()
	if first := stopHook(t, srv.port(t), "clean-a", cwd); first == "" {
		t.Fatal("first Stop must report")
	}
	if clean := stopHook(t, srv.port(t), "clean-a", cwd); clean != "" {
		t.Fatalf("a clean tree must be silent:\n%s", clean)
	}
	if again := stopHook(t, srv.port(t), "clean-a", cwd); again == "" {
		t.Fatal("the same edit after a clean tree must be reported again")
	}
}

// Without a session ID there is nothing to remember a report against, so
// every Stop reports as before.
func TestStopBriefingWithoutSessionIDAlwaysEmits(t *testing.T) {
	withSessionDir(t)
	srv := newScriptedFakeServer(t, func(tool string, _ int) string {
		if tool == "detect_changes" {
			return stopFooChanges
		}
		return ""
	})
	cwd := t.TempDir()
	for i := range 2 {
		if got := stopHook(t, srv.port(t), "", cwd); got == "" {
			t.Fatalf("Stop %d without a session ID was silenced", i+1)
		}
	}
}

// Clearing the record after a clean tree must not depend on the gate's lock:
// a clear that gave up on a held lock kept the old record, and the same edit
// made again was then suppressed as a repeat.
func TestStopBriefingClearIgnoresAHeldLock(t *testing.T) {
	withSessionDir(t)
	srv := newScriptedFakeServer(t, func(tool string, call int) string {
		if tool != "detect_changes" {
			return ""
		}
		if call == 1 {
			return stopNoChanges
		}
		return stopFooChanges
	})
	cwd := t.TempDir()
	if first := stopHook(t, srv.port(t), "held-a", cwd); first == "" {
		t.Fatal("first Stop must report")
	}
	lock := flock.New(filepath.Join(filepath.Dir(stopReportPath("held-a")), stopReportLockName))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		t.Fatalf("take the gate's lock: locked=%v err=%v", locked, err)
	}
	clean := stopHook(t, srv.port(t), "held-a", cwd)
	_ = lock.Close()
	if clean != "" {
		t.Fatalf("a clean tree must be silent:\n%s", clean)
	}
	if again := stopHook(t, srv.port(t), "held-a", cwd); again == "" {
		t.Fatal("the same edit after a clean tree was suppressed because the clear could not take the lock")
	}
}
