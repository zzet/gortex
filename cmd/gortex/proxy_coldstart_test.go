package main

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/daemon"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
)

// testColdStartPolicy is the shipped tool policy the test catalogues use.
var testColdStartPolicy = gortexmcp.ToolPolicyConfig{Preset: "core", Mode: "defer", ProvenanceKnown: true}

// withTestColdStart gives a test relay the cold-start catalogue of a session
// with no forwarded tool preference under the shipped tool policy. The first
// catalogue is built before the relay starts, so the two-second backstops
// measure the relay, not the build. The relay drops a catalogue at every
// handoff, so a later outage gets a new one.
func withTestColdStart(cfg *proxyRelayConfig) {
	first := gortexmcp.NewColdStartCatalog("", "", testColdStartPolicy)
	var used atomic.Bool
	cfg.coldStart = func() *gortexmcp.ColdStartCatalog {
		if used.CompareAndSwap(false, true) {
			return first
		}
		return gortexmcp.NewColdStartCatalog("", "", testColdStartPolicy)
	}
}

// waitForStderrCount waits until want occurs at least count times on the
// relay's stderr, failing after two seconds.
func waitForStderrCount(t *testing.T, b *lockedBuffer, want string, count int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for strings.Count(b.String(), want) < count {
		if time.Now().After(deadline) {
			t.Fatalf("stderr has %q %d times, want %d:\n%s", want, strings.Count(b.String(), want), count, b.String())
		}
		time.Sleep(time.Millisecond)
	}
}

// gatedTestDial is a dialer whose attempts block until the test ends. entered
// closes when the first attempt starts; returned reports whether any attempt
// has returned.
type gatedTestDial struct {
	entered  chan struct{}
	once     sync.Once
	release  chan struct{}
	returned atomic.Bool
}

func newGatedTestDial(t *testing.T) *gatedTestDial {
	t.Helper()
	g := &gatedTestDial{entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(g.release) })
	return g
}

func (g *gatedTestDial) dial(daemon.Handshake) (*daemon.Client, error) {
	g.once.Do(func() { close(g.entered) })
	<-g.release
	g.returned.Store(true)
	return nil, daemon.ErrDaemonUnavailable
}

func (g *gatedTestDial) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the dialer never started a dial attempt")
	}
}

// testResultObject returns the result object of a response to id.
func testResultObject(t *testing.T, frame []byte, id string) map[string]json.RawMessage {
	t.Helper()
	requireTestResult(t, frame, id)
	var envelope struct {
		Result map[string]json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil || envelope.Result == nil {
		t.Fatalf("frame = %s, want a result object (%v)", frame, err)
	}
	return envelope.Result
}

// With no daemon, the handshake and the tool list are answered from the
// cold-start catalogue while the only dial attempt is still blocked, so the
// one-second budget holds whatever the dial does; two seconds is only a
// backstop. A tools/call is never answered from the catalogue: it gets the
// retryable -32098.
func TestRelayWithoutDaemonServesColdStartWithin1s(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "")
	t.Setenv("GORTEX_TOOLS_MODE", "")
	gate := newGatedTestDial(t)
	timings := testProxyTimings()
	timings.startupHold = 10 * time.Millisecond
	relay := startTestRelayWith(t, nil, gate.dial, timings, withTestColdStart)
	gate.waitEntered(t)

	relay.send(t, testInitializeFrame)
	result := testResultObject(t, relay.next(t), "1")
	var serverInfo struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(result["serverInfo"], &serverInfo); err != nil || serverInfo.Name != "gortex" {
		t.Fatalf("serverInfo = %s, want gortex", result["serverInfo"])
	}
	var instructions string
	if err := json.Unmarshal(result["instructions"], &instructions); err != nil ||
		!strings.HasSuffix(instructions, gortexmcp.ColdStartInstructionsSuffix) {
		t.Fatalf("instructions = %s, want the cold-start suffix", result["instructions"])
	}
	if len(result["capabilities"]) == 0 {
		t.Fatalf("cold initialize has no capabilities: %v", result)
	}

	relay.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	list := testResultObject(t, relay.next(t), "2")
	var tools []struct {
		Name        string          `json:"name"`
		InputSchema json.RawMessage `json:"inputSchema"`
	}
	if err := json.Unmarshal(list["tools"], &tools); err != nil || len(tools) == 0 {
		t.Fatalf("cold tools/list = %s, want tools (%v)", list["tools"], err)
	}
	for _, tool := range tools {
		if len(tool.InputSchema) == 0 {
			t.Fatalf("cold tool %q has no input schema", tool.Name)
		}
	}

	relay.send(t, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search","arguments":{"operation":"symbols","query":"x"}}}`)
	data := requireTestError(t, relay.next(t), "3", proxyDaemonUnavailableCode)
	if data["retryable"] != true {
		t.Fatalf("cold tools/call data = %v, want retryable", data)
	}
	if gate.returned.Load() {
		t.Fatal("the answers came after the dial attempt returned; they must not wait for dialing")
	}
}

// Frames that arrive before the first connect attempt resolves are held in
// arrival order. When the daemon answers in time it receives them as sent,
// so the host gets the daemon's own initialize result, not a cold one, and
// no tools/list_changed (it never saw a cold list).
func TestRelayStartupHoldIsFIFOAndForwardsRealInitialize(t *testing.T) {
	client, fake := newTestProxyDaemon(t, "daemon-a")
	release := make(chan struct{})
	var once sync.Once
	dial := func(daemon.Handshake) (*daemon.Client, error) {
		<-release
		var out *daemon.Client
		once.Do(func() { out = client })
		if out == nil {
			return nil, daemon.ErrDaemonUnavailable
		}
		return out, nil
	}
	timings := testProxyTimings()
	// Long enough that only a test failure lets it expire.
	timings.startupHold = time.Minute
	relay := startTestRelayWith(t, nil, dial, timings, withTestColdStart)

	relay.send(t, testInitializeFrame)
	relay.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	close(release)

	initialize := fake.next(t)
	if !testFrameHasID(initialize, "1") || peekFrameMethod(initialize) != "initialize" {
		t.Fatalf("first frame at the daemon = %s, want the host's initialize", initialize)
	}
	if got := fake.next(t); peekFrameMethod(got) != "notifications/initialized" {
		t.Fatalf("second frame at the daemon = %s, want notifications/initialized", got)
	}
	list := fake.next(t)
	if !testFrameHasID(list, "2") || peekFrameMethod(list) != "tools/list" {
		t.Fatalf("third frame at the daemon = %s, want tools/list", list)
	}

	fake.reply(t, initialize, `{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"gortex","version":"daemon"}}`)
	result := testResultObject(t, relay.next(t), "1")
	if !strings.Contains(string(result["serverInfo"]), `"daemon"`) {
		t.Fatalf("initialize result = %v, want the daemon's own", result)
	}
	fake.reply(t, list, `{"tools":[]}`)
	requireTestResult(t, relay.next(t), "2")
}

// When the hold ends before any daemon answers, the held frames are
// answered in arrival order, each as the disconnected relay answers it.
func TestRelayStartupHoldExpiryAnswersInOrder(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "")
	t.Setenv("GORTEX_TOOLS_MODE", "")
	gate := newGatedTestDial(t)
	timings := testProxyTimings()
	timings.startupHold = 50 * time.Millisecond
	relay := startTestRelayWith(t, nil, gate.dial, timings, withTestColdStart)
	gate.waitEntered(t)

	relay.send(t, testInitializeFrame)
	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search","arguments":{"operation":"symbols","query":"x"}}}`)
	relay.send(t, `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	relay.send(t, `{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{}}`)

	testResultObject(t, relay.next(t), "1")
	requireTestError(t, relay.next(t), "2", proxyDaemonUnavailableCode)
	requireTestResult(t, relay.next(t), "3")
	testResultObject(t, relay.next(t), "4")
	if gate.returned.Load() {
		t.Fatal("the held frames were answered only after the dial attempt returned")
	}
}

// A panic in the cold-start catalogue costs the host its cold answers, not
// its MCP connection: metadata requests get the retryable -32098, stderr
// says why, and the relay keeps answering.
func TestRelayColdCatalogPanicFallsBackToUnavailable(t *testing.T) {
	gate := newGatedTestDial(t)
	relay := startTestRelayWith(t, nil, gate.dial, testProxyTimings(), func(cfg *proxyRelayConfig) {
		cfg.coldStart = func() *gortexmcp.ColdStartCatalog { panic("broken hook") }
	})

	relay.send(t, testInitializeFrame)
	data := requireTestError(t, relay.next(t), "1", proxyDaemonUnavailableCode)
	if data["retryable"] != true {
		t.Fatalf("data = %v, want retryable", data)
	}
	waitForLockedBuffer(t, relay.stderr, "cold-start catalogue build failed (panic: broken hook)")

	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	requireTestError(t, relay.next(t), "2", proxyDaemonUnavailableCode)
	relay.send(t, `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	requireTestResult(t, relay.next(t), "3")
}

// The cold-start catalogue is built off the relay goroutine. While it
// builds, the relay keeps taking daemon connections: a daemon that arrives
// first receives the held initialize as the host sent it, and the host gets
// the daemon's own answer.
func TestRelayDaemonArrivingDuringCatalogBuildGetsHeldFrames(t *testing.T) {
	client, fake := newTestProxyDaemon(t, "daemon-a")
	queue := &testDialQueue{}
	building := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var buildOnce sync.Once
	relay := startTestRelayWith(t, nil, queue.dial, testProxyTimings(), func(cfg *proxyRelayConfig) {
		cfg.coldStart = func() *gortexmcp.ColdStartCatalog {
			buildOnce.Do(func() { close(building) })
			<-release
			return nil
		}
	})

	relay.send(t, testInitializeFrame)
	select {
	case <-building:
	case <-time.After(2 * time.Second):
		t.Fatal("the initialize did not start the catalogue build")
	}
	queue.push(client)

	initialize := fake.next(t)
	if !testFrameHasID(initialize, "1") || peekFrameMethod(initialize) != "initialize" {
		t.Fatalf("first frame at the daemon = %s, want the host's initialize", initialize)
	}
	fake.reply(t, initialize, `{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"gortex","version":"daemon"}}`)
	result := testResultObject(t, relay.next(t), "1")
	if !strings.Contains(string(result["serverInfo"]), `"daemon"`) {
		t.Fatalf("initialize result = %v, want the daemon's own", result)
	}
}

// A reconnect to the same daemon instance keeps the session, but a host that
// read the cold-start list during the outage holds a list without the
// daemon's promotions, repo tools and planning filter. It is told to read the
// list again, and the session is not restored.
func TestRelaySameInstanceReconnectAfterColdListSendsListChanged(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "")
	t.Setenv("GORTEX_TOOLS_MODE", "")
	initial, daemonA := newTestProxyDaemon(t, testDaemonInstance)
	restarted, daemonB := newTestProxyDaemon(t, testDaemonInstance)
	queue := &testDialQueue{}
	relay := startTestRelayWith(t, initial, queue.dial, testProxyTimings(), withTestColdStart)

	daemonA.stop()
	waitForLockedBuffer(t, relay.stderr, "daemon connection lost")
	relay.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	testResultObject(t, relay.next(t), "1")

	queue.push(restarted)
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/tools/list_changed") {
		t.Fatalf("first host frame after the reconnect = %s, want tools/list_changed", got)
	}
	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
	if got := daemonB.next(t); !testFrameHasID(got, "2") {
		t.Fatalf("first frame on the kept session = %s, want the next call with nothing restored", got)
	}
}

// The relay drops the cold-start catalogue when a daemon connects, so a
// long-lived proxy holds none while connected; the next outage builds a new
// one when a metadata request needs it.
func TestRelayDropsColdCatalogAtHandoff(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "")
	t.Setenv("GORTEX_TOOLS_MODE", "")
	catalogs := []*gortexmcp.ColdStartCatalog{
		gortexmcp.NewColdStartCatalog("", "", testColdStartPolicy),
		gortexmcp.NewColdStartCatalog("", "", testColdStartPolicy),
	}
	var builds atomic.Int32
	initial, daemonA := newTestProxyDaemon(t, testDaemonInstance)
	second, daemonB := newTestProxyDaemon(t, testDaemonInstance)
	queue := &testDialQueue{}
	relay := startTestRelayWith(t, initial, queue.dial, testProxyTimings(), func(cfg *proxyRelayConfig) {
		cfg.coldStart = func() *gortexmcp.ColdStartCatalog {
			n := int(builds.Add(1))
			if n > len(catalogs) {
				return nil
			}
			return catalogs[n-1]
		}
	})

	daemonA.stop()
	waitForStderrCount(t, relay.stderr, "daemon connection lost", 1)
	relay.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	testResultObject(t, relay.next(t), "1")
	queue.push(second)
	if got := relay.next(t); !jsonFrameMethod(got, "notifications/tools/list_changed") {
		t.Fatalf("first host frame after the reconnect = %s, want tools/list_changed", got)
	}

	daemonB.stop()
	waitForStderrCount(t, relay.stderr, "daemon connection lost", 2)
	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	testResultObject(t, relay.next(t), "2")
	if got := builds.Load(); got != 2 {
		t.Fatalf("catalogue builds = %d, want 2: the first was dropped at the handoff", got)
	}
}
