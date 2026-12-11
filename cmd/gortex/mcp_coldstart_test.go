package main

import (
	"encoding/json"
	"errors"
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
	spawnDaemon = func() error { return errors.New("no daemon is spawned in this test") }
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
	release()
	waitForTestCount(t, &dials, 1)
	if err := session.close(t); err != nil {
		t.Fatalf("runMCP after stdin EOF = %v, want nil", err)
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
		if !strings.Contains(message, want) {
			t.Fatalf("mismatch message %q missing %q", message, want)
		}
	}
	if err := session.close(t); err != nil {
		t.Fatalf("runMCP after stdin EOF = %v, want nil", err)
	}
}
