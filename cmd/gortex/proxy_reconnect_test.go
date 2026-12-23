package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/daemon"
)

// A reconnect re-sends an in-flight call only when running it twice is
// harmless. The daemon's effect registry is the authority for that, so no
// tool it classifies as effectful may be replayed. analyze needs its own
// check: the registry exempts the legacy tool by name although some of its
// kinds run durable graph enrichers.
func TestReplayableToolsAreReadOnlyInEffectRegistry(t *testing.T) {
	call := func(name string) []byte {
		return []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":` + strconv.Quote(name) + `}}`)
	}
	for _, name := range daemon.SortedEffectfulTools() {
		if retryableProxyRequest(call(name)) {
			t.Errorf("tool %q has effects %08b in the daemon registry but is replayed after a reconnect", name, daemon.EffectOf(name))
		}
	}
	if retryableProxyRequest(call("analyze")) {
		t.Error("analyze is replayed after a reconnect, but its legacy form runs durable graph enrichers")
	}
	for name := range proxyReplayableTools {
		if effect := daemon.EffectOf(name); effect != daemon.EffectNone {
			t.Errorf("replayable tool %q has effects %08b in the daemon registry", name, effect)
		}
		if !retryableProxyRequest(call(name)) {
			t.Errorf("tool %q is listed as replayable but a call to it is not replayed", name)
		}
	}
}

const testInitializeFrame = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"reconnect-test","version":"1"}}}`

// A daemon restart is reported to the host as soon as the proxy has restored
// the session on the new instance, without waiting for the host's next call,
// and that next read then succeeds.
func TestRelayReconnectsInBackgroundAndNotifiesBeforeNextCall(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
	queue := &testDialQueue{}
	relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

	relay.send(t, testInitializeFrame)
	daemonA.reply(t, daemonA.next(t), `{"protocolVersion":"2025-06-18"}`)
	requireTestResult(t, relay.next(t), "1")
	relay.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if got := daemonA.next(t); !jsonFrameMethod(got, "notifications/initialized") {
		t.Fatalf("initialized was not forwarded: %s", got)
	}

	queue.push(restarted)
	lostAt := time.Now()
	daemonA.stop()

	// The new instance gets the host's protocol state before anything else.
	restore := daemonB.next(t)
	if !jsonFrameMethod(restore, "initialize") || testFrameHasID(restore, "1") {
		t.Fatalf("first frame on the new instance = %s, want initialize under a restore id", restore)
	}
	daemonB.reply(t, restore, `{"protocolVersion":"2025-06-18"}`)
	if got := daemonB.next(t); !jsonFrameMethod(got, "notifications/initialized") {
		t.Fatalf("second restore frame = %s, want notifications/initialized", got)
	}

	// The host hears about the restart without sending anything.
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/message") || !bytes.Contains(got, []byte("gortex_session_reset")) {
		t.Fatalf("first host frame after the restart = %s, want the reset message", got)
	}
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/tools/list_changed") {
		t.Fatalf("second host frame after the restart = %s, want tools/list_changed", got)
	}
	t.Logf("restart reported %s after the connection dropped", time.Since(lostAt))

	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
	request := daemonB.next(t)
	if !testFrameHasID(request, "2") {
		t.Fatalf("next read was not forwarded to the new instance: %s", request)
	}
	daemonB.reply(t, request, `{"content":[]}`)
	requireTestResult(t, relay.next(t), "2")
}

// While no daemon is connected a call is answered at once. The 100 ms budget
// is checked structurally: the reply must arrive while the only dial attempt
// is still blocked, so it cannot depend on dialing. Two seconds is only a
// backstop.
func TestRelayDisconnectedCallAnswersWithin100ms(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	entered := make(chan struct{})
	var enterOnce sync.Once
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var dialReturned atomic.Bool
	dial := func(daemon.Handshake) (*daemon.Client, error) {
		enterOnce.Do(func() { close(entered) })
		<-release
		dialReturned.Store(true)
		return nil, daemon.ErrDaemonUnavailable
	}
	relay := startTestRelay(t, initial, dial, testProxyTimings())

	daemonA.stop()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the dialer never started a dial attempt")
	}

	relay.send(t, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"search","arguments":{"operation":"symbols","query":"x"}}}`)
	data := requireTestError(t, relay.next(t), "7", proxyDaemonUnavailableCode)
	if dialReturned.Load() {
		t.Fatal("the reply came after the dial attempt returned; it must not wait for dialing")
	}
	if data["retryable"] != true || data["delivery_unknown"] != false {
		t.Fatalf("delivery flags = %v, want retryable and delivered-not", data)
	}
	// The daemon closed the connection and no dial has failed since: it
	// stopped, it is not unreachable.
	if state, _ := data["daemon_state"].(string); state != "stopped" {
		t.Fatalf("daemon_state = %q in %v, want stopped", state, data)
	}
}

// Guard: a mutation in flight when the daemon drops is answered once as
// delivery-unknown and never re-sent, even though the proxy reconnects.
func TestRelayInFlightMutationSentExactlyOnce(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, testDaemonInstance)
	// Same instance: the session survives, so nothing is restored and the
	// first frame on the new connection is whatever the relay sends first.
	restarted, daemonB := newTestProxyDaemon(t, testDaemonInstance)
	queue := &testDialQueue{}
	relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

	relay.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"edit","arguments":{"operation":"file"}}}`)
	if got := daemonA.next(t); !testFrameHasID(got, "1") {
		t.Fatalf("mutation was not forwarded: %s", got)
	}
	queue.push(restarted)
	daemonA.stop()

	data := requireTestError(t, relay.next(t), "1", proxyDaemonUnavailableCode)
	if data["retryable"] != false || data["delivery_unknown"] != true {
		t.Fatalf("delivery flags = %v, want not retryable and delivery unknown", data)
	}
	waitForLockedBuffer(t, relay.stderr, "reconnected to daemon")

	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read"}}`)
	if got := daemonB.next(t); !testFrameHasID(got, "2") {
		t.Fatalf("first frame on the new connection = %s, want the next request; the mutation must not be re-sent", got)
	}
}

func TestProxyReconnectBackoffSchedule(t *testing.T) {
	timings := defaultProxyTimings()
	if timings.backoffMin != proxyBackoffMin || timings.backoffMax != proxyBackoffMax {
		t.Fatalf("default backoff = %s..%s, want %s..%s", timings.backoffMin, timings.backoffMax, proxyBackoffMin, proxyBackoffMax)
	}
	want := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, time.Second, time.Second}
	var delay time.Duration
	for i, expected := range want {
		delay = nextProxyBackoff(delay, timings)
		if delay != expected {
			t.Fatalf("delay %d = %s, want %s", i, delay, expected)
		}
	}
}

// Planning mode is a no-writes guarantee held by the daemon session. A new
// daemon instance gets the host's last planning toggle replayed before any
// host frame, and the restart note says it was restored.
func TestRelayResetRestoresPlanningMode(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
	queue := &testDialQueue{}
	relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

	relay.send(t, testInitializeFrame)
	daemonA.reply(t, daemonA.next(t), `{"protocolVersion":"2025-06-18"}`)
	requireTestResult(t, relay.next(t), "1")
	relay.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	daemonA.next(t)
	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"session","arguments":{"operation":"planning_mode","mode":"planning"}}}`)
	daemonA.reply(t, daemonA.next(t), `{"content":[{"type":"text","text":"planning"}]}`)
	requireTestResult(t, relay.next(t), "2")

	queue.push(restarted)
	daemonA.stop()

	restore := daemonB.next(t)
	daemonB.reply(t, restore, `{"protocolVersion":"2025-06-18"}`)
	if got := daemonB.next(t); !jsonFrameMethod(got, "notifications/initialized") {
		t.Fatalf("second restore frame = %s, want notifications/initialized", got)
	}
	planning := daemonB.next(t)
	if replayed, ok := pendingRequest(planning); !ok || replayed.tool != "session" || !replayed.planningToggle || testFrameHasID(planning, "2") {
		t.Fatalf("third restore frame = %s, want the planning toggle under a restore id", planning)
	}
	if !bytes.Contains(planning, []byte(`"mode":"planning"`)) {
		t.Fatalf("replayed toggle lost its mode: %s", planning)
	}
	daemonB.reply(t, planning, `{"content":[]}`)

	if got := relay.next(t); !jsonFrameMethod(got, "notifications/message") {
		t.Fatalf("expected the reset message, got %s", got)
	}
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/tools/list_changed") {
		t.Fatalf("expected tools/list_changed, got %s", got)
	}

	// Planning mode was restored and nothing else was lost, so the first
	// write is forwarded; the new daemon's planning gate decides it.
	relay.send(t, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"edit","arguments":{"operation":"file"}}}`)
	request := daemonB.next(t)
	if !testFrameHasID(request, "3") {
		t.Fatalf("write was not forwarded: %s", request)
	}
	daemonB.reply(t, request, `{"content":[]}`)
	response := relay.next(t)
	requireTestResult(t, response, "3")
	texts := testResultTexts(t, response)
	if len(texts) == 0 || !strings.Contains(texts[len(texts)-1], "restored: planning mode") {
		t.Fatalf("restart note = %q, want it to say planning mode was restored", texts)
	}
}

// Session state the proxy cannot restore (here an overlay) is lost with the
// old daemon. The first write after the restart is refused once with -32097
// naming what was lost; reads are forwarded, and so is the write's retry.
func TestRelayResetFencesFirstMutationAfterUnrestorableState(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
	queue := &testDialQueue{}
	relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

	// Facade calls are classified by the operation they run: a
	// subscription and an edit leave nothing a restart loses; an overlay
	// push and a change record do, and are named as overlay_push and
	// change_session.
	for i, call := range []string{
		`{"name":"session","arguments":{"operation":"subscribe","channel":"daemon_health"}}`,
		`{"name":"edit","arguments":{"operation":"file"}}`,
		`{"name":"overlay","arguments":{"operation":"push"}}`,
		`{"name":"session","arguments":{"operation":"change","arguments":{"action":"begin","intent":"x"}}}`,
	} {
		id := strconv.Itoa(i + 1)
		relay.send(t, `{"jsonrpc":"2.0","id":`+id+`,"method":"tools/call","params":`+call+`}`)
		daemonA.reply(t, daemonA.next(t), `{"content":[]}`)
		requireTestResult(t, relay.next(t), id)
	}

	queue.push(restarted)
	daemonA.stop()
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/message") {
		t.Fatalf("expected the reset message, got %s", got)
	}
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/tools/list_changed") {
		t.Fatalf("expected tools/list_changed, got %s", got)
	}

	const edit = `{"jsonrpc":"2.0","id":%s,"method":"tools/call","params":{"name":"edit","arguments":{"operation":"file"}}}`
	relay.send(t, strings.Replace(edit, "%s", "7", 1))
	data := requireTestError(t, relay.next(t), "7", proxySessionResetCode)
	if data["session_reset"] != true || data["retryable"] != true {
		t.Fatalf("fence data = %v, want session_reset and retryable", data)
	}
	if lost, _ := data["lost"].([]any); len(lost) != 2 || lost[0] != "change_session" || lost[1] != "overlay_push" {
		t.Fatalf("fence lost = %v, want [change_session overlay_push]", data["lost"])
	}
	daemonB.expectNothing(t, 50*time.Millisecond)

	relay.send(t, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
	read := daemonB.next(t)
	if !testFrameHasID(read, "5") {
		t.Fatalf("read after the fence was not forwarded: %s", read)
	}
	daemonB.reply(t, read, `{"content":[]}`)
	requireTestResult(t, relay.next(t), "5")

	relay.send(t, strings.Replace(edit, "%s", "6", 1))
	retry := daemonB.next(t)
	if !testFrameHasID(retry, "6") {
		t.Fatalf("write retry was not forwarded: %s", retry)
	}
	daemonB.reply(t, retry, `{"content":[]}`)
	requireTestResult(t, relay.next(t), "6")
}

// The first tools/call result after a restart carries a note the model can
// see; later results do not.
func TestRelayResetNoteInFirstResult(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
	queue := &testDialQueue{}
	relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

	queue.push(restarted)
	daemonA.stop()
	relay.next(t) // reset message
	relay.next(t) // tools/list_changed

	for i, wantNote := range []bool{true, false} {
		id := strconv.Itoa(i + 1)
		relay.send(t, `{"jsonrpc":"2.0","id":`+id+`,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
		daemonB.reply(t, daemonB.next(t), `{"content":[{"type":"text","text":"body"}]}`)
		response := relay.next(t)
		requireTestResult(t, response, id)
		texts := testResultTexts(t, response)
		gotNote := len(texts) == 2 && strings.HasPrefix(texts[1], "Gortex daemon restarted")
		if gotNote != wantNote || len(texts) == 0 || texts[0] != "body" {
			t.Fatalf("call %s content = %q, want note=%v after the original item", id, texts, wantNote)
		}
	}
}

// Every host id gets exactly one reply: a late reply from a connection the
// proxy already replaced is dropped, even when the proxy answered that id
// itself.
func TestRelayEachHostIDGetsExactlyOneReply(t *testing.T) {
	proxyConn, daemonConn := net.Pipe()
	t.Cleanup(func() {
		_ = daemonConn.Close()
		_ = proxyConn.Close()
	})
	conn := &staleReplyConn{Conn: proxyConn}
	initial := &daemon.Client{Conn: conn, Ack: daemon.HandshakeAck{SessionID: testLogicalSessionID, DaemonInstance: "daemon-a"}}
	daemonA := &testProxyDaemon{conn: daemonConn, frames: testFrameChannel(daemonConn)}
	restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
	queue := &testDialQueue{}
	relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

	relay.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
	read := daemonA.next(t)
	// The connection fails on the next write; the read stays parked.
	conn.failWrites.Store(true)
	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"edit"}}`)
	requireTestError(t, relay.next(t), "2", proxyDaemonUnavailableCode)

	queue.push(restarted)
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/message") {
		t.Fatalf("expected the reset message, got %s", got)
	}
	relay.next(t) // tools/list_changed
	requireTestError(t, relay.next(t), "1", proxySessionResetCode)

	// The old daemon answers the read late, on the replaced connection.
	daemonA.reply(t, read, `{"content":[]}`)

	relay.send(t, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
	daemonB.reply(t, daemonB.next(t), `{"content":[]}`)
	_, skipped := waitForTestFrame(t, relay.stdout, func(frame []byte) bool { return testFrameHasID(frame, "3") })
	for _, frame := range skipped {
		if testFrameHasID(frame, "1") {
			t.Fatalf("host received a second reply for id 1: %s", frame)
		}
	}
	select {
	case frame := <-relay.stdout:
		t.Fatalf("unexpected host frame: %s", frame)
	case <-time.After(50 * time.Millisecond):
	}
}

// A daemon that stops reading cannot stall the host: the write times out,
// counts as a lost connection, and later requests are still served.
func TestRelayHungDaemonWriteDoesNotBlockStdin(t *testing.T) {
	proxyConn, daemonConn := net.Pipe() // nothing ever reads daemonConn
	t.Cleanup(func() {
		_ = daemonConn.Close()
		_ = proxyConn.Close()
	})
	initial := &daemon.Client{Conn: proxyConn, Ack: daemon.HandshakeAck{SessionID: testLogicalSessionID, DaemonInstance: "daemon-a"}}
	queue := &testDialQueue{}
	timings := testProxyTimings()
	timings.writeDeadline = 50 * time.Millisecond
	relay := startTestRelay(t, initial, queue.dial, timings)

	relay.send(t, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"edit"}}`)
	data := requireTestError(t, relay.next(t), "9", proxyDaemonUnavailableCode)
	if data["retryable"] != true || data["delivery_unknown"] != false {
		t.Fatalf("delivery flags = %v, want retryable: no byte reached the daemon", data)
	}
	relay.send(t, `{"jsonrpc":"2.0","id":10,"method":"ping"}`)
	requireTestResult(t, relay.next(t), "10")
}

// A host that opened the session with server/discover (MCP 2026-07-28) gets
// only notifications its subscriptions/listen opted in to; with none open, a
// restart sends it nothing unsolicited.
func TestRelayModernSessionGetsNoUnsolicitedNotifications(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
	queue := &testDialQueue{}
	relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

	relay.send(t, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{}}`)
	daemonA.reply(t, daemonA.next(t), `{"supportedVersions":["2026-07-28"]}`)
	requireTestResult(t, relay.next(t), "1")

	queue.push(restarted)
	daemonA.stop()
	restore := daemonB.next(t)
	if !jsonFrameMethod(restore, "server/discover") || testFrameHasID(restore, "1") {
		t.Fatalf("restore frame = %s, want server/discover under a restore id", restore)
	}
	// A broadcast during the restore, before the daemon knows the session
	// is on 2026-07-28, carries no subscription id and must not reach the
	// host.
	daemonB.send(t, `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`)
	daemonB.reply(t, restore, `{"supportedVersions":["2026-07-28"]}`)
	waitForLockedBuffer(t, relay.stderr, "reconnected to daemon")

	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
	request := daemonB.next(t)
	if !testFrameHasID(request, "2") {
		t.Fatalf("frame after the restore = %s, want the host's read (no initialized for a discover session)", request)
	}
	daemonB.reply(t, request, `{"content":[]}`)
	if got := relay.next(t); !testFrameHasID(got, "2") {
		t.Fatalf("host received %s before its reply; a 2026-07-28 session must get no unsolicited notifications", got)
	}
}

// A daemon that speaks an incompatible protocol after a restart is not an
// outage: waiting does not fix it. Requests get the non-retryable -32098 with
// the action that does, decided by the protocol number first, and the proxy
// stays up.
func TestRelayMismatchOnReconnectAnswersRestartHost(t *testing.T) {
	for _, tc := range []struct {
		name           string
		daemonProtocol int
		daemonVersion  string
		wantAction     string
	}{
		// A newer protocol wins over an older release number.
		{name: "newer protocol", daemonProtocol: daemon.ProtocolVersion + 1, daemonVersion: "v0.0.1", wantAction: "restart_mcp_host"},
		// An older protocol wins over a newer release number.
		{name: "older protocol", daemonProtocol: daemon.ProtocolVersion - 1, daemonVersion: "v99.0.0", wantAction: "restart_daemon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial, daemonA := newTestProxyDaemon(t, "daemon-a")
			mismatch := &daemon.ProtocolMismatchError{
				DaemonVersion:       tc.daemonVersion,
				DaemonProtocol:      tc.daemonProtocol,
				DaemonProtocolKnown: true,
				ClientProtocol:      daemon.ProtocolVersion,
				Message:             "protocol mismatch",
			}
			var dials atomic.Int32
			dial := func(daemon.Handshake) (*daemon.Client, error) {
				dials.Add(1)
				return nil, mismatch
			}
			relay := startTestRelay(t, initial, dial, testProxyTimings())

			relay.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
			daemonA.next(t)
			daemonA.stop()
			// The parked read is answered as soon as the mismatch is known.
			parked := requireTestError(t, relay.next(t), "1", proxyDaemonUnavailableCode)
			if parked["cause"] != "version_mismatch" || parked["delivery_unknown"] != true {
				t.Fatalf("parked read answer = %v, want version_mismatch with delivery unknown", parked)
			}

			relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search"}}`)
			data := requireTestError(t, relay.next(t), "2", proxyDaemonUnavailableCode)
			want := map[string]any{
				"retryable":        false,
				"delivery_unknown": false,
				"cause":            "version_mismatch",
				"daemon_state":     "incompatible",
				"required_action":  tc.wantAction,
				"daemon_version":   tc.daemonVersion,
				"daemon_protocol":  float64(tc.daemonProtocol),
				"proxy_protocol":   float64(daemon.ProtocolVersion),
			}
			for key, value := range want {
				if data[key] != value {
					t.Errorf("data[%q] = %v, want %v (data %v)", key, data[key], value, data)
				}
			}
			if version, _ := data["proxy_version"].(string); version == "" {
				t.Errorf("missing proxy_version in %v", data)
			}

			// The dialer keeps re-checking, but the entry is reported once,
			// and the proxy keeps serving the host.
			waitForTestCount(t, &dials, 3)
			if got := strings.Count(relay.stderr.String(), "is incompatible with this binary"); got != 1 {
				t.Fatalf("mismatch stderr lines = %d, want 1:\n%s", got, relay.stderr.String())
			}
			relay.send(t, `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
			requireTestResult(t, relay.next(t), "3")
		})
	}
}

func TestProxyMismatchActionUsesReleaseOnlyWhenProtocolIsEqualOrUnknown(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity daemonIdentity
		want     string
	}{
		{name: "same protocol newer release", identity: daemonIdentity{version: "v0.65.0", protocol: daemon.ProtocolVersion, protocolKnown: true}, want: "restart_mcp_host"},
		{name: "same protocol older release", identity: daemonIdentity{version: "v0.63.0", protocol: daemon.ProtocolVersion, protocolKnown: true}, want: "restart_daemon"},
		{name: "unknown protocol newer release", identity: daemonIdentity{version: "v0.65.0"}, want: "restart_mcp_host"},
		{name: "unknown protocol dev build", identity: daemonIdentity{version: "v0.0.0-dev"}, want: "restart_daemon"},
		{name: "newer protocol older release", identity: daemonIdentity{version: "v0.63.0", protocol: daemon.ProtocolVersion + 1, protocolKnown: true}, want: "restart_mcp_host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := proxyMismatchAction(tc.identity, "v0.64.12"); got != tc.want {
				t.Fatalf("proxyMismatchAction = %q, want %q", got, tc.want)
			}
		})
	}
}

// Once a compatible daemon is reachable again, the mismatch sub-state ends
// with a normal restore.
func TestRelayMismatchRecoversWhenCompatibleDaemonReturns(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
	queue := &testDialQueue{}
	var compatible atomic.Bool
	mismatch := &daemon.ProtocolMismatchError{
		DaemonVersion:       "v99.0.0",
		DaemonProtocol:      daemon.ProtocolVersion + 1,
		DaemonProtocolKnown: true,
		ClientProtocol:      daemon.ProtocolVersion,
		Message:             "protocol mismatch",
	}
	dial := func(h daemon.Handshake) (*daemon.Client, error) {
		if compatible.Load() {
			return queue.dial(h)
		}
		return nil, mismatch
	}
	relay := startTestRelay(t, initial, dial, testProxyTimings())

	daemonA.stop()
	waitForLockedBuffer(t, relay.stderr, "is incompatible with this binary")
	relay.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search"}}`)
	data := requireTestError(t, relay.next(t), "1", proxyDaemonUnavailableCode)
	if data["daemon_state"] != "incompatible" {
		t.Fatalf("daemon_state = %v, want incompatible", data["daemon_state"])
	}

	queue.push(restarted)
	compatible.Store(true)
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/message") {
		t.Fatalf("expected the reset message after recovery, got %s", got)
	}
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/tools/list_changed") {
		t.Fatalf("expected tools/list_changed after recovery, got %s", got)
	}
	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
	request := daemonB.next(t)
	if !testFrameHasID(request, "2") {
		t.Fatalf("read after recovery was not forwarded: %s", request)
	}
	daemonB.reply(t, request, `{"content":[]}`)
	requireTestResult(t, relay.next(t), "2")
}

// waitForTestCount waits until counter reaches want, failing after two
// seconds.
func waitForTestCount(t *testing.T, counter *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for counter.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("count = %d, want at least %d", counter.Load(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// testDialQueue hands out queued clients, one per dial, and reports the
// daemon unavailable when the queue is empty.
type testDialQueue struct {
	mu      sync.Mutex
	clients []*daemon.Client
}

func (q *testDialQueue) push(client *daemon.Client) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.clients = append(q.clients, client)
}

func (q *testDialQueue) dial(daemon.Handshake) (*daemon.Client, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.clients) == 0 {
		return nil, daemon.ErrDaemonUnavailable
	}
	client := q.clients[0]
	q.clients = q.clients[1:]
	return client, nil
}

// testProxyDaemon is the daemon end of a piped connection. Frames the proxy
// writes are read in the background, so the proxy never blocks on the test.
type testProxyDaemon struct {
	conn   net.Conn
	frames <-chan []byte
}

func newTestProxyDaemon(t *testing.T, instance string) (*daemon.Client, *testProxyDaemon) {
	t.Helper()
	proxyConn, daemonConn := net.Pipe()
	t.Cleanup(func() {
		_ = daemonConn.Close()
		_ = proxyConn.Close()
	})
	client := &daemon.Client{
		Conn: proxyConn,
		Ack:  daemon.HandshakeAck{SessionID: testLogicalSessionID, DaemonInstance: instance},
	}
	return client, &testProxyDaemon{conn: daemonConn, frames: testFrameChannel(daemonConn)}
}

func (d *testProxyDaemon) next(t *testing.T) []byte {
	t.Helper()
	return nextTestFrame(t, d.frames)
}

func (d *testProxyDaemon) reply(t *testing.T, request []byte, result string) {
	t.Helper()
	var envelope struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(request, &envelope); err != nil || len(envelope.ID) == 0 {
		t.Fatalf("cannot reply to %s: %v", request, err)
	}
	mustWriteTestFrame(t, d.conn, []byte(`{"jsonrpc":"2.0","id":`+string(envelope.ID)+`,"result":`+result+`}`+"\n"))
}

// expectNothing fails if the daemon receives a frame within wait. A closed
// connection counts as nothing received.
func (d *testProxyDaemon) expectNothing(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case frame, ok := <-d.frames:
		if ok {
			t.Fatalf("daemon received an unexpected frame: %s", frame)
		}
	case <-time.After(wait):
	}
}

// stop closes the daemon end, as a daemon that exits does.
func (d *testProxyDaemon) stop() { _ = d.conn.Close() }

// staleReplyConn fails writes on demand but keeps reading after Close, so a
// reply the old daemon sends after the proxy dropped the connection still
// reaches the proxy's reader.
type staleReplyConn struct {
	net.Conn
	failWrites atomic.Bool
}

func (c *staleReplyConn) Write(p []byte) (int, error) {
	if c.failWrites.Load() {
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(p)
}

func (c *staleReplyConn) Close() error { return nil }

type testRelayHarness struct {
	stdin  *io.PipeWriter
	stdout <-chan []byte
	stderr *lockedBuffer
}

// startTestRelay runs a relay on piped stdio with the given initial client,
// dial function and timings, and stops it when the test ends.
func startTestRelay(t *testing.T, initial *daemon.Client, dial func(daemon.Handshake) (*daemon.Client, error), timings proxyTimings) *testRelayHarness {
	t.Helper()
	return startTestRelayWith(t, initial, dial, timings, nil)
}

// startTestRelayWith is startTestRelay with a hook that adjusts the relay
// configuration before the relay starts.
func startTestRelayWith(t *testing.T, initial *daemon.Client, dial func(daemon.Handshake) (*daemon.Client, error), timings proxyTimings, configure func(*proxyRelayConfig)) *testRelayHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	h := &testRelayHarness{stdin: stdinW, stdout: testFrameChannel(stdoutR), stderr: &lockedBuffer{}}
	cfg := testRelayConfig(initial, stdinR, stdoutW, h.stderr, dial)
	cfg.timings = timings
	if configure != nil {
		configure(&cfg)
	}
	done := make(chan error, 1)
	go func() { done <- relayProxySessionWithConfig(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		_ = stdinW.Close()
		waitTestRelayStopped(t, done)
		_ = stdoutW.Close()
		_ = stdinR.Close()
	})
	return h
}

func (h *testRelayHarness) send(t *testing.T, frame string) {
	t.Helper()
	mustWriteTestFrame(t, h.stdin, []byte(frame+"\n"))
}

func (h *testRelayHarness) next(t *testing.T) []byte {
	t.Helper()
	return nextTestFrame(t, h.stdout)
}

type testRPCFrame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Error  *struct {
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	} `json:"error"`
}

func decodeTestFrame(t *testing.T, frame []byte) testRPCFrame {
	t.Helper()
	var decoded testRPCFrame
	if err := json.Unmarshal(frame, &decoded); err != nil {
		t.Fatalf("invalid frame %q: %v", frame, err)
	}
	return decoded
}

// requireTestError checks that frame is a JSON-RPC error with code for id and
// returns its data.
func requireTestError(t *testing.T, frame []byte, id string, code int) map[string]any {
	t.Helper()
	decoded := decodeTestFrame(t, frame)
	if string(bytes.TrimSpace(decoded.ID)) != id || decoded.Error == nil || decoded.Error.Code != code {
		t.Fatalf("frame = %s, want error %d for id %s", frame, code, id)
	}
	return decoded.Error.Data
}

// requireTestResult checks that frame is a successful response for id.
func requireTestResult(t *testing.T, frame []byte, id string) {
	t.Helper()
	decoded := decodeTestFrame(t, frame)
	if string(bytes.TrimSpace(decoded.ID)) != id || decoded.Error != nil || decoded.Method != "" {
		t.Fatalf("frame = %s, want a result for id %s", frame, id)
	}
}

// testResultTexts returns the text of each content item of a tools/call result.
func testResultTexts(t *testing.T, frame []byte) []string {
	t.Helper()
	var envelope struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil {
		t.Fatalf("invalid result %q: %v", frame, err)
	}
	texts := make([]string, 0, len(envelope.Result.Content))
	for _, item := range envelope.Result.Content {
		texts = append(texts, item.Text)
	}
	return texts
}

// A host retrying in a loop while the daemon is gone cuts the dialer's
// backoff short at most once per minimum backoff, not once per request. The
// final check can only pass early, never fail by timing.
func TestRelayDisconnectedRequestsKickTheDialerOncePerBackoff(t *testing.T) {
	var dials atomic.Int32
	dial := func(daemon.Handshake) (*daemon.Client, error) {
		dials.Add(1)
		return nil, daemon.ErrDaemonUnavailable
	}
	timings := testProxyTimings()
	timings.backoffMin, timings.backoffMax = time.Minute, time.Minute
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	relay := startTestRelay(t, initial, dial, timings)

	daemonA.stop()
	waitForTestCount(t, &dials, 1)
	for i := 1; i <= 5; i++ {
		id := strconv.Itoa(i)
		relay.send(t, `{"jsonrpc":"2.0","id":`+id+`,"method":"tools/call","params":{"name":"search","arguments":{"operation":"symbols","query":"x"}}}`)
		requireTestError(t, relay.next(t), id, proxyDaemonUnavailableCode)
	}
	waitForTestCount(t, &dials, 2)
	time.Sleep(50 * time.Millisecond)
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials = %d, want 2: the first attempt and one kick", got)
	}
}

// A host whose last planning-mode toggle switched to editing has nothing to
// restore: a new daemon instance starts in editing mode. The toggle is not
// replayed, planning mode is not reported lost, and the first write is not
// fenced.
func TestRelayEditingToggleIsNotReplayed(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
	queue := &testDialQueue{}
	relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

	relay.send(t, testInitializeFrame)
	daemonA.reply(t, daemonA.next(t), `{"protocolVersion":"2025-06-18"}`)
	requireTestResult(t, relay.next(t), "1")
	relay.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	daemonA.next(t)
	for i, mode := range []string{"planning", "editing"} {
		id := strconv.Itoa(i + 2)
		relay.send(t, `{"jsonrpc":"2.0","id":`+id+`,"method":"tools/call","params":{"name":"set_planning_mode","arguments":{"mode":"`+mode+`"}}}`)
		daemonA.reply(t, daemonA.next(t), `{"content":[]}`)
		requireTestResult(t, relay.next(t), id)
	}

	queue.push(restarted)
	daemonA.stop()
	restore := daemonB.next(t)
	daemonB.reply(t, restore, `{"protocolVersion":"2025-06-18"}`)
	if got := daemonB.next(t); !jsonFrameMethod(got, "notifications/initialized") {
		t.Fatalf("second restore frame = %s, want notifications/initialized", got)
	}
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/message") {
		t.Fatalf("expected the reset message, got %s", got)
	}
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/tools/list_changed") {
		t.Fatalf("expected tools/list_changed, got %s", got)
	}

	relay.send(t, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"edit","arguments":{"operation":"file"}}}`)
	request := daemonB.next(t)
	if !testFrameHasID(request, "4") {
		t.Fatalf("frame after the restore = %s, want the write; no toggle replay and no fence", request)
	}
	daemonB.reply(t, request, `{"content":[]}`)
	response := relay.next(t)
	requireTestResult(t, response, "4")
	texts := testResultTexts(t, response)
	if len(texts) == 0 || strings.Contains(texts[len(texts)-1], "lost:") || strings.Contains(texts[len(texts)-1], "restored:") {
		t.Fatalf("restart note = %q, want neither lost nor restored state", texts)
	}
}

// A read with a null id that was in flight when a new daemon instance took
// over is answered -32097 with the null id echoed, as the host sent it.
func TestRelayParkedNullIDReadGetsSessionResetWithNullID(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	restarted, _ := newTestProxyDaemon(t, "daemon-b")
	queue := &testDialQueue{}
	relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

	relay.send(t, `{"jsonrpc":"2.0","id":null,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
	if got := daemonA.next(t); !testFrameHasID(got, "null") {
		t.Fatalf("the read was not forwarded: %s", got)
	}
	queue.push(restarted)
	daemonA.stop()

	if got := relay.next(t); !jsonFrameMethod(got, "notifications/message") {
		t.Fatalf("expected the reset message, got %s", got)
	}
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/tools/list_changed") {
		t.Fatalf("expected tools/list_changed, got %s", got)
	}
	data := requireTestError(t, relay.next(t), "null", proxySessionResetCode)
	if data["session_reset"] != true {
		t.Fatalf("data = %v, want session_reset", data)
	}
}

// A planning-mode toggle in flight when the connection drops is answered
// delivery unknown, so the daemon's mode is not known. It is never replayed;
// after a new instance takes over, planning mode is reported lost and the
// first write is fenced.
func TestRelayInFlightPlanningToggleMarksPlanningUnknown(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
	queue := &testDialQueue{}
	relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

	relay.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"set_planning_mode","arguments":{"mode":"planning"}}}`)
	if got := daemonA.next(t); !testFrameHasID(got, "1") {
		t.Fatalf("the toggle was not forwarded: %s", got)
	}
	queue.push(restarted)
	daemonA.stop()

	data := requireTestError(t, relay.next(t), "1", proxyDaemonUnavailableCode)
	if data["delivery_unknown"] != true {
		t.Fatalf("toggle data = %v, want delivery_unknown", data)
	}
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/message") {
		t.Fatalf("expected the reset message, got %s", got)
	}
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/tools/list_changed") {
		t.Fatalf("expected tools/list_changed, got %s", got)
	}

	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"edit","arguments":{"operation":"file"}}}`)
	fence := requireTestError(t, relay.next(t), "2", proxySessionResetCode)
	if lost, _ := fence["lost"].([]any); len(lost) != 1 || lost[0] != proxyPlanningModeLost {
		t.Fatalf("fence lost = %v, want [%s]", fence["lost"], proxyPlanningModeLost)
	}
	// Nothing reached the new instance: the toggle was not replayed and the
	// fenced write was not forwarded.
	daemonB.expectNothing(t, 50*time.Millisecond)
}

// The autostart re-run waits out a mismatch only while it can help nothing:
// while the incompatible daemon is still reachable, or when the fix is a
// newer MCP host. Once an older daemon has exited, the re-run starts this
// binary's daemon and the session is restored to it.
func TestRelayAutostartRetryAfterIncompatibleDaemonExits(t *testing.T) {
	for _, tc := range []struct {
		name        string
		protocol    int
		daemonExits bool
		wantRetry   bool
	}{
		{name: "older daemon exits", protocol: daemon.ProtocolVersion - 1, daemonExits: true, wantRetry: true},
		{name: "older daemon still reachable", protocol: daemon.ProtocolVersion - 1},
		{name: "newer daemon exits", protocol: daemon.ProtocolVersion + 1, daemonExits: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial, daemonA := newTestProxyDaemon(t, "daemon-a")
			restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
			queue := &testDialQueue{}
			mismatch := &daemon.ProtocolMismatchError{
				DaemonVersion:       "v0.1.0",
				DaemonProtocol:      tc.protocol,
				DaemonProtocolKnown: true,
				ClientProtocol:      daemon.ProtocolVersion,
				Message:             "protocol mismatch",
			}
			var gone, started atomic.Bool
			var dials, retries atomic.Int32
			dial := func(h daemon.Handshake) (*daemon.Client, error) {
				dials.Add(1)
				switch {
				case started.Load():
					return queue.dial(h)
				case gone.Load():
					return nil, daemon.ErrDaemonUnavailable
				}
				return nil, mismatch
			}
			timings := testProxyTimings()
			timings.ensureAfter, timings.ensureEvery = 2*time.Millisecond, 2*time.Millisecond
			relay := startTestRelayWith(t, initial, dial, timings, func(cfg *proxyRelayConfig) {
				cfg.ensureRetry = func() proxyEnsureOutcome {
					retries.Add(1)
					if gone.Load() && !started.Load() {
						queue.push(restarted)
						started.Store(true)
					}
					return proxyEnsureOutcome{}
				}
			})

			daemonA.stop()
			waitForLockedBuffer(t, relay.stderr, "is incompatible with this binary")
			if tc.daemonExits {
				gone.Store(true)
			}
			if !tc.wantRetry {
				// Let the dialer see the current state before counting.
				waitForTestCount(t, &dials, dials.Load()+2)
				before := retries.Load()
				waitForTestCount(t, &dials, dials.Load()+5)
				if got := retries.Load(); got != before {
					t.Fatalf("the re-run ran %d times during the mismatch, want none", got-before)
				}
				return
			}
			if got := relay.next(t); !jsonFrameMethod(got, "notifications/message") {
				t.Fatalf("expected the reset message once this binary's daemon connected, got %s", got)
			}
			if got := relay.next(t); !jsonFrameMethod(got, "notifications/tools/list_changed") {
				t.Fatalf("expected tools/list_changed, got %s", got)
			}
			relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
			request := daemonB.next(t)
			if !testFrameHasID(request, "2") {
				t.Fatalf("call after the re-run was not forwarded: %s", request)
			}
			daemonB.reply(t, request, `{"content":[]}`)
			requireTestResult(t, relay.next(t), "2")
		})
	}
}

// A daemon that comes up after an autostart re-run and is lost soon after is
// not started again every ensureEvery: each such loss doubles the wait before
// the next check, up to ensureMax, and records ensure_failed with its cause
// and the daemon that was lost.
func TestRelayAutostartRetryBacksOffDaemonThatDiesAfterStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), proxyEventLogName)
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	queue := &testDialQueue{}
	var checks atomic.Int32
	timings := testProxyTimings()
	timings.ensureAfter, timings.ensureEvery = time.Millisecond, time.Millisecond
	timings.ensureStable, timings.ensureMax = time.Hour, 4*time.Millisecond
	relay := startTestRelayWith(t, initial, queue.dial, timings, func(cfg *proxyRelayConfig) {
		cfg.events = newProxyEventLog(path)
		cfg.ensureRetry = func() proxyEnsureOutcome {
			// The first three checks each start a daemon that exits at once.
			if n := checks.Add(1); n <= 3 {
				client, started := newTestProxyDaemon(t, "daemon-"+strconv.Itoa(int(n)))
				started.stop()
				queue.push(client)
			}
			return proxyEnsureOutcome{}
		}
	})

	daemonA.stop()
	const line = "[gortex mcp] daemon was lost within 1h0m0s of starting; next autostart check in "
	deadline := time.Now().Add(2 * time.Second)
	for strings.Count(relay.stderr.String(), line) < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("want three backed-off checks; stderr:\n%s", relay.stderr.String())
		}
		time.Sleep(time.Millisecond)
	}
	var waits []string
	for _, l := range strings.Split(relay.stderr.String(), "\n") {
		if wait, ok := strings.CutPrefix(l, line); ok {
			waits = append(waits, wait)
		}
	}
	if strings.Join(waits, " ") != "2ms 4ms 4ms" {
		t.Fatalf("waits = %v, want the wait doubled from 1ms and capped at 4ms", waits)
	}
	var lost []string
	for _, event := range readTestProxyEvents(t, path) {
		if event.Event == proxyEventEnsureFailed && event.Cause == proxyEnsureCauseExitedAfterStart {
			lost = append(lost, event.DaemonInstance)
		}
	}
	if strings.Join(lost, " ") != "daemon-1 daemon-2 daemon-3" {
		t.Fatalf("ensure_failed events name %v, want each daemon the re-run started; the first connection is not one", lost)
	}
}

// The re-run wait from the default timings: each new daemon lost within
// ensureStable of a re-run doubles it from ensureEvery up to ensureMax; the
// loss of any other connection leaves it, and a connection that lasted
// ensureStable resets it.
func TestProxyEnsureBackoffSchedule(t *testing.T) {
	s := &proxyRelayState{timings: defaultProxyTimings()}
	quick := s.timings.ensureStable - time.Second
	for i, want := range []time.Duration{20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute} {
		s.connWatched = true
		s.backOffEnsure(quick)
		if got := s.ensureWait(s.timings.ensureAfter); got != want {
			t.Fatalf("wait after quick loss %d = %s, want %s", i+1, got, want)
		}
	}
	s.backOffEnsure(quick)
	if got := s.ensureWait(s.timings.ensureEvery); got != 5*time.Minute {
		t.Fatalf("wait after a quick loss no re-run led to = %s, want it unchanged at 5m", got)
	}
	s.backOffEnsure(s.timings.ensureStable)
	if got := s.ensureWait(s.timings.ensureEvery); got != proxyEnsureRetry {
		t.Fatalf("wait after a lasting connection = %s, want the reset %s", got, proxyEnsureRetry)
	}
}
