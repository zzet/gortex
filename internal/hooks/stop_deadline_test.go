package hooks

import (
	"bufio"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/testenv"
)

// The Stop hook answers within stopHookBudget of its start whatever the
// daemon does: one absolute deadline covers the socket connect, the
// handshake, each sequential call and the HTTP fallback. The tests shrink the
// budget to keep the suite fast; the deadline arithmetic is the same at 4 s.

const deadlineTestBudget = time.Second

// deadlineChangeSet is an unattributed change set with two indexed symbols,
// so the briefing goes on to ask for every diagnostic section.
const deadlineChangeSet = `{
	"changed_files":["internal/foo.go","internal/bar.go"],
	"changed_symbols":[
		{"id":"internal/foo.go::Foo","name":"Foo","kind":"function"},
		{"id":"internal/bar.go::Bar","name":"Bar","kind":"method"}
	],
	"risk":"MEDIUM","summary":"2 symbols touched"
}`

const skippedChecksNote = "Some checks were skipped"

func withStopHookBudget(t *testing.T, budget time.Duration) {
	t.Helper()
	old := stopHookBudget
	stopHookBudget = budget
	t.Cleanup(func() { stopHookBudget = old })
}

func withHookCWDForTest(t *testing.T, cwd string) {
	t.Helper()
	setHookCWD(cwd)
	t.Cleanup(func() { setHookCWD("") })
}

// closedPort returns a loopback port nothing listens on, so the HTTP surface
// refuses at once.
func closedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func stopPayload(t *testing.T, sessionID string) []byte {
	t.Helper()
	return mustJSON(t, map[string]any{
		"hook_event_name": "Stop", "stop_hook_active": false,
		"session_id": sessionID, "cwd": repoFixtureRoot,
	})
}

// runStopWithin runs one Stop invocation and returns its briefing. It fails
// when the hook takes longer than stopHookBudget, and stops waiting for a hook
// that is still running well past it.
func runStopWithin(t *testing.T, data []byte, port int) string {
	t.Helper()
	budget := stopHookBudget
	type result struct {
		out     string
		elapsed time.Duration
	}
	done := make(chan result, 1)
	go func() {
		started := time.Now()
		out := captureStdout(t, func() { runPostTask(data, port) })
		done <- result{out, time.Since(started)}
	}()
	var r result
	select {
	case r = <-done:
	case <-time.After(budget + 2*time.Second):
		t.Fatalf("Stop hook still running %v after its start; the budget is %v", budget+2*time.Second, budget)
	}
	t.Logf("Stop hook returned in %v (budget %v)", r.elapsed, budget)
	if r.elapsed > budget {
		t.Errorf("Stop hook took %v, over its %v budget", r.elapsed, budget)
	}
	if r.out == "" {
		t.Fatal("Stop hook printed nothing; want the briefing built from what answered in time")
	}
	decoded := decodeHookOutput(t, r.out)
	if decoded.HookSpecificOutput == nil || decoded.HookSpecificOutput.HookEventName != "Stop" {
		t.Fatalf("Stop output is not a Stop envelope: %s", r.out)
	}
	return decoded.HookSpecificOutput.AdditionalContext
}

func requireBriefingContains(t *testing.T, briefing string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(briefing, want) {
			t.Errorf("briefing missing %q\n---\n%s", want, briefing)
		}
	}
}

// stubDaemonTools answers the hook's socket calls from answer, by tool name.
func stubDaemonTools(t *testing.T, answer func(name string) string) {
	t.Helper()
	old := callServerToolDaemonFn
	callServerToolDaemonFn = func(_, name string, _ map[string]any) (string, bool) {
		raw := answer(name)
		return raw, raw != ""
	}
	t.Cleanup(func() { callServerToolDaemonFn = old })
}

// startRawHookDaemon listens on a scratch socket with the production socket
// transport wired in, and hands every accepted connection to serve.
func startRawHookDaemon(t *testing.T, serve func(conn net.Conn)) {
	t.Helper()
	socket := filepath.Join(testenv.ShortTempDir(t), "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen %s: %v", socket, err)
	}
	t.Cleanup(func() { _ = l.Close() })
	t.Setenv("GORTEX_DAEMON_SOCKET", socket)
	old := callServerToolDaemonFn
	callServerToolDaemonFn = callServerToolViaDaemon
	t.Cleanup(func() { callServerToolDaemonFn = old })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				serve(conn)
			}()
		}
	}()
}

func writeToolResult(t *testing.T, conn net.Conn, text string) {
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1,
		"result": map[string]any{"content": []map[string]any{{"type": "text", "text": text}}},
	})
	if err != nil {
		t.Error(err)
		return
	}
	_, _ = conn.Write(append(frame, '\n'))
}

// A daemon that answers detect_changes and then stalls every later call, in
// the handshake or in the exchange, costs the hook its budget and no more.
func TestStopHookDeadlineStalledDaemon(t *testing.T) {
	for _, stall := range []string{"handshake", "exchange"} {
		t.Run(stall, func(t *testing.T) {
			withStopHookBudget(t, deadlineTestBudget)
			withHookCWDForTest(t, repoFixtureRoot)
			release := make(chan struct{})
			var conns atomic.Int32
			startRawHookDaemon(t, func(conn net.Conn) {
				r := bufio.NewReader(conn)
				if _, err := r.ReadBytes('\n'); err != nil {
					return
				}
				first := conns.Add(1) == 1
				if !first && stall == "handshake" {
					<-release
					return
				}
				_, _ = conn.Write([]byte(`{"ok":true}` + "\n"))
				if _, err := r.ReadBytes('\n'); err != nil {
					return
				}
				if !first {
					<-release
					return
				}
				writeToolResult(t, conn, deadlineChangeSet)
			})
			t.Cleanup(func() { close(release) })

			briefing := runStopWithin(t, stopPayload(t, ""), closedPort(t))
			requireBriefingContains(t, briefing, "Working-Tree Diagnostics", "risk `MEDIUM`", skippedChecksNote)
		})
	}
}

// Fast change detection followed by diagnostics that never answer: the
// sections that answered are kept, and the briefing says the rest is missing.
func TestStopHookDeadlineSlowDiagnostics(t *testing.T) {
	withStopHookBudget(t, deadlineTestBudget)
	withHookCWDForTest(t, repoFixtureRoot)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stubDaemonTools(t, func(name string) string {
		switch name {
		case "detect_changes":
			return deadlineChangeSet
		case "get_test_targets":
			return "internal/foo_test.go TestFoo\n"
		case "check_guards":
			return "boundary my-rule ui imports db\n"
		}
		<-release
		return ""
	})

	briefing := runStopWithin(t, stopPayload(t, ""), closedPort(t))
	requireBriefingContains(t, briefing,
		"Tests Covering These Symbols", "internal/foo_test.go TestFoo",
		"Guard Violations", "boundary my-rule",
		skippedChecksNote)
}

// Test targets and guards are asked for before the owned-risk recompute, so a
// slow explain_change_impact cannot take their time.
func TestStopHookDeadlineTestsAndGuardsFirst(t *testing.T) {
	withStopHookBudget(t, deadlineTestBudget)
	withSessionDir(t)
	withTrackedRepos(t, daemon.TrackedRepoStatus{Prefix: "gortex", Path: repoFixtureRoot})
	saveSessionState("sess-a", sessionState{
		WrittenPaths: []string{filepath.Join(repoFixtureRoot, "internal", "hooks", "posttask.go")},
	})
	withHookCWDForTest(t, repoFixtureRoot)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stubDaemonTools(t, func(name string) string {
		switch name {
		case "detect_changes":
			return incidentChangeSet()
		case "get_test_targets":
			return "internal/hooks/posttask_test.go TestRunPostTask\n"
		case "check_guards":
			return "boundary hooks-rule hooks import mcp\n"
		}
		<-release
		return ""
	})

	briefing := runStopWithin(t, stopPayload(t, "sess-a"), closedPort(t))
	requireBriefingContains(t, briefing,
		"Post-Task Diagnostics", "risk `unknown`",
		"internal/hooks/posttask_test.go TestRunPostTask", "boundary hooks-rule",
		skippedChecksNote)
}

// The HTTP fallback is bounded by the same deadline: a surface that answers
// change detection and then hangs costs the hook its budget, not 2 s a call.
func TestStopHookDeadlineSlowHTTPFallback(t *testing.T) {
	withStopHookBudget(t, deadlineTestBudget)
	withHookCWDForTest(t, repoFixtureRoot) // the socket answers nothing (TestMain's stub)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/v1/tools/")
		text := deadlineChangeSet
		switch name {
		case "detect_changes":
		case "get_test_targets":
			text = "internal/foo_test.go TestFoo\n"
		default:
			select {
			case <-release:
			case <-time.After(5 * time.Second):
			}
			http.NotFound(w, r)
			return
		}
		body, _ := json.Marshal(map[string]any{"content": []map[string]any{{"type": "text", "text": text}}})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	briefing := runStopWithin(t, stopPayload(t, ""), portFromURL(t, srv.URL))
	requireBriefingContains(t, briefing, "Working-Tree Diagnostics", "internal/foo_test.go TestFoo", skippedChecksNote)
}

// The repeat gate's lock wait runs inside the budget: with the lock held by
// another Stop process and the diagnostics using all the time they are given,
// the hook still finishes in budget and fails open with the whole report.
func TestStopHookDeadlineCountsReportLockWait(t *testing.T) {
	withStopHookBudget(t, deadlineTestBudget)
	withSessionDir(t)
	withHookCWDForTest(t, repoFixtureRoot)
	path := stopReportPath("sess-b")
	if path == "" {
		t.Fatal("no stop-report path for the session")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	held := flock.New(filepath.Join(filepath.Dir(path), stopReportLockName))
	if err := held.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stubDaemonTools(t, func(name string) string {
		if name == "detect_changes" {
			return deadlineChangeSet
		}
		<-release
		return ""
	})

	briefing := runStopWithin(t, stopPayload(t, "sess-b"), closedPort(t))
	requireBriefingContains(t, briefing, "Working-Tree Diagnostics", skippedChecksNote)
}

// With a responsive daemon nothing is skipped, and the briefing carries no
// note about the budget.
func TestStopHookDeadlineResponsiveDaemonKeepsEverySection(t *testing.T) {
	withStopHookBudget(t, deadlineTestBudget)
	srv := newFakeServer(map[string]string{
		"detect_changes":   deadlineChangeSet,
		"get_test_targets": "internal/foo_test.go TestFoo\n",
		"check_guards":     "boundary my-rule ui imports db\n",
		"analyze":          "function Orphan internal/foo.go::Foo unused fan_in=0\n",
		"contracts":        "matched: 0 pairs\norphan providers: 1\n  [gortex] http::GET::/api/ghost api.go:12\norphan consumers: 0\n",
	})
	t.Cleanup(srv.Close)

	briefing := runStopWithin(t, stopPayload(t, ""), portFromURL(t, srv.URL))
	requireBriefingContains(t, briefing,
		"Tests Covering These Symbols", "Guard Violations", "Potential Dead Code", "API Contract Issues")
	if strings.Contains(briefing, skippedChecksNote) {
		t.Errorf("a responsive daemon must not be reported as cut short\n---\n%s", briefing)
	}
}

// Outside a Stop hook there is no hook deadline, and the deadline a Stop hook
// sets is cleared when it returns.
func TestStopHookDeadlineClearedAfterTheHook(t *testing.T) {
	if !hookDeadline().IsZero() {
		t.Fatal("a hook deadline is set outside any hook")
	}
	end := beginStopDeadline(time.Now())
	outer := hookDeadline()
	if outer.IsZero() {
		t.Fatal("beginStopDeadline set no deadline")
	}
	beginStopDeadline(time.Now().Add(time.Hour))()
	if got := hookDeadline(); !got.Equal(outer) {
		t.Errorf("a nested entry point moved the deadline from %v to %v", outer, got)
	}
	end()
	if !hookDeadline().IsZero() || hookDeadlineWasCut() {
		t.Error("the hook deadline outlived the hook")
	}
}
