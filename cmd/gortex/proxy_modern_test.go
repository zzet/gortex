package main

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
)

// testModernMeta is the _meta every 2026-07-28 request carries.
const testModernMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`

func testListenFrame(id, filter string) string {
	return `{"jsonrpc":"2.0","id":` + id + `,"method":"subscriptions/listen","params":{"notifications":` + filter + `,` + testModernMeta + `}}`
}

func testListenAckFrame(id, filter string) string {
	return `{"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"_meta":{"io.modelcontextprotocol/subscriptionId":` + id + `},"notifications":` + filter + `}}`
}

// send writes a raw frame from the daemon end.
func (d *testProxyDaemon) send(t *testing.T, frame string) {
	t.Helper()
	mustWriteTestFrame(t, d.conn, []byte(frame+"\n"))
}

// testSubscriptionID returns the subscription id a notification is tagged
// with, or "" when it has none.
func testSubscriptionID(t *testing.T, frame []byte) string {
	t.Helper()
	var envelope struct {
		Params struct {
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil {
		t.Fatalf("frame %s: %v", frame, err)
	}
	return string(envelope.Params.Meta["io.modelcontextprotocol/subscriptionId"])
}

// liveListenAnswer returns what a server without a store sends for a listen
// request: the acknowledgement, and the result when it closes the stream at
// once because nothing was established.
func liveListenAnswer(t *testing.T, listen string) (ack, closed []byte) {
	t.Helper()
	policy := gortexmcp.ToolPolicyConfig{Preset: "core", Mode: "defer", ProvenanceKnown: true}
	srv := gortexmcp.NewServer(nil, nil, nil, nil, zap.NewNop(), nil, gortexmcp.MultiRepoOptions{ToolPolicy: &policy})
	const session = "live-listen"
	frames := make(chan []byte, 4)
	require.NoError(t, srv.ConnectSession(session, func(frame []byte) error {
		frames <- append([]byte(nil), frame...)
		return nil
	}))
	t.Cleanup(func() { srv.DisconnectSession(session) })
	base := gortexmcp.WithClientConnection(gortexmcp.WithSessionID(context.Background(), session))
	ctx, cancel := context.WithCancel(srv.WithClientSession(base, session))
	defer cancel()
	replies := make(chan []byte, 1)
	go func() {
		reply := srv.MCPServer().HandleMessage(ctx, json.RawMessage(listen))
		out, _ := json.Marshal(reply)
		replies <- out
	}()
	select {
	case ack = <-frames:
	case <-time.After(2 * time.Second):
		t.Fatal("the live server sent no acknowledgement")
	}
	if !proxyFrameSubscriptionFilter(ack).IsEmpty() {
		return ack, nil
	}
	select {
	case closed = <-replies:
	case <-time.After(2 * time.Second):
		t.Fatal("the live server did not close an empty listen")
	}
	return ack, closed
}

// With no daemon, the proxy acknowledges a listen exactly as the daemon
// would, tagged with the host's listen id, and closes a listen that
// establishes nothing the way the daemon does.
func TestColdStartListenAckMatchesDaemon(t *testing.T) {
	filters := []string{
		`{"toolsListChanged":true}`,
		`{"toolsListChanged":true,"promptsListChanged":true,"resourcesListChanged":true}`,
		`{"resourceSubscriptions":["gortex://stats"]}`,
		`{"promptsListChanged":true}`,
	}
	for i, filter := range filters {
		t.Run(filter, func(t *testing.T) {
			listen := testListenFrame(strconv.Itoa(i+7), filter)
			wantAck, wantClosed := liveListenAnswer(t, listen)

			gate := newGatedTestDial(t)
			relay := startTestRelayWith(t, nil, gate.dial, testProxyTimings(), withTestColdStart)
			gate.waitEntered(t)
			relay.send(t, listen)
			require.JSONEq(t, string(wantAck), string(relay.next(t)))
			if wantClosed != nil {
				require.JSONEq(t, string(wantClosed), string(relay.next(t)))
			}
		})
	}
}

// After a new daemon instance takes over, a 2026-07-28 host gets one
// tools/list_changed, tagged with its subscription id, only when its listen
// opted in; never the reset message. The in-result note still marks the
// first result.
func TestRelayModernListChangedOnlyWhenOptedIn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		filter string
		want   bool
	}{
		{name: "opted in", filter: `{"toolsListChanged":true}`, want: true},
		{name: "not opted in", filter: `{"resourceSubscriptions":["gortex://stats"]}`, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial, daemonA := newTestProxyDaemon(t, "daemon-a")
			restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
			queue := &testDialQueue{}
			relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

			relay.send(t, testListenFrame("5", tc.filter))
			if got := daemonA.next(t); !testFrameHasID(got, "5") || peekFrameMethod(got) != "subscriptions/listen" {
				t.Fatalf("daemon received %s, want the host's listen", got)
			}
			daemonA.send(t, testListenAckFrame("5", tc.filter))
			if got := relay.next(t); peekFrameMethod(got) != "notifications/subscriptions/acknowledged" {
				t.Fatalf("host received %s, want the daemon's acknowledgement", got)
			}

			queue.push(restarted)
			daemonA.stop()
			if got := daemonB.next(t); !testFrameHasID(got, "5") || peekFrameMethod(got) != "subscriptions/listen" {
				t.Fatalf("new daemon received %s, want the listen re-opened under the host's id", got)
			}
			daemonB.send(t, testListenAckFrame("5", tc.filter))
			waitForLockedBuffer(t, relay.stderr, "reconnected to daemon")

			if tc.want {
				got := relay.next(t)
				if peekFrameMethod(got) != "notifications/tools/list_changed" || testSubscriptionID(t, got) != "5" {
					t.Fatalf("host received %s, want tools/list_changed tagged with subscription 5", got)
				}
			}
			relay.send(t, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"},`+testModernMeta+`}}`)
			request := daemonB.next(t)
			daemonB.reply(t, request, `{"content":[]}`)
			got := relay.next(t)
			if !testFrameHasID(got, "6") {
				t.Fatalf("host received %s before its result; nothing else was opted in to", got)
			}
			if texts := testResultTexts(t, got); len(texts) == 0 {
				t.Fatalf("first result after the restart has no note: %s", got)
			}
		})
	}
}

// The daemon drops a listen with its socket, so every connect re-opens it
// under the host's own id: after the restore and the planning replay on a
// new instance, directly on the same instance. The daemon's second
// acknowledgement is not forwarded, and its later notifications reach the
// host tagged with the id the host already holds.
func TestRelayReopensListenWithHostIDAfterRestart(t *testing.T) {
	const filter = `{"toolsListChanged":true,"resourceSubscriptions":["gortex://stats"]}`
	const updated = `{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"gortex://stats","_meta":{"io.modelcontextprotocol/subscriptionId":"L"}}}`
	for _, tc := range []struct {
		name     string
		instance string
	}{
		{name: "new instance", instance: "daemon-b"},
		{name: "same instance", instance: "daemon-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial, daemonA := newTestProxyDaemon(t, "daemon-a")
			restarted, daemonB := newTestProxyDaemon(t, tc.instance)
			queue := &testDialQueue{}
			relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

			relay.send(t, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{`+testModernMeta+`}}`)
			daemonA.reply(t, daemonA.next(t), `{"supportedVersions":["2026-07-28"],"capabilities":{}}`)
			requireTestResult(t, relay.next(t), "1")
			relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"set_planning_mode","arguments":{"mode":"planning"},`+testModernMeta+`}}`)
			daemonA.reply(t, daemonA.next(t), `{"content":[]}`)
			requireTestResult(t, relay.next(t), "2")
			relay.send(t, testListenFrame(`"L"`, filter))
			daemonA.next(t)
			daemonA.send(t, testListenAckFrame(`"L"`, filter))
			relay.next(t)

			queue.push(restarted)
			daemonA.stop()
			if tc.instance != "daemon-a" {
				discover := daemonB.next(t)
				if peekFrameMethod(discover) != "server/discover" || testFrameHasID(discover, "1") {
					t.Fatalf("first restore frame = %s, want server/discover under a restore id", discover)
				}
				daemonB.reply(t, discover, `{"supportedVersions":["2026-07-28"],"capabilities":{}}`)
				planning := daemonB.next(t)
				if peekFrameMethod(planning) != "tools/call" || testFrameHasID(planning, "2") {
					t.Fatalf("second restore frame = %s, want the planning toggle under a restore id", planning)
				}
				daemonB.reply(t, planning, `{"content":[]}`)
			}
			listen := daemonB.next(t)
			if peekFrameMethod(listen) != "subscriptions/listen" || !testFrameHasID(listen, `"L"`) {
				t.Fatalf("last restore frame = %s, want the listen under the host's id", listen)
			}
			daemonB.send(t, testListenAckFrame(`"L"`, filter))
			waitForLockedBuffer(t, relay.stderr, "reconnected to daemon")

			if tc.instance != "daemon-a" {
				got := relay.next(t)
				if peekFrameMethod(got) != "notifications/tools/list_changed" || testSubscriptionID(t, got) != `"L"` {
					t.Fatalf("host received %s, want tools/list_changed tagged with its listen", got)
				}
			}
			daemonB.send(t, updated)
			got := relay.next(t)
			if peekFrameMethod(got) != "notifications/resources/updated" || testSubscriptionID(t, got) != `"L"` {
				t.Fatalf("host received %s, want resources/updated tagged with its listen (the second acknowledgement must not be forwarded)", got)
			}
		})
	}
}

// A listen the host cancels while the daemon is down is forgotten: the next
// daemon never sees it.
func TestRelayCancelledListenIsNotReopened(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
	queue := &testDialQueue{}
	// The first dial after the loss carries the snapshot with the listen.
	// It is held until the cancellation is handled and then fails, so every
	// later dial carries the snapshot without it.
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(release)
	var dials atomic.Int32
	dial := func(h daemon.Handshake) (*daemon.Client, error) {
		if dials.Add(1) == 1 {
			close(firstEntered)
			<-releaseFirst
			return nil, daemon.ErrDaemonUnavailable
		}
		return queue.dial(h)
	}
	relay := startTestRelay(t, initial, dial, testProxyTimings())

	relay.send(t, testListenFrame("5", `{"toolsListChanged":true}`))
	daemonA.next(t)
	daemonA.send(t, testListenAckFrame("5", `{"toolsListChanged":true}`))
	relay.next(t)

	daemonA.stop()
	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the dialer never started a dial attempt")
	}
	relay.send(t, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`)
	// The relay has handled the cancellation once it reports dropping it.
	waitForLockedBuffer(t, relay.stderr, `dropped host "notifications/cancelled"`)
	queue.push(restarted)
	release()
	waitForLockedBuffer(t, relay.stderr, "reconnected to daemon")

	relay.send(t, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"},`+testModernMeta+`}}`)
	if got := daemonB.next(t); !testFrameHasID(got, "9") {
		t.Fatalf("first frame at the new daemon = %s, want the read; a cancelled listen must not be re-opened", got)
	}
}

// A listen ends once, under its own id: with the non-retryable -32098 when
// the reachable daemon is incompatible, or with the daemon's own error when
// it rejects the re-open.
func TestRelayListenEndsOnMismatchOrRejectedReopen(t *testing.T) {
	t.Run("mismatch", func(t *testing.T) {
		initial, daemonA := newTestProxyDaemon(t, "daemon-a")
		mismatch := &daemon.ProtocolMismatchError{
			DaemonVersion:       "v99.0.0",
			DaemonProtocol:      daemon.ProtocolVersion + 1,
			DaemonProtocolKnown: true,
			ClientProtocol:      daemon.ProtocolVersion,
			Message:             "protocol mismatch",
		}
		dial := func(daemon.Handshake) (*daemon.Client, error) { return nil, mismatch }
		relay := startTestRelay(t, initial, dial, testProxyTimings())

		relay.send(t, testListenFrame("5", `{"toolsListChanged":true}`))
		daemonA.next(t)
		daemonA.send(t, testListenAckFrame("5", `{"toolsListChanged":true}`))
		relay.next(t)

		daemonA.stop()
		data := requireTestError(t, relay.next(t), "5", proxyDaemonUnavailableCode)
		if data["retryable"] != false || data["cause"] != "version_mismatch" {
			t.Fatalf("listen end data = %v, want the non-retryable mismatch", data)
		}
		relay.send(t, `{"jsonrpc":"2.0","id":6,"method":"ping"}`)
		if got := relay.next(t); !testFrameHasID(got, "6") {
			t.Fatalf("host received %s, want the ping reply; the listen must end only once", got)
		}
	})

	t.Run("rejected re-open", func(t *testing.T) {
		initial, daemonA := newTestProxyDaemon(t, "daemon-a")
		restarted, daemonB := newTestProxyDaemon(t, "daemon-b")
		queue := &testDialQueue{}
		relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

		relay.send(t, testListenFrame("5", `{"toolsListChanged":true}`))
		daemonA.next(t)
		daemonA.send(t, testListenAckFrame("5", `{"toolsListChanged":true}`))
		relay.next(t)

		queue.push(restarted)
		daemonA.stop()
		listen := daemonB.next(t)
		if !testFrameHasID(listen, "5") {
			t.Fatalf("new daemon received %s, want the listen", listen)
		}
		daemonB.send(t, `{"jsonrpc":"2.0","id":5,"error":{"code":-32602,"message":"listen rejected"}}`)
		requireTestError(t, relay.next(t), "5", -32602)

		relay.send(t, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"},`+testModernMeta+`}}`)
		request := daemonB.next(t)
		if !testFrameHasID(request, "6") {
			t.Fatalf("new daemon received %s, want the read", request)
		}
		daemonB.reply(t, request, `{"content":[]}`)
		if got := relay.next(t); !testFrameHasID(got, "6") {
			t.Fatalf("host received %s, want the read's result; the listen must end only once", got)
		}
	})
}
