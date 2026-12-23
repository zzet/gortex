package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/semantic/lsp"
	"github.com/zzet/gortex/internal/testenv"
)

// testMCPColdWait bounds a reply that needs the cold-start catalogue, whose
// first build registers every tool on a storeless server.
const testMCPColdWait = 20 * time.Second

const testMCPInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"cold-test","version":"1"},"capabilities":{}}}`

// testMCPSession drives runMCP over in-memory stdio.
type testMCPSession struct {
	stdin     *io.PipeWriter
	frames    <-chan []byte
	stderr    *lockedBuffer
	done      chan error
	closeOnce sync.Once
	err       error
}

// startTestMCP runs runMCP on its own goroutine with the proxy's stdio
// replaced by pipes. Closing stdin ends the session; cleanup does that and
// waits for runMCP to return.
func startTestMCP(t *testing.T) *testMCPSession {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	session := &testMCPSession{
		stdin:  stdinW,
		frames: testFrameChannel(stdoutR),
		stderr: &lockedBuffer{},
		done:   make(chan error, 1),
	}
	oldStdio := proxyStdio
	proxyStdio = func() (io.Reader, io.Writer, io.Writer) { return stdinR, stdoutW, session.stderr }
	t.Cleanup(func() { proxyStdio = oldStdio })
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	go func() {
		err := runMCP(cmd, nil)
		_ = stdoutW.Close()
		session.done <- err
	}()
	t.Cleanup(func() { _ = session.close(t) })
	return session
}

func (s *testMCPSession) send(t *testing.T, frame string) {
	t.Helper()
	mustWriteTestFrame(t, s.stdin, []byte(frame+"\n"))
}

func (s *testMCPSession) next(t *testing.T, wait time.Duration) []byte {
	t.Helper()
	select {
	case frame, ok := <-s.frames:
		if !ok {
			t.Fatalf("runMCP closed stdout; stderr:\n%s", s.stderr.String())
		}
		return frame
	case <-time.After(wait):
		t.Fatalf("no frame from runMCP within %s; stderr:\n%s", wait, s.stderr.String())
		return nil
	}
}

// close ends the session by closing stdin and returns runMCP's result.
func (s *testMCPSession) close(t *testing.T) error {
	t.Helper()
	s.closeOnce.Do(func() {
		_ = s.stdin.Close()
		select {
		case s.err = <-s.done:
		case <-time.After(10 * time.Second):
			s.err = errors.New("runMCP did not return after stdin closed")
			t.Error(s.err)
		}
	})
	return s.err
}

// stubEmbeddedMCP replaces the embedded server and counts its starts.
func stubEmbeddedMCP(t *testing.T) *atomic.Int32 {
	t.Helper()
	var starts atomic.Int32
	old := runEmbeddedMCP
	runEmbeddedMCP = func(*cobra.Command, *zap.Logger, embeddedMCPStart) error {
		starts.Add(1)
		return nil
	}
	t.Cleanup(func() { runEmbeddedMCP = old })
	return &starts
}

func writeTestGlobalConfig(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// testMCPError returns the error message and data of a JSON-RPC error frame
// for id with code.
func testMCPError(t *testing.T, frame []byte, id string, code int) (string, map[string]any) {
	t.Helper()
	data := requireTestError(t, frame, id, code)
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil {
		t.Fatal(err)
	}
	return envelope.Error.Message, data
}

// requireTestColdInitialize checks a cold-start initialize answer: the
// client's version echoed and the instructions saying the daemon was not
// there yet.
func requireTestColdInitialize(t *testing.T, frame []byte) {
	t.Helper()
	result := testResultObject(t, frame, "1")
	var version string
	if err := json.Unmarshal(result["protocolVersion"], &version); err != nil || version != "2025-03-26" {
		t.Fatalf("cold initialize protocolVersion = %s, want the client's 2025-03-26", result["protocolVersion"])
	}
	var instructions string
	if err := json.Unmarshal(result["instructions"], &instructions); err != nil || !strings.Contains(instructions, "-32098") {
		t.Fatalf("cold initialize instructions do not describe the missing daemon: %q", instructions)
	}
}

// A launch that may not run the embedded server, with no daemon and
// autostart off, relays at once: the host gets the cold handshake and a
// -32098 that tells it to start the daemon, and no embedded store is made.
// A repository .gortex.yaml cannot enable the embedded server.
func TestRunMCPDefaultDenyIgnoresRepoConfig(t *testing.T) {
	testenv.Sandbox(t)
	stubUnavailableMCPDaemon(t)
	tmp := redirectTempRoot(t)
	embedded := stubEmbeddedMCP(t)

	repoConfig := filepath.Join(t.TempDir(), ".gortex.yaml")
	if err := os.WriteFile(repoConfig, []byte("mcp:\n  allow_embedded: true\n"), 0o600); err != nil {
		t.Fatalf("write repo config: %v", err)
	}
	cfgFile = repoConfig

	session := startTestMCP(t)
	session.send(t, testMCPInitialize)
	requireTestColdInitialize(t, session.next(t, testMCPColdWait))
	session.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search","arguments":{"query":"x"}}}`)
	message, data := testMCPError(t, session.next(t, testMCPColdWait), "2", proxyDaemonUnavailableCode)
	if data["retryable"] != true || data["daemon_state"] != "stopped" || data["required_action"] != "start_daemon" {
		t.Fatalf("stopped-daemon -32098 data = %v", data)
	}
	if !strings.Contains(message, "gortex daemon start") {
		t.Fatalf("-32098 message %q does not name the start command", message)
	}
	if err := session.close(t); err != nil {
		t.Fatalf("runMCP after stdin EOF = %v, want nil", err)
	}
	if embedded.Load() != 0 {
		t.Fatal("a repository config enabled the embedded server")
	}
	if matches, _ := filepath.Glob(filepath.Join(tmp, embeddedStoreDirPattern)); len(matches) != 0 {
		t.Fatalf("default-deny launch allocated an embedded store: %v", matches)
	}
}

// --proxy never selects the embedded server, even when the machine allows it:
// it relays without a daemon instead of exiting.
func TestRunMCPForceProxyEntersColdStartRelay(t *testing.T) {
	dirs := testenv.Sandbox(t)
	stubUnavailableMCPDaemon(t)
	embedded := stubEmbeddedMCP(t)
	mcpForceProxy = true
	writeTestGlobalConfig(t, filepath.Join(dirs.Config, "gortex", "config.yaml"), "mcp:\n  allow_embedded: true\n")

	session := startTestMCP(t)
	session.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"x"}}}`)
	data := requireTestError(t, session.next(t, testMCPColdWait), "1", proxyDaemonUnavailableCode)
	if data["retryable"] != true {
		t.Fatalf("-32098 data = %v, want retryable", data)
	}
	if err := session.close(t); err != nil {
		t.Fatalf("runMCP after stdin EOF = %v, want nil", err)
	}
	if embedded.Load() != 0 {
		t.Fatal("--proxy started the embedded server")
	}
}

// The stale-daemon handoff runs off stdin: while stopping the old daemon
// blocks, the host's initialize is answered from the cold catalogue and no
// connect attempt is made. The dialer starts once the handoff returns.
func TestRunMCPHandoffDoesNotBlockInitialize(t *testing.T) {
	testenv.Sandbox(t)
	stubUnavailableMCPDaemon(t)
	isolateSpawnLock(t)
	t.Cleanup(restoreSeams)
	t.Setenv("GORTEX_AUTOSTART", "1")
	withFastDialRetry(t, time.Second)
	stubEmbeddedMCP(t)

	var alive atomic.Bool
	alive.Store(true)
	stopEntered, releaseStop := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseStop) }) }
	t.Cleanup(release)
	binaryVersion = func() string { return "v0.64.12" }
	isDaemonRunning = func() bool { return alive.Load() }
	runningDaemonInfo = func() daemonIdentity {
		if !alive.Load() {
			return daemonIdentity{err: daemon.ErrDaemonUnavailable}
		}
		return daemonIdentity{version: "v0.64.10", protocol: daemon.ProtocolVersion, protocolKnown: true}
	}
	serviceActive = func() bool { return false }
	stopStaleDaemon = func(daemonIdentity) error {
		close(stopEntered)
		<-releaseStop
		alive.Store(false)
		return nil
	}
	var spawns atomic.Int32
	spawnDaemon = func() error {
		spawns.Add(1)
		return errors.New("no daemon is spawned in this test")
	}
	var dials atomic.Int32
	dialDaemon = func(daemon.Handshake) (*daemon.Client, error) {
		dials.Add(1)
		return nil, daemon.ErrDaemonUnavailable
	}

	session := startTestMCP(t)
	sent := time.Now()
	session.send(t, testMCPInitialize)
	select {
	case <-stopEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the handoff never started stopping the old daemon")
	}
	requireTestColdInitialize(t, session.next(t, testMCPColdWait))
	t.Logf("cold initialize answered %s after it was sent, while the handoff was blocked", time.Since(sent))
	session.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search","arguments":{"query":"x"}}}`)
	data := requireTestError(t, session.next(t, testMCPColdWait), "2", proxyDaemonUnavailableCode)
	if data["daemon_state"] != "starting" {
		t.Fatalf("daemon_state during the handoff = %v, want starting", data["daemon_state"])
	}
	if got := dials.Load(); got != 0 {
		t.Fatalf("the dialer made %d attempts before the handoff returned", got)
	}
	// The host closes stdin mid-handoff, after the old daemon was told to
	// stop and before a replacement was started. runMCP must finish the
	// handoff before it returns, or no daemon would be left.
	closed := make(chan error, 1)
	go func() { closed <- session.close(t) }()
	select {
	case err := <-closed:
		t.Fatalf("runMCP returned (%v) while the handoff was still stopping the old daemon", err)
	case <-time.After(200 * time.Millisecond):
	}
	release()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("runMCP after stdin EOF = %v, want nil", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("runMCP did not return after the handoff finished")
	}
	if spawns.Load() == 0 {
		t.Fatal("runMCP returned before the handoff started the replacement")
	}
}

// An embedded opt-in whose config lies inside the tree it would serve is
// refused, and the launch relays without a daemon instead of exiting.
func TestRunMCPEmbeddedRefusedByInRepoConfigEntersColdRelay(t *testing.T) {
	testenv.Sandbox(t)
	stubUnavailableMCPDaemon(t)
	embedded := stubEmbeddedMCP(t)
	t.Cleanup(func() { lsp.IgnoreTrustEnvironment(false) })

	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(repo, ".cfg"))
	globalPath := config.DefaultGlobalConfigPath()
	if !strings.HasPrefix(globalPath, repo) {
		t.Skipf("config dir %q does not follow XDG_CONFIG_HOME on this platform", globalPath)
	}
	writeTestGlobalConfig(t, globalPath, "mcp:\n  allow_embedded: true\n")
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	useAccountHome(t, home)
	t.Chdir(volumeRoot(home))
	t.Setenv("PWD", repo)

	session := startTestMCP(t)
	session.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"x"}}}`)
	data := requireTestError(t, session.next(t, testMCPColdWait), "1", proxyDaemonUnavailableCode)
	if data["required_action"] != "start_daemon" {
		t.Fatalf("-32098 data = %v, want required_action start_daemon", data)
	}
	if err := session.close(t); err != nil {
		t.Fatalf("runMCP after stdin EOF = %v, want nil", err)
	}
	if embedded.Load() != 0 {
		t.Fatal("an in-repository config started the embedded server")
	}
	if _, statErr := os.Stat(filepath.Join(repo, ".gortex")); !os.IsNotExist(statErr) {
		t.Fatalf("refused launch created repository state: %v", statErr)
	}
}

// Guard: with the machine-global opt-in and no daemon, the launch still
// selects the embedded server rather than the cold relay.
func TestRunMCPEmbeddedOptInStillFallsBack(t *testing.T) {
	dirs := testenv.Sandbox(t)
	stubUnavailableMCPDaemon(t)
	embedded := stubEmbeddedMCP(t)
	t.Cleanup(func() { lsp.IgnoreTrustEnvironment(false) })
	writeTestGlobalConfig(t, filepath.Join(dirs.Config, "gortex", "config.yaml"), "mcp:\n  allow_embedded: true\n")
	t.Chdir(t.TempDir())
	// A cold relay would read this empty stdin and return at once.
	oldStdio := proxyStdio
	proxyStdio = func() (io.Reader, io.Writer, io.Writer) { return strings.NewReader(""), io.Discard, io.Discard }
	t.Cleanup(func() { proxyStdio = oldStdio })

	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	if err := runMCP(cmd, nil); err != nil {
		t.Fatalf("runMCP = %v", err)
	}
	if embedded.Load() != 1 {
		t.Fatalf("embedded server starts = %d, want 1", embedded.Load())
	}
}

// requireTestMCPMismatchRelay runs runMCP over in-memory stdio and checks that
// a launch that may not run the embedded server keeps relaying when the
// daemon is incompatible: once the relay reports the mismatch on stderr, a
// tool call gets the non-retryable -32098 naming wantAction, and the process
// exits only when stdin closes.
func requireTestMCPMismatchRelay(t *testing.T, wantAction string, wantInMessage ...string) {
	t.Helper()
	session := startTestMCP(t)
	deadline := time.Now().Add(testMCPColdWait)
	for !strings.Contains(session.stderr.String(), "is incompatible with this binary") {
		if time.Now().After(deadline) {
			t.Fatalf("the relay never entered the mismatch state; stderr:\n%s", session.stderr.String())
		}
		time.Sleep(time.Millisecond)
	}
	session.send(t, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"search","arguments":{"query":"x"}}}`)
	message, data := testMCPError(t, session.next(t, testMCPColdWait), "7", proxyDaemonUnavailableCode)
	if data["retryable"] != false || data["cause"] != "version_mismatch" || data["daemon_state"] != "incompatible" {
		t.Fatalf("mismatch -32098 data = %v", data)
	}
	if wantAction != "" && data["required_action"] != wantAction {
		t.Fatalf("required_action = %v, want %s (data %v)", data["required_action"], wantAction, data)
	}
	for _, want := range wantInMessage {
		if !strings.Contains(session.stderr.String(), want) {
			t.Fatalf("mismatch stderr %q missing %q", session.stderr.String(), want)
		}
		if !strings.Contains(message, want) {
			t.Fatalf("mismatch message %q missing %q", message, want)
		}
	}
	if err := session.close(t); err != nil {
		t.Fatalf("runMCP after stdin EOF = %v, want nil", err)
	}
}

// autostartRetryMCP is a runMCP session with autostart on, short retry
// timings and a fake daemon: isDaemonRunning reports alive, and each dial
// while alive connects a new piped daemon that answers every request with
// its own name.
type autostartRetryMCP struct {
	session *testMCPSession
	alive   atomic.Bool
	spawns  atomic.Int32
	checks  atomic.Int32
	dials   atomic.Int32
	daemons chan *testProxyDaemon
}

func startAutostartRetryMCP(t *testing.T, alive bool, spawn func(*autostartRetryMCP) error) *autostartRetryMCP {
	t.Helper()
	testenv.Sandbox(t)
	stubUnavailableMCPDaemon(t)
	isolateSpawnLock(t)
	t.Cleanup(restoreSeams)
	t.Setenv("GORTEX_AUTOSTART", "1")
	withFastDialRetry(t, time.Second)
	stubEmbeddedMCP(t)
	oldTimings, oldRetry := proxySessionTimings, mcpAutostartRetry
	t.Cleanup(func() { proxySessionTimings, mcpAutostartRetry = oldTimings, oldRetry })

	m := &autostartRetryMCP{daemons: make(chan *testProxyDaemon, 8)}
	m.alive.Store(alive)
	proxySessionTimings = func() proxyTimings {
		timings := defaultProxyTimings()
		timings.backoffMin, timings.backoffMax = time.Millisecond, 5*time.Millisecond
		timings.ensureAfter, timings.ensureEvery = 20*time.Millisecond, 20*time.Millisecond
		return timings
	}
	mcpAutostartRetry = func() proxyEnsureOutcome {
		outcome := oldRetry()
		m.checks.Add(1)
		return outcome
	}
	binaryVersion = func() string { return "v0.64.14" }
	isDaemonRunning = func() bool { return m.alive.Load() }
	runningDaemonInfo = func() daemonIdentity {
		return daemonIdentity{version: "v0.64.14", protocol: daemon.ProtocolVersion, protocolKnown: true}
	}
	serviceActive = func() bool { return false }
	serviceConfigured = func() bool { return false }
	stopIntentActive = func() bool { return false }
	spawnDaemon = func() error {
		m.spawns.Add(1)
		return spawn(m)
	}
	dialDaemon = func(daemon.Handshake) (*daemon.Client, error) {
		if !m.alive.Load() {
			return nil, daemon.ErrDaemonUnavailable
		}
		name := fmt.Sprintf("daemon-%d", m.dials.Add(1))
		client, fake := newTestProxyDaemon(t, name)
		go answerAsTestDaemon(fake, name)
		m.daemons <- fake
		return client, nil
	}
	m.session = startTestMCP(t)
	return m
}

// answerAsTestDaemon answers every request the proxy sends with a result
// naming the daemon, until the connection closes.
func answerAsTestDaemon(d *testProxyDaemon, name string) {
	for frame := range d.frames {
		var envelope struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(frame, &envelope) != nil || len(envelope.ID) == 0 || envelope.Method == "" {
			continue
		}
		result := `{"content":[{"type":"text","text":"` + name + `"}]}`
		if envelope.Method == "initialize" {
			result = `{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"` + name + `"}}`
		}
		reply := `{"jsonrpc":"2.0","id":` + string(envelope.ID) + `,"result":` + result + "}\n"
		if _, err := d.conn.Write([]byte(reply)); err != nil {
			return
		}
	}
}

// initialize opens the host session, whichever answers it.
func (m *autostartRetryMCP) initialize(t *testing.T) {
	t.Helper()
	m.session.send(t, testMCPInitialize)
	for {
		frame := m.session.next(t, testMCPColdWait)
		if testFrameHasID(frame, "1") {
			requireTestResult(t, frame, "1")
			return
		}
	}
}

// callUntilServed sends a tools/call until a daemon answers it, and returns
// the name of the daemon that did. Notifications are skipped, and -32098
// and -32097 replies retried: a call sent as the daemon crashes is in flight
// when the connection drops, and a new instance answers it -32097.
func (m *autostartRetryMCP) callUntilServed(t *testing.T, firstID int) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for id := firstID; time.Now().Before(deadline); id++ {
		want := fmt.Sprint(id)
		m.session.send(t, `{"jsonrpc":"2.0","id":`+want+`,"method":"tools/call","params":{"name":"search","arguments":{"query":"x"}}}`)
		for {
			frame := m.session.next(t, testMCPColdWait)
			if !testFrameHasID(frame, want) {
				continue
			}
			decoded := decodeTestFrame(t, frame)
			if decoded.Error == nil {
				// The first result after a restart also carries the reset
				// note; the daemon's own text comes first.
				texts := testResultTexts(t, frame)
				if len(texts) == 0 {
					t.Fatalf("result = %s, want a text naming the daemon", frame)
				}
				return texts[0]
			}
			if decoded.Error.Code != proxyDaemonUnavailableCode && decoded.Error.Code != proxySessionResetCode {
				t.Fatalf("tools/call = %s, want a result, -32098 or -32097", frame)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no daemon served a call within 5s (spawns %d, checks %d); stderr:\n%s", m.spawns.Load(), m.checks.Load(), m.session.stderr.String())
	return ""
}

// The proxy starts the daemon again itself, under the same autostart check
// as at startup: after a start that never brought a daemon up, and after
// the daemon it was connected to crashed.
func TestRunMCPRetriesAutostartAfterFailedStartOrCrash(t *testing.T) {
	t.Run("first start never came up", func(t *testing.T) {
		m := startAutostartRetryMCP(t, false, func(m *autostartRetryMCP) error {
			if m.spawns.Load() > 1 {
				m.alive.Store(true)
			}
			return nil
		})
		m.initialize(t)
		if got := m.callUntilServed(t, 2); got != "daemon-1" {
			t.Fatalf("served by %q, want the daemon the retry started", got)
		}
		if got := m.spawns.Load(); got != 2 {
			t.Fatalf("spawns = %d, want the startup spawn and one retry", got)
		}
	})

	t.Run("daemon crashed", func(t *testing.T) {
		m := startAutostartRetryMCP(t, true, func(m *autostartRetryMCP) error {
			m.alive.Store(true)
			return nil
		})
		m.initialize(t)
		if got := m.callUntilServed(t, 2); got != "daemon-1" {
			t.Fatalf("served by %q before the crash, want daemon-1", got)
		}
		m.alive.Store(false)
		(<-m.daemons).stop()
		if got := m.callUntilServed(t, 100); got != "daemon-2" {
			t.Fatalf("served by %q after the crash, want the daemon the retry started", got)
		}
		if got := m.spawns.Load(); got != 1 {
			t.Fatalf("spawns = %d, want one, by the retry", got)
		}
	})
}

// The retry never starts a daemon the user stopped, one a service unit owns,
// or one whose start failed within the spawn cooldown; with a stop intent
// the host is told to start the daemon.
func TestRunMCPAutostartRetryHonoursStopIntentServiceUnitAndCooldown(t *testing.T) {
	for _, tc := range []struct {
		name        string
		before      func()
		startNeeded bool
	}{
		{name: "stop intent", before: func() { stopIntentActive = func() bool { return true } }, startNeeded: true},
		{name: "service unit", before: func() { serviceConfigured = func() bool { return true } }},
		{name: "spawn cooldown", before: stampSpawnFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := startAutostartRetryMCP(t, true, func(*autostartRetryMCP) error {
				return errors.New("the retry must not spawn here")
			})
			m.initialize(t)
			if got := m.callUntilServed(t, 2); got != "daemon-1" {
				t.Fatalf("served by %q, want daemon-1", got)
			}
			tc.before()
			m.alive.Store(false)
			(<-m.daemons).stop()
			checks := m.checks.Load()
			waitForTestCount(t, &m.checks, checks+3)
			if got := m.spawns.Load(); got != 0 {
				t.Fatalf("spawns = %d after %d retries, want none", got, m.checks.Load()-checks)
			}
			m.session.send(t, `{"jsonrpc":"2.0","id":50,"method":"tools/call","params":{"name":"search","arguments":{"query":"x"}}}`)
			var data map[string]any
			for {
				frame := m.session.next(t, testMCPColdWait)
				if testFrameHasID(frame, "50") {
					data = requireTestError(t, frame, "50", proxyDaemonUnavailableCode)
					break
				}
			}
			if gotStart := data["required_action"] == "start_daemon"; gotStart != tc.startNeeded {
				t.Fatalf("required_action = %v, want start_daemon only with a stop intent", data["required_action"])
			}
		})
	}
}
