package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/testenv"
)

// These tests drive a real `gortex mcp` process over its stdio, the way an
// MCP host does, against daemons served in the test process on a private
// socket. They assert liveness, a constant process, notification order and
// eventual success, and log the latencies they measure; the tight budgets are
// asserted by the in-process relay tests.

// proxyStdioDriverWait bounds each step that waits for the proxy to notice a
// daemon change and recover.
const proxyStdioDriverWait = 10 * time.Second

// TestProxyStdioHelper is the `gortex mcp` process of the stdio driver tests.
// The package's TestMain sandboxes it; only the daemon socket comes from the
// parent, and autostart is off so it never spawns a daemon of its own.
// proxyStdioLifetimeEnv overrides how long the helper's proxy runs before
// its context ends (two minutes by default). A driver test that keeps the
// proxy up longer than that sets it, or the helper exits cleanly mid-test.
const proxyStdioLifetimeEnv = "GORTEX_TEST_PROXY_STDIO_LIFETIME"

func TestProxyStdioHelper(t *testing.T) {
	socket := os.Getenv("GORTEX_TEST_PROXY_STDIO_SOCKET")
	if socket == "" {
		t.Skip("invoked only by the stdio driver tests")
	}
	t.Setenv("GORTEX_DAEMON_SOCKET", socket)
	t.Setenv("GORTEX_AUTOSTART", "0")
	lifetime := 2 * time.Minute
	if v := os.Getenv(proxyStdioLifetimeEnv); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatalf("%s=%q: %v", proxyStdioLifetimeEnv, v, err)
		}
		lifetime = d
	}
	ctx, cancel := context.WithTimeout(context.Background(), lifetime)
	defer cancel()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	if err := runMCP(cmd, nil); err != nil {
		t.Fatalf("runMCP = %v", err)
	}
}

// proxyStdioDispatcher is a daemon's MCP side for the driver tests. It
// answers initialize, server/discover and tools/call, acknowledges a
// subscriptions/listen and holds it open, and records every method.
type proxyStdioDispatcher struct {
	mu       sync.Mutex
	methods  []string
	callCWD  string // _meta.cwd of the last tools/call
	writers  map[string]func([]byte) error
	sessions atomic.Int32
}

func newProxyStdioDispatcher() *proxyStdioDispatcher {
	return &proxyStdioDispatcher{writers: make(map[string]func([]byte) error)}
}

func (d *proxyStdioDispatcher) SessionStarted(sess *daemon.Session, write func([]byte) error) {
	d.mu.Lock()
	d.writers[sess.ID] = write
	d.mu.Unlock()
	d.sessions.Add(1)
}

func (d *proxyStdioDispatcher) Dispatch(ctx context.Context, sess *daemon.Session, frame []byte) ([]byte, error) {
	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Notifications json.RawMessage `json:"notifications"`
			Meta          struct {
				CWD string `json:"cwd"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frame, &request); err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.methods = append(d.methods, request.Method)
	if request.Method == "tools/call" {
		d.callCWD = request.Params.Meta.CWD
	}
	write := d.writers[sess.ID]
	d.mu.Unlock()
	if len(request.ID) == 0 {
		return nil, nil
	}
	var result any = map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}
	switch request.Method {
	case "initialize":
		result = map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
			"serverInfo":      map[string]any{"name": "gortex-test", "version": "test"},
		}
	case "server/discover":
		result = map[string]any{
			"supportedVersions": []string{"2026-07-28"},
			"capabilities":      map[string]any{"tools": map[string]any{"listChanged": true}},
			"serverInfo":        map[string]any{"name": "gortex-test", "version": "test"},
		}
	case "subscriptions/listen":
		filter := request.Params.Notifications
		if len(filter) == 0 {
			filter = json.RawMessage(`{}`)
		}
		ack, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "notifications/subscriptions/acknowledged",
			"params": map[string]any{
				"_meta":         map[string]json.RawMessage{"io.modelcontextprotocol/subscriptionId": request.ID},
				"notifications": filter,
			},
		})
		if err != nil {
			return nil, err
		}
		if write != nil {
			if err := write(ack); err != nil {
				return nil, err
			}
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
}

func (d *proxyStdioDispatcher) lastCallCWD() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.callCWD
}

func (d *proxyStdioDispatcher) snapshot() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.methods...)
}

// proxyStdioDaemon is one daemon process lifetime on the shared socket.
type proxyStdioDaemon struct {
	server     *daemon.Server
	done       <-chan error
	dispatcher *proxyStdioDispatcher
	stopOnce   sync.Once
}

func startProxyStdioDaemon(t *testing.T, socket string) *proxyStdioDaemon {
	t.Helper()
	dispatcher := newProxyStdioDispatcher()
	server, done := startProxyRestartDaemon(t, socket, dispatcher)
	d := &proxyStdioDaemon{server: server, done: done, dispatcher: dispatcher}
	t.Cleanup(func() { d.stop(t) })
	return d
}

func (d *proxyStdioDaemon) stop(t *testing.T) {
	t.Helper()
	d.stopOnce.Do(func() { stopProxyRestartDaemon(t, d.server, d.done) })
}

// waitSession waits until the proxy holds an MCP connection to this daemon.
func (d *proxyStdioDaemon) waitSession(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(proxyStdioDriverWait)
	for d.dispatcher.sessions.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the proxy never connected to the daemon")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// proxyStdioDriver is a `gortex mcp` child process and its stdio.
type proxyStdioDriver struct {
	cmd       *exec.Cmd
	pid       int
	stdin     io.WriteCloser
	frames    <-chan []byte
	stderr    *lockedBuffer
	exited    chan error
	closeOnce sync.Once
	exitErr   error
}

func startProxyStdioDriver(t *testing.T, socket string) *proxyStdioDriver {
	t.Helper()
	return startProxyStdioDriverIn(t, socket, "")
}

// startProxyStdioDriverIn starts the process in dir, or in the test's own
// directory when dir is empty.
func startProxyStdioDriverIn(t *testing.T, socket, dir string) *proxyStdioDriver {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestProxyStdioHelper$")
	cmd.Env = append(os.Environ(), "GORTEX_TEST_PROXY_STDIO_SOCKET="+socket)
	cmd.Dir = dir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	d := &proxyStdioDriver{cmd: cmd, stdin: stdin, stderr: &lockedBuffer{}, exited: make(chan error, 1)}
	cmd.Stderr = d.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	d.pid = cmd.Process.Pid
	d.frames = testFrameChannel(stdout)
	go func() { d.exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = d.close(t)
		if t.Failed() {
			t.Logf("gortex mcp stderr:\n%s", d.stderr.String())
		}
	})
	return d
}

func (d *proxyStdioDriver) send(t *testing.T, frame string) {
	t.Helper()
	if _, err := io.WriteString(d.stdin, frame+"\n"); err != nil {
		t.Fatalf("write to gortex mcp: %v", err)
	}
}

// next returns the next frame the proxy writes, failing when it exits first
// or nothing arrives within wait.
func (d *proxyStdioDriver) next(t *testing.T, wait time.Duration) []byte {
	t.Helper()
	select {
	case frame, ok := <-d.frames:
		if !ok {
			t.Fatalf("gortex mcp closed stdout")
		}
		return frame
	case err := <-d.exited:
		d.exited <- err
		t.Fatalf("gortex mcp exited: %v", err)
	case <-time.After(wait):
		t.Fatalf("no frame from gortex mcp within %s", wait)
	}
	return nil
}

// requireAlive fails when the proxy process has exited or was replaced.
func (d *proxyStdioDriver) requireAlive(t *testing.T) {
	t.Helper()
	select {
	case err := <-d.exited:
		d.exited <- err
		t.Fatalf("gortex mcp exited: %v", err)
	default:
	}
	if d.cmd.Process.Pid != d.pid {
		t.Fatalf("gortex mcp pid changed from %d to %d", d.pid, d.cmd.Process.Pid)
	}
}

// close ends the session the way a host does, by closing stdin, and returns
// the process's exit error.
func (d *proxyStdioDriver) close(t *testing.T) error {
	t.Helper()
	d.closeOnce.Do(func() {
		_ = d.stdin.Close()
		select {
		case d.exitErr = <-d.exited:
		case <-time.After(proxyStdioDriverWait):
			_ = d.cmd.Process.Kill()
			d.exitErr = <-d.exited
			t.Errorf("gortex mcp did not exit after stdin closed")
		}
	})
	return d.exitErr
}

func proxyStdioSocket(t *testing.T) string {
	t.Helper()
	testenv.Sandbox(t)
	return filepath.Join(testenv.ShortTempDir(t), "s")
}

func requireProxyStdioMethodsBefore(t *testing.T, methods []string, first []string, then string) {
	t.Helper()
	at := -1
	for i, method := range methods {
		if method == then {
			at = i
			break
		}
	}
	if at < len(first) {
		t.Fatalf("daemon methods = %v, want %v before %s", methods, first, then)
	}
	for i, want := range first {
		if methods[i] != want {
			t.Fatalf("daemon methods = %v, want %v before %s", methods, first, then)
		}
	}
}

// A daemon restart under a live session: the same process keeps the host's
// stdio, tells it about the reset (the reset message, then tools/list_changed)
// and serves the next read from the new daemon, which got the host's
// initialize first.
func TestProxyStdioSurvivesDaemonRestart(t *testing.T) {
	socket := proxyStdioSocket(t)
	first := startProxyStdioDaemon(t, socket)
	driver := startProxyStdioDriver(t, socket)
	first.waitSession(t)

	driver.send(t, testMCPInitialize)
	requireTestResult(t, driver.next(t, proxyStdioDriverWait), "1")
	driver.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	driver.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
	requireTestResult(t, driver.next(t, proxyStdioDriverWait), "2")

	first.stop(t)
	restarted := time.Now()
	second := startProxyStdioDaemon(t, socket)
	reset := driver.next(t, proxyStdioDriverWait)
	if !jsonFrameMethod(reset, "notifications/message") || !bytes.Contains(reset, []byte("gortex_session_reset")) {
		t.Fatalf("first frame after the restart = %s, want the session reset message", reset)
	}
	if got := driver.next(t, proxyStdioDriverWait); !jsonFrameMethod(got, "notifications/tools/list_changed") {
		t.Fatalf("second frame after the restart = %s, want tools/list_changed", got)
	}
	t.Logf("restart reported to the host %s after the new daemon listened", time.Since(restarted))
	driver.requireAlive(t)

	driver.send(t, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
	requireTestResult(t, driver.next(t, proxyStdioDriverWait), "3")
	requireProxyStdioMethodsBefore(t, second.dispatcher.snapshot(), []string{"initialize", "notifications/initialized"}, "tools/call")
	driver.requireAlive(t)
	if err := driver.close(t); err != nil {
		t.Fatalf("gortex mcp exit after stdin closed = %v, want success", err)
	}
}

// With no daemon and autostart off the proxy still answers the host's
// initialize at once, answers tool calls with -32098 telling it to start the
// daemon, and stays up. A daemon that starts listening later is picked up:
// the host is told to re-read the list, and the next call succeeds.
func TestProxyStdioStoppedDaemonThenDelayedListen(t *testing.T) {
	socket := proxyStdioSocket(t)
	driver := startProxyStdioDriver(t, socket)

	sent := time.Now()
	driver.send(t, testMCPInitialize)
	requireTestColdInitialize(t, driver.next(t, testMCPColdWait))
	t.Logf("cold initialize answered %s after it was sent", time.Since(sent))
	driver.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	driver.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
	data := requireTestError(t, driver.next(t, proxyStdioDriverWait), "2", proxyDaemonUnavailableCode)
	if data["daemon_state"] != "stopped" || data["required_action"] != "start_daemon" || data["retryable"] != true {
		t.Fatalf("stopped-daemon -32098 data = %v", data)
	}
	driver.send(t, `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	requireTestResult(t, driver.next(t, proxyStdioDriverWait), "3")
	driver.requireAlive(t)

	started := time.Now()
	later := startProxyStdioDaemon(t, socket)
	if got := driver.next(t, proxyStdioDriverWait); !jsonFrameMethod(got, "notifications/tools/list_changed") {
		t.Fatalf("frame after the daemon started = %s, want tools/list_changed", got)
	}
	t.Logf("daemon picked up %s after it started listening", time.Since(started))
	driver.send(t, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
	requireTestResult(t, driver.next(t, proxyStdioDriverWait), "4")
	requireProxyStdioMethodsBefore(t, later.dispatcher.snapshot(), []string{"initialize", "notifications/initialized"}, "tools/call")
	driver.requireAlive(t)
	if err := driver.close(t); err != nil {
		t.Fatalf("gortex mcp exit after stdin closed = %v, want success", err)
	}
}

// A 2026-07-28 session across a daemon restart: the new daemon gets the
// host's server/discover and its listen under the host's own id; the host's
// stream continues with tools/list_changed tagged with its subscription id
// and no notifications/message, and the next read succeeds.
func TestProxyStdioModernSessionSurvivesDaemonRestart(t *testing.T) {
	socket := proxyStdioSocket(t)
	first := startProxyStdioDaemon(t, socket)
	driver := startProxyStdioDriver(t, socket)
	first.waitSession(t)

	driver.send(t, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{`+testModernMeta+`}}`)
	requireTestResult(t, driver.next(t, proxyStdioDriverWait), "1")
	driver.send(t, testListenFrame(`"L"`, `{"toolsListChanged":true}`))
	ack := driver.next(t, proxyStdioDriverWait)
	if peekFrameMethod(ack) != "notifications/subscriptions/acknowledged" || testSubscriptionID(t, ack) != `"L"` {
		t.Fatalf("listen answer = %s, want the acknowledgement tagged L", ack)
	}
	read := func(id string) string {
		return `{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"},` + testModernMeta + `}}`
	}
	driver.send(t, read("2"))
	requireTestResult(t, driver.next(t, proxyStdioDriverWait), "2")

	first.stop(t)
	restarted := time.Now()
	second := startProxyStdioDaemon(t, socket)
	changed := driver.next(t, proxyStdioDriverWait)
	if peekFrameMethod(changed) != "notifications/tools/list_changed" || testSubscriptionID(t, changed) != `"L"` {
		t.Fatalf("first frame after the restart = %s, want tools/list_changed tagged L", changed)
	}
	t.Logf("restart reported to the host %s after the new daemon listened", time.Since(restarted))
	driver.send(t, read("3"))
	// The result is the next frame: no notifications/message came first.
	requireTestResult(t, driver.next(t, proxyStdioDriverWait), "3")
	requireProxyStdioMethodsBefore(t, second.dispatcher.snapshot(), []string{"server/discover", "subscriptions/listen"}, "tools/call")
	driver.requireAlive(t)
	if err := driver.close(t); err != nil {
		t.Fatalf("gortex mcp exit after stdin closed = %v, want success", err)
	}
}
