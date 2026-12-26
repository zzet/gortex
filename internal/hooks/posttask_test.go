package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/localizationauth"
)

func TestRunPostTask_RejectsWrongEvent(t *testing.T) {
	data := []byte(`{"hook_event_name":"PreToolUse"}`)
	out := captureStdout(t, func() { runPostTask(data, 0) })
	if out != "" {
		t.Errorf("expected silent no-op for wrong event, got: %q", out)
	}
}

func TestRunPostTask_StopHookActive_Skips(t *testing.T) {
	// stop_hook_active=true means we're already inside a Stop-hook loop;
	// firing again would recurse.
	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":true}`)
	out := captureStdout(t, func() { runPostTask(data, 1) })
	if out != "" {
		t.Errorf("expected no output when stop_hook_active, got: %q", out)
	}
}

func TestRunPostTask_NoBridge(t *testing.T) {
	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, 1) })
	if out != "" {
		t.Errorf("expected no output when bridge unreachable, got: %q", out)
	}
}

// TestRunPostTask_SlowUnreachableBridge_Silent is the deterministic repro for
// #2250: TestRunPostTask_NoBridge fails on WSL2 because the refused dial to the
// bridge there takes longer than detectChangesWait. detectChangeSet read such a
// slow transport failure as a busy daemon that answered late, instead of as an
// unreachable bridge, and the Stop hook emitted the "relations: pending" briefing
// where runPostTask promises silence. A live hook always probes the daemon socket
// first (dispatch records hookCWD), so the daemon-socket seam makes the slow
// refusal deterministic: it reports the daemon as not reached only once
// detectChangesWait has passed, and the HTTP fallback to the unreachable port
// fails exactly as in TestRunPostTask_NoBridge.
func TestRunPostTask_SlowUnreachableBridge_Silent(t *testing.T) {
	delay := detectChangesWait + slowTransportFailureSlack
	old := callServerToolDaemonFn
	callServerToolDaemonFn = func(_, _ string, _ map[string]any) (string, bool) {
		time.Sleep(delay)
		return "", false
	}
	t.Cleanup(func() { callServerToolDaemonFn = old })
	setHookCWD(t.TempDir())
	defer setHookCWD("")

	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, 1) })
	if out != "" {
		t.Errorf("expected no output when bridge unreachable, got: %q", out)
	}
}

// TestRunPostTask_SocketRefusedLate_StaysSilent covers the other answer the
// daemon-socket seam can give, on the path a live Stop hook takes: a busy
// daemon takes the detect_changes call up only after wait_deadline has passed
// and refuses it with a tool error. The daemon was reached, with nothing
// usable, so detectChangeSet reports (nil, false) — a busy daemon, not an
// unreachable bridge — and the Stop hook used to turn that into "relations:
// pending". That advisory carries no result to act on, so Stop stays silent
// (#2766); the seam's verdict is still pinned here, as it is what keeps this
// case distinct from an unreachable bridge. The call must end at the socket:
// nothing usually listens on the HTTP port in a live session, and falling
// through to it would report an unreachable bridge instead.
func TestRunPostTask_SocketRefusedLate_StaysSilent(t *testing.T) {
	old := callServerToolDaemonFn
	callServerToolDaemonFn = func(_, _ string, _ map[string]any) (string, bool) {
		time.Sleep(detectChangesWait + slowTransportFailureSlack)
		return "", true
	}
	t.Cleanup(func() { callServerToolDaemonFn = old })
	setHookCWD(t.TempDir())
	defer setHookCWD("")

	started := time.Now()
	changes, answered := detectChangeSet(1)
	if changes != nil || answered {
		t.Errorf("detectChangeSet on a late socket refusal = (%v, %v), want (nil, false)", changes, answered)
	}
	if elapsed := time.Since(started); elapsed < detectChangesWait {
		t.Fatalf("the refusal arrived after %v, before detectChangesWait; the late branch is not exercised", elapsed)
	}

	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, 1) })
	if out != "" {
		t.Errorf("Stop reported a late refusal that carries no result, which Claude Code answers with another turn, got: %q", out)
	}
}

// TestRunPostTask_PendingWithoutResult_StaysSilent is the deterministic repro
// for #2766. A Claude Code Stop hook reached the daemon, which did not answer
// detect_changes within detectChangesBudget. laggingChangesBriefing turned
// that into "relations: pending (detect_changes did not answer within 300ms)"
// before any symbol-level check ran, claudeStopBriefing wrapped it in
// hookSpecificOutput.additionalContext, and Claude Code, which answers
// additionalContext on Stop, began another turn with nothing to act on.
//
// The daemon is reached (it took the call), the session is fresh (no earlier
// report for the repeat gate to suppress) and no claim check applies, so the
// pending advisory is the only candidate output, and Stop must print nothing.
// The same bridge answering in time with a change set is still briefed.
func TestRunPostTask_PendingWithoutResult_StaysSilent(t *testing.T) {
	withSessionDir(t)
	saveSessionState("writer", sessionState{WrittenPaths: []string{"a.go"}})

	// The connected bridge of TestRunPostTask_SocketRefusedLate_StaysSilent,
	// holding the change result past the detection deadline: the hook gives
	// the call up at detectChangesBudget, before the answer exists for it.
	const changeSet = `{"changed_files":["a.go"],"changed_symbols":[{"id":"a.go::A","name":"A","kind":"function"}],"risk":"LOW","summary":"1"}`
	var took atomic.Int32
	old := callServerToolDaemonFn
	callServerToolDaemonFn = func(_, _ string, _ map[string]any) (string, bool) {
		took.Add(1)
		time.Sleep(detectChangesBudget + slowTransportFailureSlack)
		return changeSet, true
	}
	t.Cleanup(func() { callServerToolDaemonFn = old })
	setHookCWD(t.TempDir())
	defer setHookCWD("")

	for _, session := range []string{"", "writer"} {
		t.Run("session="+session, func(t *testing.T) {
			data := mustJSON(t, map[string]any{"hook_event_name": "Stop", "stop_hook_active": false, "session_id": session})
			before := took.Load()
			out := captureStdout(t, func() { runPostTask(data, 1) })
			if took.Load() == before {
				t.Fatal("the Stop hook never reached the daemon; the silence below would be an unreachable bridge's")
			}
			if out != "" {
				t.Errorf("Stop reported a detect_changes that returned no result, which Claude Code answers with another turn:\n%s", out)
			}
		})
	}

	// A change set that arrives in time is a real finding, and is still briefed.
	callServerToolDaemonFn = func(_, _ string, _ map[string]any) (string, bool) { return changeSet, true }
	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	if out := captureStdout(t, func() { runPostTask(data, 1) }); !strings.Contains(out, "Diagnostics") {
		t.Errorf("a detect_changes that answered in time was not briefed:\n%q", out)
	}
}

// TestRunPostTask_LaggingRelations_StaysSilent covers the second path in #2766:
// detect_changes answers within the budget, but with lagging relations
// (graph_freshness / graph_status pending, or files_pending). Because no symbol
// diagnostics run over lagging relations, Stop must stay silent instead of
// emitting a "relations: pending" advisory that can start another turn over
// nothing. PostToolUse still keeps its freshness label, and a ready change set
// with findings is still briefed on Stop.
func TestRunPostTask_LaggingRelations_StaysSilent(t *testing.T) {
	withSessionDir(t)
	root := t.TempDir()
	saveSessionState("writer", sessionState{WrittenPaths: []string{filepath.Join(root, "a.go")}})

	cases := map[string]map[string]any{
		"primary_pending": {
			"changed_files":      []string{"a.go"},
			"changed_symbols":    []map[string]string{{"id": "a.go::A", "name": "A", "kind": "function"}},
			"risk":               "LOW",
			"complete":           false,
			"graph_freshness":    "pending",
			"pending_file_count": 1,
			"repo_root":          root,
		},
		"worktree_pending": {
			"changed_files":   []string{"a.go"},
			"changed_symbols": []any{},
			"risk":            "UNKNOWN",
			"complete":        false,
			"graph_status":    "pending",
			"repo_root":       root,
		},
		"files_pending": {
			"changed_files":   []string{},
			"changed_symbols": []any{},
			"risk":            "UNKNOWN",
			"complete":        false,
			"graph_status":    "pending",
			"files_pending":   true,
			"repo_root":       root,
		},
	}

	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newRecordingFakeServer(map[string]string{
				"detect_changes":   string(mustJSON(t, payload)),
				"get_test_targets": "a_test.go TestA\n",
			})
			defer srv.Close()
			port := portFromURL(t, srv.URL)

			for _, session := range []string{"", "writer"} {
				before := srv.callCount("detect_changes")
				data := mustJSON(t, map[string]any{"hook_event_name": "Stop", "stop_hook_active": false, "session_id": session, "cwd": root})
				out := captureStdout(t, func() { runPostTask(data, port) })
				if srv.callCount("detect_changes") != before+1 {
					t.Fatalf("session %q: expected 1 detect_changes call", session)
				}
				if n := srv.callCount("get_test_targets"); n != 0 {
					t.Errorf("session %q: diagnostics ran over lagging relations (%d get_test_targets calls)", session, n)
				}
				if out != "" {
					t.Errorf("session %q: Stop emitted a lagging advisory with no finding:\n%s", session, out)
				}
			}

			// PostToolUse keeps its freshness label on the same lagging answer.
			postTool := buildMutationBriefing(port, sessionScope{SessionID: "writer", CWD: root})
			if !strings.Contains(postTool, "relations: pending") {
				t.Errorf("PostToolUse dropped its freshness label:\n%q", postTool)
			}
		})
	}

	// Once relations are ready, Stop still reports findings.
	ready := newFakeServer(map[string]string{
		"detect_changes":   `{"changed_files":["a.go"],"changed_symbols":[{"id":"a.go::A","name":"A","kind":"function"}],"risk":"LOW","summary":"1"}`,
		"get_test_targets": "a_test.go TestA\n",
	})
	defer ready.Close()
	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, portFromURL(t, ready.URL)) })
	if !strings.Contains(out, "Diagnostics") || !strings.Contains(out, "a_test.go") {
		t.Errorf("ready change set was not briefed on Stop:\n%q", out)
	}
}

// TestRunPostTask_NonPendingGraphStatus_ReportsOnStop verifies that lasting
// non-ready graph states (failed, stale, superseded) still emit a short notice
// on Stop naming the state and that symbol-level diagnostics could not run,
// rather than being silenced like transient pending states (#2766).
func TestRunPostTask_NonPendingGraphStatus_ReportsOnStop(t *testing.T) {
	root := t.TempDir()
	cases := map[string]struct {
		state   string
		payload map[string]any
	}{
		"graph_status_failed": {
			state: "failed",
			payload: map[string]any{
				"changed_files":   []string{"a.go"},
				"changed_symbols": []any{},
				"risk":            "UNKNOWN",
				"complete":        false,
				"graph_status":    "failed",
				"repo_root":       root,
			},
		},
		"graph_status_stale": {
			state: "stale",
			payload: map[string]any{
				"changed_files":   []string{"a.go"},
				"changed_symbols": []any{},
				"risk":            "UNKNOWN",
				"complete":        false,
				"graph_status":    "stale",
				"repo_root":       root,
			},
		},
		"graph_status_superseded": {
			state: "superseded",
			payload: map[string]any{
				"changed_files":   []string{"a.go"},
				"changed_symbols": []any{},
				"risk":            "UNKNOWN",
				"complete":        false,
				"graph_status":    "superseded",
				"repo_root":       root,
			},
		},
		"graph_freshness_failed": {
			state: "failed",
			payload: map[string]any{
				"changed_files":      []string{"a.go"},
				"changed_symbols":    []map[string]string{{"id": "a.go::A", "name": "A", "kind": "function"}},
				"risk":               "LOW",
				"complete":           false,
				"graph_freshness":    "failed",
				"pending_file_count": 1,
				"repo_root":          root,
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			withSessionDir(t)
			saveSessionState("writer", sessionState{WrittenPaths: []string{filepath.Join(root, "a.go")}})
			srv := newRecordingFakeServer(map[string]string{
				"detect_changes":   string(mustJSON(t, tc.payload)),
				"get_test_targets": "a_test.go TestA\n",
			})
			defer srv.Close()
			port := portFromURL(t, srv.URL)

			wantLine := fmt.Sprintf("relations: %s (1 files)", tc.state)
			for _, session := range []string{"", "writer"} {
				before := srv.callCount("detect_changes")
				data := mustJSON(t, map[string]any{"hook_event_name": "Stop", "stop_hook_active": false, "session_id": session, "cwd": root})
				out := captureStdout(t, func() { runPostTask(data, port) })
				if srv.callCount("detect_changes") != before+1 {
					t.Fatalf("session %q: expected 1 detect_changes call", session)
				}
				if n := srv.callCount("get_test_targets"); n != 0 {
					t.Errorf("session %q: diagnostics ran for non-ready state %q (%d get_test_targets calls)", session, tc.state, n)
				}
				if out == "" {
					t.Fatalf("session %q: Stop stayed silent for non-pending graph state %q", session, tc.state)
				}
				var payload HookOutput
				if err := json.Unmarshal([]byte(out), &payload); err != nil {
					t.Fatalf("session %q: output not valid HookOutput JSON: %v\n%s", session, err, out)
				}
				if payload.HookSpecificOutput == nil || payload.HookSpecificOutput.HookEventName != "Stop" {
					t.Fatalf("session %q: hookSpecificOutput missing or wrong event name: %s", session, out)
				}
				ac := payload.HookSpecificOutput.AdditionalContext
				if !strings.Contains(ac, wantLine) {
					t.Errorf("session %q: Stop notice missing %q:\n%s", session, wantLine, ac)
				}
				if !strings.Contains(ac, "symbol-level diagnostics could not run") {
					t.Errorf("session %q: Stop notice missing diagnostics-could-not-run note:\n%s", session, ac)
				}
				for _, banned := range []string{"still publishing", "catches up"} {
					if strings.Contains(ac, banned) {
						t.Errorf("session %q: Stop notice falsely implies %q will clear:\n%s", session, banned, ac)
					}
				}
			}
		})
	}
}

// dropConnection takes the connection out of the server's hands and closes it
// after delay without writing a response, so the client's request fails at the
// transport level — like a refused dial, only at a time the test chooses.
func dropConnection(w http.ResponseWriter, delay time.Duration) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	time.Sleep(delay)
	_ = conn.Close()
}

// slowTransportFailureSlack is how far past detectChangesWait a test lands a
// transport failure it delays itself: enough that timer jitter cannot drop it
// back before the deadline, little enough to leave the rest of the budget as
// headroom.
const slowTransportFailureSlack = 20 * time.Millisecond

// A transport failure — a refused dial, a connection dropped before any
// response — means the bridge was not reached, however long the failure took;
// any answer at all — a non-200, a tool error — means it was. callServerTool
// used to fold both into "", leaving the briefing to tell them apart by timing.
func TestCallServerToolHTTP_ReportsWhetherTheBridgeAnswered(t *testing.T) {
	servers := map[string]*httptest.Server{}
	for name, handler := range map[string]http.HandlerFunc{
		"connection dropped": func(w http.ResponseWriter, _ *http.Request) { dropConnection(w, 0) },
		"not found":          func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) },
		"tool error": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"wait_deadline is not in the future"}],"isError":true}`))
		},
	} {
		servers[name] = httptest.NewServer(handler)
		defer servers[name].Close()
	}
	answer := newFakeServer(map[string]string{"detect_changes": `{"changed_files":[],"changed_symbols":[]}`})
	defer answer.Close()

	for name, tc := range map[string]struct {
		port    int
		raw     string
		reached bool
	}{
		"no listener":        {port: 1},
		"connection dropped": {port: portFromURL(t, servers["connection dropped"].URL)},
		"not found":          {port: portFromURL(t, servers["not found"].URL), reached: true},
		"tool error":         {port: portFromURL(t, servers["tool error"].URL), reached: true},
		"answer":             {port: portFromURL(t, answer.URL), raw: `{"changed_files":[],"changed_symbols":[]}`, reached: true},
	} {
		t.Run(name, func(t *testing.T) {
			if raw, reached := callServerToolHTTP(tc.port, "detect_changes", nil); raw != tc.raw || reached != tc.reached {
				t.Errorf("callServerToolHTTP = (%q, %v), want (%q, %v)", raw, reached, tc.raw, tc.reached)
			}
			raw, answered, reached := callServerToolWithin(tc.port, "detect_changes", nil, time.Second)
			if !answered || raw != tc.raw || reached != tc.reached {
				t.Errorf("callServerToolWithin = (%q, %v, %v), want (%q, true, %v)", raw, answered, reached, tc.raw, tc.reached)
			}
		})
	}
}

// The briefing tells an unreachable bridge from a busy daemon by whether a
// daemon answered, never by how long the failure took: a transport failure that
// outlasts detectChangesWait — a refused dial on WSL2 does — is silence, and the
// "relations: pending" advisory is kept for a daemon that answered late with
// nothing usable, or not at all inside the budget (#2250).
func TestDetectChangeSet_TellsUnreachableFromBusy(t *testing.T) {
	delay := detectChangesWait + slowTransportFailureSlack
	servers := map[string]*httptest.Server{}
	for name, handler := range map[string]http.HandlerFunc{
		// The #2250 shape: the connection is taken and dropped without a
		// response only once detectChangesWait has passed.
		"slow transport failure": func(w http.ResponseWriter, _ *http.Request) { dropConnection(w, delay) },
		"stalled": func(w http.ResponseWriter, _ *http.Request) {
			dropConnection(w, detectChangesBudget+100*time.Millisecond)
		},
		"refused late": func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if deadline, err := time.Parse(time.RFC3339Nano, fmt.Sprint(req.Arguments["wait_deadline"])); err == nil {
				time.Sleep(time.Until(deadline) + 10*time.Millisecond)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"wait_deadline is not in the future"}],"isError":true}`))
		},
	} {
		servers[name] = httptest.NewServer(handler)
		defer servers[name].Close()
	}

	for name, tc := range map[string]struct {
		port     int
		answered bool
		// slow marks a bridge whose failure lands past detectChangesWait: the
		// timing the briefing must not read as reachability.
		slow bool
	}{
		"no listener":            {port: 1, answered: true},
		"slow transport failure": {port: portFromURL(t, servers["slow transport failure"].URL), answered: true, slow: true},
		"stalled":                {port: portFromURL(t, servers["stalled"].URL)},
		"refused late":           {port: portFromURL(t, servers["refused late"].URL)},
	} {
		t.Run(name, func(t *testing.T) {
			started := time.Now()
			changes, answered := detectChangeSet(tc.port)
			if changes != nil || answered != tc.answered {
				t.Errorf("detectChangeSet = (%v, %v), want (nil, %v)", changes, answered, tc.answered)
			}
			if tc.slow && time.Since(started) < detectChangesWait {
				t.Fatalf("the transport failure came after %v, before detectChangesWait; the timing inference is not exercised", time.Since(started))
			}
		})
	}
}

// When dialing an unreachable port takes >= detectChangesBudget (e.g. a slow
// refused dial on WSL2 taking >= 300ms), callServerToolWithin must still report
// it as unreachable (answered=true, reached=false) rather than stalled, so
// detectChangeSet and runPostTask stay silent instead of emitting relations:
// pending.
func TestDetectChangeSet_SlowDialPastBudget_Silent(t *testing.T) {
	oldDial := callServerToolDialFn
	callServerToolDialFn = func(ctx context.Context, _, _ string) (net.Conn, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(detectChangesBudget + 200*time.Millisecond):
			return nil, errors.New("connection refused")
		}
	}
	t.Cleanup(func() { callServerToolDialFn = oldDial })

	raw, answered, reached := callServerToolWithin(1, "detect_changes", nil, 50*time.Millisecond)
	if raw != "" || !answered || reached {
		t.Fatalf("callServerToolWithin on slow dial = (%q, %v, %v), want (\"\", true, false)", raw, answered, reached)
	}

	changes, dcAnswered := detectChangeSet(1)
	if changes != nil || !dcAnswered {
		t.Fatalf("detectChangeSet on slow dial past budget = (%v, %v), want (nil, true)", changes, dcAnswered)
	}

	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, 1) })
	if out != "" {
		t.Errorf("expected no output when dial times out without connecting, got: %q", out)
	}
}

func TestRunPostTask_NoChanges_Silent(t *testing.T) {
	srv := newFakeServer(map[string]string{
		"detect_changes": `{"changed_files":[],"changed_symbols":[],"risk":"NONE","summary":"no indexed symbols affected"}`,
	})
	defer srv.Close()

	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, portFromURL(t, srv.URL)) })
	if out != "" {
		t.Errorf("expected silent no-op when nothing changed, got: %q", out)
	}
}

func TestRunPostTask_RendersDiagnostics(t *testing.T) {
	changedJSON := `{
		"changed_files":["internal/foo.go","internal/bar.go"],
		"changed_symbols":[
			{"id":"internal/foo.go::Foo","name":"Foo","kind":"function"},
			{"id":"internal/bar.go::Bar","name":"Bar","kind":"method"}
		],
		"risk":"MEDIUM",
		"summary":"2 symbols touched"
	}`
	srv := newFakeServer(map[string]string{
		"detect_changes":   changedJSON,
		"get_test_targets": "internal/foo_test.go::TestFoo\ninternal/bar_test.go::TestBar",
		"check_guards":     "boundary my-rule cross-layer import violates ui→db\n",
		"analyze":          "function Orphan internal/foo.go::Foo unused fan_in=0\n",
		"contracts":        "matched: 0 pairs\norphan providers: 1\n  [gortex] http::GET::/api/ghost api.go:12\norphan consumers: 0\n",
	})
	defer srv.Close()
	port := portFromURL(t, srv.URL)

	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, port) })

	if out == "" {
		t.Fatal("expected diagnostic output when changes are present")
	}
	var payload HookOutput
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("output not valid HookOutput JSON: %v\n%s", err, out)
	}
	if payload.HookSpecificOutput == nil || payload.HookSpecificOutput.HookEventName != "Stop" {
		t.Fatal("hookSpecificOutput missing or wrong event name")
	}

	ac := payload.HookSpecificOutput.AdditionalContext
	mustContain := []string{
		"Working-Tree Diagnostics",
		"risk `MEDIUM`",
		"Tests Covering These Symbols",
		"internal/foo_test.go::TestFoo",
		"Guard Violations",
		"boundary my-rule",
		"Potential Dead Code",
		"internal/foo.go::Foo", // only the changed-symbol intersection
		"API Contract Issues",
		"orphan provider",
	}
	for _, frag := range mustContain {
		if !strings.Contains(ac, frag) {
			t.Errorf("briefing missing %q\n---\n%s", frag, ac)
		}
	}
}

// TestPostTaskBriefing_DisclosesWholeTreeScope pins the honesty contract: the
// briefing must name the tree it diffed, admit it does not attribute changes to
// a session, admit untracked files are invisible, and must not tell the agent to
// run tests for work that may not be its own.
func TestPostTaskBriefing_DisclosesWholeTreeScope(t *testing.T) {
	srv := newRecordingFakeServer(map[string]string{
		"detect_changes": `{
			"changed_files":["internal/foo.go"],
			"changed_symbols":[{"id":"internal/foo.go::Foo","name":"Foo","kind":"function","file_path":"gortex/internal/foo.go"}],
			"risk":"LOW","summary":"1 symbol",
			"scope":"all","repo":"gortex","repo_root":"/tmp/checkout-a"
		}`,
		"get_test_targets": "internal/foo_test.go TestFoo\n",
	})
	defer srv.Close()

	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, portFromURL(t, srv.URL)) })
	if out == "" {
		t.Fatal("expected a briefing")
	}

	for _, frag := range []string{
		"/tmp/checkout-a",    // names the tree actually diffed
		"does not attribute", // admits the limitation
		"whole working tree", // states the real scope
		"Untracked",          // discloses the blind spot
		"parallel session",   // names the concurrent-session case
		"uncommitted (staged + unstaged)",
	} {
		if !strings.Contains(out, frag) {
			t.Errorf("briefing missing %q\n---\n%s", frag, out)
		}
	}
	for _, banned := range []string{
		"Run the tests above", // the old imperative
		"**Changed:**",        // the old session-implying claim
		"Post-Task",           // the old title
	} {
		if strings.Contains(out, banned) {
			t.Errorf("briefing still contains %q\n---\n%s", banned, out)
		}
	}

	// The scope we request must match the scope we claim in prose.
	calls := srv.argsFor("detect_changes")
	if len(calls) != 1 {
		t.Fatalf("expected exactly 1 detect_changes call, got %d", len(calls))
	}
	if got := calls[0]["scope"]; got != postTaskDiffScope {
		t.Errorf("detect_changes scope = %v, want %q", got, postTaskDiffScope)
	}
	if got := calls[0]["summary_only"]; got != true {
		t.Errorf("detect_changes summary_only = %v, want true", got)
	}
}

func TestRunPostTask_DeadCodeFiltersToChanged(t *testing.T) {
	// Dead-code results that don't overlap with changed symbols should
	// NOT be included — we only flag what the current task left orphaned.
	changedJSON := `{
		"changed_files":["foo.go"],
		"changed_symbols":[{"id":"foo.go::Foo","name":"Foo","kind":"function"}],
		"risk":"LOW","summary":"1 symbol"
	}`
	srv := newFakeServer(map[string]string{
		"detect_changes":   changedJSON,
		"get_test_targets": "",
		"check_guards":     "",
		"analyze":          "function SomethingElse unrelated/path.go fan_in=0\n",
		// Realistic clean output: the compact shape always leads with the
		// matched pairs and reports zero orphans at the end.
		"contracts": "matched: 2 pairs\n  c1: [a] a.go:1 -> [b] b.go:2\n  c2: [a] a.go:9 -> [b] b.go:4\norphan providers: 0\norphan consumers: 0\n",
	})
	defer srv.Close()

	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, portFromURL(t, srv.URL)) })

	if strings.Contains(out, "Potential Dead Code") {
		t.Errorf("dead-code section should be omitted when no overlap with changed symbols:\n%s", out)
	}
	if strings.Contains(out, "API Contract Issues") {
		t.Errorf("contract section should be omitted when clean:\n%s", out)
	}

	// A changed symbol whose liveness is unknown while edits are pending is
	// never reported as dead.
	pending := newFakeServer(map[string]string{
		"analyze": "relations: pending (1 files)\npending_unknown function foo.go::Foo foo.go:3\n",
	})
	defer pending.Close()
	if hits := renderDeadCodeHits(portFromURL(t, pending.URL), []string{"foo.go::Foo"}); hits != "" {
		t.Errorf("pending_unknown symbol reported as dead:\n%s", hits)
	}
}

// While the graph is still publishing edits, detect_changes answers with a
// labelled partial. PostToolUse prints the lagging label and changed files,
// while Stop stays silent because no symbol diagnostics run (#2766).
func TestPostTaskBriefingPrintsPendingRelations(t *testing.T) {
	for name, detect := range map[string]string{
		"primary": `{"changed_files":["a.go","b.go"],"changed_symbols":[{"id":"a.go::A","name":"A","kind":"function"}],
			"risk":"LOW","complete":false,"graph_freshness":"pending","pending_file_count":2,"pending_files":["a.go","b.go"]}`,
		"worktree": `{"changed_files":["a.go"],"changed_symbols":[],"risk":"UNKNOWN","complete":false,"graph_status":"pending"}`,
	} {
		for _, event := range []string{"Stop", "PostToolUse"} {
			t.Run(name+"/"+event, func(t *testing.T) {
				srv := newRecordingFakeServer(map[string]string{"detect_changes": detect, "get_test_targets": "a_test.go TestA\n"})
				defer srv.Close()
				port := portFromURL(t, srv.URL)
				started := time.Now()
				briefing := captureBriefingHook(t, event, port, "")
				want := "relations: pending (2 files)"
				if name == "worktree" {
					want = "relations: pending (1 files)"
				}
				if event == "Stop" {
					if briefing != "" {
						t.Errorf("Stop briefing emitted lagging advisory with no finding:\n%s", briefing)
					}
				} else if !strings.Contains(briefing, want) || !strings.Contains(briefing, "`a.go`") {
					t.Errorf("briefing missing %q and the changed files:\n%s", want, briefing)
				}
				if n := srv.callCount("get_test_targets"); n != 0 {
					t.Errorf("diagnostics ran over lagging relations (%d get_test_targets calls)", n)
				}
				// The wait deadline leaves time to label and return the diff.
				calls := srv.argsFor("detect_changes")
				if len(calls) != 1 {
					t.Fatalf("detect_changes calls = %d, want 1", len(calls))
				}
				deadline, err := time.Parse(time.RFC3339Nano, fmt.Sprint(calls[0]["wait_deadline"]))
				if err != nil || !deadline.After(started) || !deadline.Before(started.Add(detectChangesBudget)) {
					t.Errorf("detect_changes wait_deadline %v does not end inside the %v budget", calls[0]["wait_deadline"], detectChangesBudget)
				}
			})
		}
	}
}

func captureBriefingHook(t *testing.T, event string, port int, session string) string {
	t.Helper()
	input := postHookInput{HookEventName: event, SessionID: session}
	if event == "PostToolUse" {
		input.ToolName = "apply_patch"
		input.ToolInput = map[string]any{"command": "*** Begin Patch"}
		input.ToolResponse = "Done!"
	}
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	out := captureStdout(t, func() {
		if event == "Stop" {
			runFromBytes(t, data, port)
			return
		}
		withStdin(t, data, func() { RunCodex(port, CodexModeEnrich) })
	})
	elapsed := time.Since(started)
	if elapsed > 500*time.Millisecond {
		t.Errorf("%s briefing took %v", event, elapsed)
	}
	t.Logf("%s hook returned in %v", event, elapsed)
	if out == "" {
		return ""
	}
	decoded := decodeHookOutput(t, out)
	briefing := decoded.HookSpecificOutput
	if decoded.Decision != "" || briefing == nil || briefing.HookEventName != event || briefing.PermissionDecision != "" {
		t.Fatalf("expected a %s advisory, got %s", event, out)
	}
	return briefing.AdditionalContext
}

// A detect_changes that does not answer within its budget, and one the daemon
// reached only after its wait_deadline had passed and refused, both return well
// inside the half-second hook budget. Neither carries a result to act on, so
// Stop stays silent whatever the session wrote (#2766). PostToolUse, which
// lands mid-turn, still reports the busy detect_changes, except to a session
// that recorded no writes.
func TestPostTaskBriefingBoundedWhenDetectStalls(t *testing.T) {
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	saveSessionState("writer", sessionState{WrittenPaths: []string{"a.go"}})
	release := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		http.NotFound(w, r)
	}))
	defer stalled.Close()
	defer close(release)
	late := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if deadline, err := time.Parse(time.RFC3339Nano, fmt.Sprint(req.Arguments["wait_deadline"])); err == nil {
			time.Sleep(time.Until(deadline) + 10*time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"wait_deadline is not in the future"}],"isError":true}`))
	}))
	defer late.Close()

	for name, srv := range map[string]*httptest.Server{"stalled": stalled, "refused late": late} {
		port := portFromURL(t, srv.URL)
		for _, event := range []string{"Stop", "PostToolUse"} {
			for _, session := range []string{"", "writer", "reader"} {
				if name != "stalled" && session != "" {
					continue
				}
				// Stop has nothing to act on either way, so it is silent whatever
				// the session wrote (#2766); only PostToolUse reports, and not to
				// a session that recorded no writes.
				report := event == "PostToolUse" && session != "reader"
				t.Run(name+"/"+event+"/session="+session, func(t *testing.T) {
					briefing := captureBriefingHook(t, event, port, session)
					switch {
					case !report && briefing != "":
						t.Errorf("briefing reported a detect_changes without a result to a %s hook (session %q):\n%q", event, session, briefing)
					case report && !strings.Contains(briefing, "relations: pending"):
						t.Errorf("briefing did not report the busy detect_changes:\n%q", briefing)
					case report && strings.Contains(briefing, "publishing"):
						t.Errorf("briefing claims edits are publishing without an answer:\n%q", briefing)
					}
				})
			}
		}
	}
}

// A detect_changes that answers at its deadline before git listed the files
// (files_pending) names the tree it diffs. Stop stays silent on lagging
// relations (#2766); on PostToolUse, only a session with a write inside that
// tree is told, and one whose writes all lie outside it is not (#1655).
func TestPostTaskBriefingAttributesFilesPendingAnswer(t *testing.T) {
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	root := t.TempDir()
	saveSessionState("outside", sessionState{WrittenPaths: []string{filepath.Join(t.TempDir(), "notes.md")}})
	saveSessionState("inside", sessionState{WrittenPaths: []string{filepath.Join(root, "a.go")}})
	detect, err := json.Marshal(map[string]any{
		"changed_files": []string{}, "changed_symbols": []any{}, "risk": "UNKNOWN", "complete": false,
		"graph_status": "pending", "files_pending": true, "repo_root": root,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"Stop", "PostToolUse"} {
		for session, report := range map[string]bool{"outside": false, "inside": true} {
			t.Run(event+"/"+session, func(t *testing.T) {
				srv := newRecordingFakeServer(map[string]string{"detect_changes": string(detect)})
				defer srv.Close()
				briefing := captureBriefingHook(t, event, portFromURL(t, srv.URL), session)
				if calls := srv.argsFor("detect_changes"); len(calls) != 1 || calls[0]["answer_deadline"] == nil {
					t.Fatalf("detect_changes not asked to answer by a deadline: %v", calls)
				}
				shouldReport := event == "PostToolUse" && report
				switch {
				case !shouldReport && briefing != "":
					t.Errorf("briefing unexpectedly reported for %s/%s:\n%q", event, session, briefing)
				case shouldReport && (!strings.Contains(briefing, "before listing the changed files") || !strings.Contains(briefing, "`a.go`")):
					t.Errorf("briefing did not report the write inside the diffed tree:\n%q", briefing)
				}
			})
		}
	}
}

// contractsCompact builds a realistic `contracts check --compact` payload:
// matched pairs first, orphan counts and rows last.
func contractsCompact(matchedPairs, orphanProviders int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "matched: %d pairs\n", matchedPairs)
	for i := 0; i < matchedPairs; i++ {
		fmt.Fprintf(&b, "  c%d: [a] a.go:%d -> [b] b.go:%d\n", i, i, i)
	}
	fmt.Fprintf(&b, "orphan providers: %d\n", orphanProviders)
	for i := 0; i < orphanProviders; i++ {
		fmt.Fprintf(&b, "  [repo] http::GET::/ghost%d api.go:%d\n", i, i)
	}
	b.WriteString("orphan consumers: 0\n")
	return b.String()
}

// TestPostTaskBriefing_ContractOrphansSurviveManyMatchedPairs is the
// regression test for the truncation bug: the orphan block sits at the END of
// the compact payload, so a leading line cap dropped it entirely once enough
// contracts matched.
func TestPostTaskBriefing_ContractOrphansSurviveManyMatchedPairs(t *testing.T) {
	srv := newFakeServer(map[string]string{
		"detect_changes": `{"changed_files":["a.go"],"changed_symbols":[{"id":"a.go::A","name":"A","kind":"function"}],"risk":"LOW","summary":"1"}`,
		"contracts":      contractsCompact(60, 1),
	})
	defer srv.Close()

	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, portFromURL(t, srv.URL)) })

	if !strings.Contains(out, "API Contract Issues") {
		t.Fatalf("expected the contract section when an orphan exists:\n%s", out)
	}
	if !strings.Contains(out, "/ghost0") {
		t.Errorf("orphan row was truncated away by the matched-pair rows:\n%s", out)
	}
	if strings.Contains(out, "c30:") {
		t.Errorf("matched pairs should not be rendered at all:\n%s", out)
	}
}

// TestPostTaskBriefing_ContractSectionOmittedWhenNoOrphans pins that a clean
// contracts check renders no heading, even though its payload is non-empty.
func TestPostTaskBriefing_ContractSectionOmittedWhenNoOrphans(t *testing.T) {
	srv := newFakeServer(map[string]string{
		"detect_changes": `{"changed_files":["a.go"],"changed_symbols":[{"id":"a.go::A","name":"A","kind":"function"}],"risk":"LOW","summary":"1"}`,
		"contracts":      contractsCompact(60, 0),
	})
	defer srv.Close()

	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, portFromURL(t, srv.URL)) })

	if strings.Contains(out, "API Contract Issues") {
		t.Errorf("contract section should be omitted when both orphan counts are 0:\n%s", out)
	}
}

// TestRenderGuardViolations_SuppressesNoRulesConfigured covers the other clean
// sentinel: guards are configured nowhere, so there is nothing to report.
func TestRenderGuardViolations_SuppressesNoRulesConfigured(t *testing.T) {
	srv := newFakeServer(map[string]string{
		"detect_changes": `{"changed_files":["a.go"],"changed_symbols":[{"id":"a.go::A","name":"A","kind":"function"}],"risk":"LOW","summary":"1"}`,
		"check_guards":   "no guard rules configured\n",
	})
	defer srv.Close()

	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, portFromURL(t, srv.URL)) })

	if strings.Contains(out, "Guard Violations") {
		t.Errorf("guard section should be omitted when no rules are configured:\n%s", out)
	}
}

// TestRenderTestTargets_CapsBytes guards the briefing budget against a tool
// that ignores `compact` and returns one enormous newline-free payload — the
// exact shape that leaked a raw JSON blob into the briefing.
func TestRenderTestTargets_CapsBytes(t *testing.T) {
	blob := `{"test_targets":[` + strings.Repeat(`{"file":"x_test.go","functions":["TestX"]},`, 2000) + `]}`
	if strings.Contains(blob, "\n") {
		t.Fatal("fixture must be a single line to exercise the byte cap")
	}
	srv := newFakeServer(map[string]string{
		"detect_changes":   `{"changed_files":["a.go"],"changed_symbols":[{"id":"a.go::A","name":"A","kind":"function"}],"risk":"LOW","summary":"1"}`,
		"get_test_targets": blob,
	})
	defer srv.Close()

	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runPostTask(data, portFromURL(t, srv.URL)) })

	if len(out) > 6000 {
		t.Errorf("briefing grew to %d bytes; the byte cap did not bind", len(out))
	}
	if !strings.Contains(out, "truncated") {
		t.Errorf("expected a truncation marker in the capped section:\n%s", out)
	}
}

// incidentChangeSet mirrors the reported failure: a session that edited one Go
// file while a sibling session on the same checkout left three release-config
// files dirty.
func incidentChangeSet() string {
	return `{
	"changed_files":["internal/hooks/posttask.go",".goreleaser.yml",".github/workflows/ci.yml",".github/workflows/release.yml"],
	"changed_symbols":[
		{"id":"gortex/internal/hooks/posttask.go::runPostTask","name":"runPostTask","kind":"function","file_path":"gortex/internal/hooks/posttask.go"},
		{"id":"gortex/.goreleaser.yml::builds","name":"builds","kind":"config","file_path":"gortex/.goreleaser.yml"},
		{"id":"gortex/.github/workflows/ci.yml::jobs","name":"jobs","kind":"config","file_path":"gortex/.github/workflows/ci.yml"},
		{"id":"gortex/.github/workflows/release.yml::jobs","name":"jobs","kind":"config","file_path":"gortex/.github/workflows/release.yml"}
	],
	"risk":"HIGH","summary":"4 symbols touched",
	"scope":"all","repo":"gortex","repo_root":"` + jsonPathFixture(repoFixtureRoot) + `"
}`
}

// TestRunPostTask_AttributesOnlyThisSessionsEdits is the regression test for
// the reported bug: session A's Stop hook reported session B's in-flight edits
// and told A to run tests for files it never touched.
func TestRunPostTask_AttributesOnlyThisSessionsEdits(t *testing.T) {
	withSessionDir(t)
	withTrackedRepos(t, daemon.TrackedRepoStatus{Prefix: "gortex", Path: repoFixtureRoot})
	saveSessionState("sess-a", sessionState{
		WrittenPaths: []string{filepath.Join(repoFixtureRoot, "internal", "hooks", "posttask.go")},
	})

	srv := newRecordingFakeServer(map[string]string{
		"detect_changes":        incidentChangeSet(),
		"get_test_targets":      "internal/hooks/posttask_test.go TestRunPostTask\nrun: go test ./internal/hooks/\n",
		"explain_change_impact": `{"risk":"LOW","summary":"1 symbol","total_affected":2}`,
	})
	defer srv.Close()

	data := mustJSON(t, map[string]any{"hook_event_name": "Stop", "stop_hook_active": false, "session_id": "sess-a", "cwd": repoFixtureRoot})
	out := captureStdout(t, func() { runPostTask(data, portFromURL(t, srv.URL)) })
	if out == "" {
		t.Fatal("expected a briefing for the session's own edit")
	}

	// The session's own work is reported...
	for _, want := range []string{
		"Post-Task Diagnostics",
		"Your edits this session:** 1 symbol(s) across 1 file(s)",
		"internal/hooks/posttask_test.go",
		"risk `LOW`", // the owned risk, NOT the tree-wide HIGH
	} {
		if !strings.Contains(out, want) {
			t.Errorf("briefing missing %q\n---\n%s", want, out)
		}
	}
	// ...the sibling's files appear only as unattributed, never as work to do...
	if !strings.Contains(out, "Also dirty, not attributed to this session") {
		t.Errorf("sibling files were not disclosed as unattributed\n---\n%s", out)
	}
	// ...and the tree-wide risk must not leak in as if it were the session's.
	if strings.Contains(out, "risk `HIGH`") {
		t.Errorf("reported another session's risk tier\n---\n%s", out)
	}

	// Downstream diagnostics must be scoped to the owned symbol only. This is
	// the concrete harm in the report: tests requested for someone else's files.
	testCalls := srv.argsFor("get_test_targets")
	if len(testCalls) != 1 {
		t.Fatalf("expected 1 get_test_targets call, got %d", len(testCalls))
	}
	gotIDs, _ := testCalls[0]["ids"].(string)
	if gotIDs != "gortex/internal/hooks/posttask.go::runPostTask" {
		t.Errorf("get_test_targets ids = %q; must carry only the session's own symbol", gotIDs)
	}
	for _, banned := range []string{"goreleaser", "ci.yml", "release.yml"} {
		if strings.Contains(gotIDs, banned) {
			t.Errorf("ids leaked another session's symbol %q: %s", banned, gotIDs)
		}
	}
}

// TestRunPostTask_SessionOwnsNothing_Silent is the exact scenario from the
// report: the session touched nothing in the repo while a sibling edited it.
// Stop fires every turn, so this must be silent rather than a repeated notice.
func TestRunPostTask_SessionOwnsNothing_Silent(t *testing.T) {
	withSessionDir(t)
	withTrackedRepos(t, daemon.TrackedRepoStatus{Prefix: "gortex", Path: repoFixtureRoot})
	// The session wrote only outside the repo — scratchpad and memory files.
	saveSessionState("sess-a", sessionState{
		WrittenPaths: []string{fixtureAbs("/tmp/scratch/report.html"), fixtureAbs("/Users/dev/.claude/memory/MEMORY.md")},
	})

	srv := newRecordingFakeServer(map[string]string{
		"detect_changes":   incidentChangeSet(),
		"get_test_targets": "should-never-be-called\n",
	})
	defer srv.Close()

	data := mustJSON(t, map[string]any{"hook_event_name": "Stop", "stop_hook_active": false, "session_id": "sess-a", "cwd": repoFixtureRoot})
	out := captureStdout(t, func() { runPostTask(data, portFromURL(t, srv.URL)) })

	if out != "" {
		t.Errorf("expected silence when the session owns none of the diff, got:\n%s", out)
	}
	if n := srv.callCount("get_test_targets"); n != 0 {
		t.Errorf("asked for test targets %d times for work this session did not do", n)
	}
}

// TestRunPostTask_OwnsAll_SkipsImpactCall keeps the single-session case free of
// an extra round-trip: when the session owns the whole diff, detect_changes'
// own risk already describes it.
func TestRunPostTask_OwnsAll_SkipsImpactCall(t *testing.T) {
	withSessionDir(t)
	withTrackedRepos(t, daemon.TrackedRepoStatus{Prefix: "gortex", Path: repoFixtureRoot})
	saveSessionState("sess-a", sessionState{WrittenPaths: []string{filepath.Join(repoFixtureRoot, "internal", "foo.go")}})

	srv := newRecordingFakeServer(map[string]string{
		"detect_changes": `{
			"changed_files":["internal/foo.go"],
			"changed_symbols":[{"id":"gortex/internal/foo.go::Foo","name":"Foo","kind":"function","file_path":"gortex/internal/foo.go"}],
			"risk":"MEDIUM","summary":"1","scope":"all","repo":"gortex","repo_root":"` + jsonPathFixture(repoFixtureRoot) + `"
		}`,
		"get_test_targets": "internal/foo_test.go TestFoo\n",
	})
	defer srv.Close()

	data := mustJSON(t, map[string]any{"hook_event_name": "Stop", "stop_hook_active": false, "session_id": "sess-a", "cwd": repoFixtureRoot})
	out := captureStdout(t, func() { runPostTask(data, portFromURL(t, srv.URL)) })

	if n := srv.callCount("explain_change_impact"); n != 0 {
		t.Errorf("recomputed risk %d times when the session owns the whole diff", n)
	}
	if !strings.Contains(out, "risk `MEDIUM`") {
		t.Errorf("expected detect_changes' own risk to be reused:\n%s", out)
	}
	if strings.Contains(out, "Also dirty") {
		t.Errorf("nothing should be unattributed here:\n%s", out)
	}
}

func claimCheckTestInput(t *testing.T, message string) PostTaskInput {
	t.Helper()
	primary := []string{"repo/a.go::Writer.write", "repo/b.go::Reader.read", "repo/c.go::Store.load", "repo/d.go::Cache.get", "repo/e.go::Index.find"}
	evidence := append(append([]string(nil), primary...), "repo/f.go::Helper.close")
	return claimCheckTestInputWithEvidence(t, message, primary, evidence)
}

func claimCheckTestInputWithEvidence(t *testing.T, message string, primary, evidence []string) PostTaskInput {
	t.Helper()
	configureLocalizationTerminalTestHome(t)
	identity := beginTestLocalizationTurn(t, t.Name(), "prompt", t.TempDir())
	if !markLocalizationTerminalReceipt(identity, localizationauth.Receipt{
		FinalResponse: "answer", PrimaryIDs: primary, EvidenceIDs: evidence,
		ContractVersion: localizationTerminalContractV2, Enforceable: true,
	}) {
		t.Fatal("terminal marker was not written")
	}
	return PostTaskInput{
		HookEventName: "Stop", SessionID: identity.SessionID, PromptID: identity.PromptID,
		AgentID: identity.AgentID, CWD: identity.CWD, LastAssistantMessage: message,
	}
}

func TestLocalizationClaimCheckAcceptsAuthenticatedClaim(t *testing.T) {
	input := claimCheckTestInput(t, "SYMBOLS:\n- write")
	if got := localizationClaimCheck(input); got != "" {
		t.Fatalf("matching evidence was challenged: %q", got)
	}
	input.LastAssistantMessage = "The implementation is in repo/a.go."
	if got := localizationClaimCheck(input); got != "" {
		t.Fatalf("a file path in prose was treated as a symbol claim: %q", got)
	}
}

func TestLocalizationClaimCheckNormalizesCommonMethodNotation(t *testing.T) {
	input := claimCheckTestInput(t, "SYMBOLS:\n- Writer.write()")
	if got := localizationClaimCheck(input); got != "" {
		t.Fatalf("qualified method call was challenged: %q", got)
	}
	input.LastAssistantMessage = "SYMBOLS:\n- (*Writer).write"
	if got := localizationClaimCheck(input); got != "" {
		t.Fatalf("pointer-receiver method was challenged: %q", got)
	}
}

func TestLocalizationClaimCheckRequiresEveryMaterialClaim(t *testing.T) {
	input := claimCheckTestInput(t, "SYMBOLS:\n- Writer.write\n- Fabricated.flush")
	if got := localizationClaimCheck(input); got == "" {
		t.Fatal("a fabricated claim beside an authenticated claim was not challenged")
	}
}

func TestLocalizationClaimCheckAcceptsExplicitNoneFitsOnly(t *testing.T) {
	input := claimCheckTestInput(t, "SYMBOLS:\n- none fits")
	if got := localizationClaimCheck(input); got != "" {
		t.Fatalf("explicit none-fits response was challenged: %q", got)
	}
	input.LastAssistantMessage = "SYMBOLS:\n- none fits\n- flush"
	if got := localizationClaimCheck(input); got == "" {
		t.Fatal("an unsupported claim hidden beside none-fits was not challenged")
	}
}

func TestLocalizationClaimCheckChallengesWrongBareSymbolWithinBound(t *testing.T) {
	input := claimCheckTestInput(t, "SYMBOLS:\n- flush")
	got := localizationClaimCheck(input)
	if got == "" {
		t.Fatal("wrong structured bare symbol was not challenged")
	}
	if len(got) > localizationClaimCheckMaxChars {
		t.Fatalf("claim check is %d chars, max %d", len(got), localizationClaimCheckMaxChars)
	}
	for _, want := range []string{"repo/a.go::Writer.write", "repo/e.go::Index.find", "explicitly confirm", "Do not retrieve"} {
		if !strings.Contains(got, want) {
			t.Errorf("claim check missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "repo/f.go::Helper.close") {
		t.Fatalf("claim check exposed non-PRIMARY evidence: %s", got)
	}
}

func TestLocalizationClaimCheckFailsOpenWithoutMessageAuthorityOrOnRetry(t *testing.T) {
	input := claimCheckTestInput(t, "SYMBOLS:\n- wrong")
	input.StopHookActive = true
	if got := localizationClaimCheck(input); got != "" {
		t.Fatalf("retry was challenged twice: %q", got)
	}
	input.StopHookActive = false
	input.LastAssistantMessage = ""
	if got := localizationClaimCheck(input); got != "" {
		t.Fatalf("missing final message did not fail open: %q", got)
	}
	input.LastAssistantMessage = "SYMBOLS:\n- wrong"
	input.SessionID = "unsupported-host-without-authority"
	if got := localizationClaimCheck(input); got != "" {
		t.Fatalf("missing terminal authority did not fail open: %q", got)
	}
}

func TestRunPostTaskClaimCheckBlocksOnceWithoutDaemonRetrieval(t *testing.T) {
	input := claimCheckTestInput(t, "SYMBOLS:\n- flush")
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() { runPostTask(data, 0) })
	var payload HookOutput
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("decode claim-check output %q: %v", out, err)
	}
	if payload.Decision != "block" || !strings.Contains(payload.Reason, "claim_check") {
		t.Fatalf("Stop was not blocked with a claim check: %#v", payload)
	}
	input.StopHookActive = true
	data, _ = json.Marshal(input)
	if retry := captureStdout(t, func() { runPostTask(data, 0) }); retry != "" {
		t.Fatalf("second Stop response was not accepted: %q", retry)
	}
}

func TestDispatch_RoutesStop(t *testing.T) {
	srv := newFakeServer(map[string]string{
		"detect_changes": `{"changed_files":["a.go"],"changed_symbols":[{"id":"a.go::A","name":"A","kind":"function"}],"risk":"LOW","summary":"1"}`,
	})
	defer srv.Close()
	port := portFromURL(t, srv.URL)

	data := []byte(`{"hook_event_name":"Stop","stop_hook_active":false}`)
	out := captureStdout(t, func() { runFromBytes(t, data, port) })
	if !strings.Contains(out, "Working-Tree Diagnostics") {
		t.Errorf("Run did not route to PostTask handler:\n%s", out)
	}
}

// runFromBytes feeds raw bytes into Run() by temporarily swapping stdin.
func runFromBytes(t *testing.T, data []byte, port int) {
	t.Helper()
	withStdin(t, data, func() { Run(port, ModeDeny) })
}

// The briefing's answer_deadline must fall after its wait_deadline, so a
// labelled partial still beats files_pending, and before the round-trip
// budget, so the early answer arrives before the hook gives up.
func TestDetectChangesDeadlineOrdering(t *testing.T) {
	if detectChangesWait >= detectChangesAnswerBy || detectChangesAnswerBy >= detectChangesBudget {
		t.Fatalf("want wait %v < answer_by %v < budget %v", detectChangesWait, detectChangesAnswerBy, detectChangesBudget)
	}
}

// sessionOrphanFixture is a session that edited api.go, beside orphans in
// files it did not touch.
func sessionOrphanFixture(t *testing.T, session string) int {
	t.Helper()
	withSessionDir(t)
	saveSessionState(session, sessionState{
		WrittenPaths: []string{filepath.Join(repoFixtureRoot, "internal", "api.go")},
	})
	changes := mustJSON(t, map[string]any{
		"changed_files":   []string{"internal/api.go", "internal/sibling.go"},
		"changed_symbols": []map[string]string{{"id": "gortex/internal/api.go::Serve", "name": "Serve", "kind": "function"}},
		"risk":            "LOW", "repo": "gortex", "repo_root": repoFixtureRoot,
	})
	srv := newFakeServer(map[string]string{
		"detect_changes": string(changes),
		"contracts": "matched: 0 pairs\norphan providers: 4\n" +
			"  [gortex] http::GET::/api/mine gortex/internal/api.go:12\n" +
			"  [gortex] http::GET::/api/sibling gortex/internal/sibling.go:3\n" +
			"  [gortex] http::GET::/api/nested gortex/cmd/internal/api.go:7\n" +
			"  [other] http::GET::/api/other other/internal/api.go:12\n" +
			"orphan consumers: 1\n" +
			"  [gortex] env::UNRELATED gortex/config.go:9\n",
	})
	t.Cleanup(srv.Close)
	return portFromURL(t, srv.URL)
}

func requireOnlySessionOrphans(t *testing.T, briefing string) {
	t.Helper()
	if !strings.Contains(briefing, "orphan providers: 1\n") || !strings.Contains(briefing, "/api/mine") {
		t.Errorf("the orphan in the session's own file must be reported:\n%s", briefing)
	}
	for _, foreign := range []string{"/api/sibling", "/api/nested", "/api/other", "env::UNRELATED", "orphan consumers"} {
		if strings.Contains(briefing, foreign) {
			t.Errorf("%q is outside the session's files:\n%s", foreign, briefing)
		}
	}
}

func TestPostTaskBriefing_ContractOrphansScopedToSessionFiles(t *testing.T) {
	port := sessionOrphanFixture(t, "orphans-a")
	report := buildPostTaskReport(port, sessionScope{SessionID: "orphans-a", CWD: repoFixtureRoot})
	requireOnlySessionOrphans(t, report.Contracts)
}

func TestMutationBriefing_ContractOrphansScopedToSessionFiles(t *testing.T) {
	port := sessionOrphanFixture(t, "orphans-b")
	requireOnlySessionOrphans(t, buildMutationBriefing(port, sessionScope{SessionID: "orphans-b", CWD: repoFixtureRoot}))
}

func TestPostTaskBriefing_ContractSectionOmittedWhenSessionFilesHaveNoOrphans(t *testing.T) {
	port := sessionOrphanFixture(t, "orphans-c")
	attr := attribution{Attributed: true, OwnedFiles: []string{"internal/untouched.go"}}
	if got := renderContractMismatches(port, attr, "gortex"); got != "" {
		t.Errorf("expected no contract section, got:\n%s", got)
	}
}

// A session can edit files in a second tracked repo, which detect_changes does
// not diff. Orphans in those files are the session's too.
func TestPostTaskBriefing_ContractOrphansInSecondRepo(t *testing.T) {
	otherFile := filepath.Join(otherFixtureRoot, "internal", "api.go")
	for _, tc := range []struct {
		name, written string
		want          bool
	}{
		{"absolute path", otherFile, true},
		{"symbol id", "other/internal/api.go::Serve", true},
		{"repo-prefixed path", "other/internal/api.go", true},
		{"another file", filepath.Join(otherFixtureRoot, "internal", "clean.go"), false},
		{"same path in an untracked repo", filepath.Join(untrackedFixtureRoot, "internal", "api.go"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := sessionOrphanFixture(t, "orphans-d")
			withTrackedRepos(t,
				daemon.TrackedRepoStatus{Path: repoFixtureRoot, Prefix: "gortex"},
				daemon.TrackedRepoStatus{Path: otherFixtureRoot, Prefix: "other"})
			saveSessionState("orphans-d", sessionState{
				WrittenPaths: []string{filepath.Join(repoFixtureRoot, "internal", "api.go"), tc.written},
			})
			got := buildPostTaskReport(port, sessionScope{SessionID: "orphans-d", CWD: repoFixtureRoot}).Contracts
			if !strings.Contains(got, "/api/mine") {
				t.Errorf("the orphan in the diffed repo must still be reported:\n%s", got)
			}
			if strings.Contains(got, "/api/other") != tc.want {
				t.Errorf("orphan in the second repo reported: %v, want %v\n%s", !tc.want, tc.want, got)
			}
			if strings.Contains(got, "/api/sibling") || strings.Contains(got, "env::UNRELATED") {
				t.Errorf("orphans outside the session's files must stay out:\n%s", got)
			}
		})
	}
}
