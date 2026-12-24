package main

import (
	"bufio"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/testenv"
)

// This is a real rejected handshake, including availability probes that close
// before sending a frame. It never starts or touches a user daemon.
func serveMismatchAck(t *testing.T, ack daemon.HandshakeAck) string {
	t.Helper()
	socket := filepath.Join(testenv.ShortTempDir(t), "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	active := make(map[net.Conn]struct{})
	var conns sync.WaitGroup
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			active[c] = struct{}{}
			mu.Unlock()
			conns.Add(1)
			go func() {
				defer conns.Done()
				defer func() { _ = c.Close(); mu.Lock(); delete(active, c); mu.Unlock() }()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := bufio.NewReader(c).ReadBytes('\n'); err == nil {
					_ = daemon.WriteJSONLine(c, ack)
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		<-stopped
		mu.Lock()
		for c := range active {
			_ = c.Close()
		}
		mu.Unlock()
		conns.Wait()
	})
	return socket
}

func TestRunMCPMismatchNeverCreatesEmbeddedStore(t *testing.T) {
	zero, two := 0, daemon.ProtocolVersion+1
	for _, tc := range []struct {
		name             string
		protocol         *int
		version, message string
		action           string
	}{
		{"older", &zero, "v0.64.10", "daemon expects protocol 0, client sent 1", "restart_daemon"},
		{"legacy", nil, "", "daemon expects protocol 0, client sent 1", "restart_daemon"},
		{"newer protocol", &two, "v0.64.10", "daemon expects protocol 2, client sent 1", "restart_mcp_host"},
		{"newer release", &zero, "v0.64.13", "daemon expects protocol 0, client sent 1", "restart_daemon"},
	} {
		for _, allow := range []bool{false, true} {
			name := tc.name + "/deny"
			if allow {
				name = tc.name + "/allow"
			}
			t.Run(name, func(t *testing.T) {
				testenv.Sandbox(t)
				tmp := redirectTempRoot(t)
				repo := filepath.Join(tmp, "repo")
				if err := os.Mkdir(repo, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(repo, "example.go"), []byte("package example\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Chdir(repo)
				stubUnavailableMCPDaemon(t)
				t.Cleanup(restoreSeams)
				if strings.HasPrefix(tc.name, "newer") {
					t.Setenv("GORTEX_AUTOSTART", "1")
				}
				stops, spawns := 0, 0
				stopStaleDaemon = func(daemonIdentity) error {
					stops++
					return errors.New("unexpected replacement stop")
				}
				spawnDaemon = func() error {
					spawns++
					return errors.New("unexpected replacement spawn")
				}
				binaryVersion = func() string { return "v0.64.12" }
				isDaemonRunning = daemon.IsRunning
				runningDaemonInfo = dialRunningDaemonIdentity
				probeDaemonAvailability = daemon.ProbeAvailability
				socket := serveMismatchAck(t, daemon.HandshakeAck{ErrorCode: daemon.ErrProtocolMismatch, ErrorMsg: tc.message, DaemonVersion: tc.version, DaemonProtocol: tc.protocol})
				t.Setenv("GORTEX_DAEMON_SOCKET", socket)
				path := config.DefaultGlobalConfigPath()
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				value := "false"
				if allow {
					value = "true"
				}
				if err := os.WriteFile(path, []byte("mcp:\n  allow_embedded: "+value+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if allow {
					cmd := &cobra.Command{}
					cmd.SetContext(t.Context())
					err := runMCP(cmd, nil)
					if !errors.Is(err, daemon.ErrProtocolVersionMismatch) {
						t.Fatalf("runMCP = %v", err)
					}
					for _, want := range []string{"protocol", "CLI v0.64.12", "daemon "} {
						if !strings.Contains(err.Error(), want) {
							t.Fatalf("diagnostic %q missing %q", err, want)
						}
					}
				} else {
					// Without the embedded opt-in the host has been told the
					// server is up: it gets the mismatch answer, not an exit.
					remedy := "reload the service definition"
					if tc.action == "restart_mcp_host" {
						remedy = "restart the MCP host"
					}
					requireTestMCPMismatchRelay(t, tc.action, "protocol", "v0.64.12", "daemon ", remedy)
				}
				if stops != 0 || spawns != 0 || !daemon.IsRunningAt(socket) {
					t.Fatalf("refusal disturbed running daemon: stops=%d spawns=%d", stops, spawns)
				}
				matches, globErr := filepath.Glob(filepath.Join(tmp, embeddedStoreDirPattern))
				if globErr != nil || len(matches) != 0 {
					t.Fatalf("mismatch allocated embedded store: %v (%v)", matches, globErr)
				}
				if _, err := os.Stat(filepath.Join(repo, ".gortex")); !os.IsNotExist(err) {
					t.Fatalf("mismatch created repository state: %v", err)
				}
			})
		}
	}
}

func TestRunMCPObservedMismatchSurvivesReadyThenUnavailableProxy(t *testing.T) {
	for _, allow := range []bool{false, true} {
		name := "deny"
		if allow {
			name = "allow"
		}
		t.Run(name, func(t *testing.T) {
			testenv.Sandbox(t)
			tmp := redirectTempRoot(t)
			t.Chdir(tmp)
			stubUnavailableMCPDaemon(t)
			t.Cleanup(restoreSeams)
			zero := 0
			socket := serveMismatchAck(t, daemon.HandshakeAck{
				ErrorCode: daemon.ErrProtocolMismatch, ErrorMsg: "daemon expects protocol 0, client sent 1",
				DaemonVersion: "v0.64.10", DaemonProtocol: &zero,
			})
			_, observed := daemon.DialTo(socket, daemon.Handshake{Mode: daemon.ModeControl})
			if !errors.Is(observed, daemon.ErrProtocolVersionMismatch) {
				t.Fatalf("initial wire refusal = %v", observed)
			}
			probeDaemonAvailability = func() error { return observed }
			isDaemonRunning = func() bool { return true }
			binaryVersion = func() string { return "v0.64.12" }
			runningDaemonInfo = func() daemonIdentity {
				return daemonIdentity{version: "v0.64.12", protocol: daemon.ProtocolVersion, protocolKnown: true}
			}
			withFastDialRetry(t, 5*time.Millisecond)
			var proxyCalls atomic.Int32
			dialDaemon = func(daemon.Handshake) (*daemon.Client, error) {
				proxyCalls.Add(1)
				return nil, daemon.ErrDaemonUnavailable
			}
			path := config.DefaultGlobalConfigPath()
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			value := "false"
			if allow {
				value = "true"
			}
			if err := os.WriteFile(path, []byte("mcp:\n  allow_embedded: "+value+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if allow {
				cmd := &cobra.Command{}
				cmd.SetContext(t.Context())
				err := runMCP(cmd, nil)
				if !errors.Is(err, daemon.ErrProtocolVersionMismatch) || proxyCalls.Load() == 0 {
					t.Fatalf("ready then unavailable proxy = %v (dials %d)", err, proxyCalls.Load())
				}
			} else {
				// The probe ran before the daemon check; the daemon the check
				// found is compatible, and the dial found none. That is an
				// outage, not a mismatch: the relay answers it retryably.
				session := startTestMCP(t)
				waitForTestCount(t, &proxyCalls, 1)
				session.send(t, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"search","arguments":{"query":"x"}}}`)
				_, data := testMCPError(t, session.next(t, testMCPColdWait), "7", proxyDaemonUnavailableCode)
				if data["retryable"] != true || data["daemon_state"] == "incompatible" {
					t.Fatalf("-32098 data = %v, want the retryable outage form", data)
				}
				if err := session.close(t); err != nil {
					t.Fatalf("runMCP after stdin EOF = %v, want nil", err)
				}
				requireNoTestMCPMismatch(t, session)
			}
			matches, globErr := filepath.Glob(filepath.Join(tmp, embeddedStoreDirPattern))
			if globErr != nil || len(matches) != 0 {
				t.Fatalf("observed mismatch allocated embedded store: %v (%v)", matches, globErr)
			}
		})
	}
}

func TestRunMCPHandoffMismatchSurvivesUnavailableProxy(t *testing.T) {
	for _, initiallyCompatible := range []bool{false, true} {
		phase := "mismatch-first"
		if initiallyCompatible {
			phase = "compatible-then-mismatch-under-lock"
		}
		t.Run(phase, func(t *testing.T) {
			for _, allow := range []bool{false, true} {
				name := "deny"
				if allow {
					name = "allow"
				}
				t.Run(name, func(t *testing.T) {
					testenv.Sandbox(t)
					tmp := redirectTempRoot(t)
					t.Chdir(tmp)
					stubUnavailableMCPDaemon(t)
					t.Setenv("GORTEX_AUTOSTART", "1")
					t.Cleanup(restoreSeams)
					zero := 0
					socket := serveMismatchAck(t, daemon.HandshakeAck{ErrorCode: daemon.ErrProtocolMismatch, ErrorMsg: "daemon expects protocol 0, client sent 1", DaemonVersion: "v0.64.10", DaemonProtocol: &zero})
					_, wireErr := daemon.DialTo(socket, daemon.Handshake{Mode: daemon.ModeControl})
					old := daemonIdentityFromMismatch(wireErr)
					if !old.mismatch() {
						t.Fatalf("initial wire refusal = %v", wireErr)
					}
					probeDaemonAvailability = func() error { return nil } // actual availability is socket-only
					binaryVersion = func() string { return "v0.64.12" }
					alive, replaced := true, false
					var replacedFlag atomic.Bool
					infoCalls := 0
					stoppedMismatch := false
					isDaemonRunning = func() bool { return alive }
					runningDaemonInfo = func() daemonIdentity {
						infoCalls++
						if initiallyCompatible && infoCalls == 1 {
							return daemonIdentity{version: "v0.64.10", protocol: daemon.ProtocolVersion, protocolKnown: true}
						}
						if !alive {
							return daemonIdentity{err: daemon.ErrDaemonUnavailable}
						}
						if replaced {
							return daemonIdentity{version: "v0.64.12", protocol: daemon.ProtocolVersion, protocolKnown: true}
						}
						return old
					}
					serviceProgram = func() (serviceTarget, bool) { return serviceTarget{}, false }
					stopStaleDaemon = func(identity daemonIdentity) error {
						stoppedMismatch = identity.mismatch()
						alive = false
						return nil
					}
					spawnDaemon = func() error {
						alive, replaced = true, true
						replacedFlag.Store(true)
						return nil
					}
					withFastDialRetry(t, 5*time.Millisecond)
					var proxyCalls atomic.Int32
					dialDaemon = func(daemon.Handshake) (*daemon.Client, error) {
						proxyCalls.Add(1)
						if allow || !replacedFlag.Load() {
							return nil, daemon.ErrDaemonUnavailable
						}
						client, fake := newTestProxyDaemon(t, "replacement")
						go answerAsTestDaemon(fake, "replacement")
						return client, nil
					}
					path := config.DefaultGlobalConfigPath()
					if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
						t.Fatal(err)
					}
					value := "false"
					if allow {
						value = "true"
					}
					if err := os.WriteFile(path, []byte("mcp:\n  allow_embedded: "+value+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					if allow {
						cmd := &cobra.Command{}
						cmd.SetContext(t.Context())
						err := runMCP(cmd, nil)
						if !errors.Is(err, daemon.ErrProtocolVersionMismatch) || !replaced || !stoppedMismatch || proxyCalls.Load() == 0 {
							t.Fatalf("post-handoff proxy disappearance = %v (replaced=%v, dials=%d)", err, replaced, proxyCalls.Load())
						}
						if !strings.Contains(err.Error(), "v0.64.10 (protocol 0)") {
							t.Fatalf("lost actual replacement mismatch identity: %v", err)
						}
					} else {
						// The handoff ran in the background and replaced the
						// incompatible daemon. The old daemon's identity is no
						// mismatch: initialize is held and answered, the next
						// call reaches the replacement, and no non-retryable
						// -32098 or mismatch event is produced.
						session := startTestMCP(t)
						session.send(t, testMCPInitialize)
						requireTestResult(t, nextTestMCPResponse(t, session, "1"), "1")
						if got := serveTestMCPCall(t, session, 2); got != "replacement" {
							t.Fatalf("call served by %q, want the replacement daemon", got)
						}
						if err := session.close(t); err != nil {
							t.Fatalf("runMCP after stdin EOF = %v, want nil", err)
						}
						if !replaced || !stoppedMismatch {
							t.Fatalf("background handoff: replaced=%v, stopped mismatch=%v", replaced, stoppedMismatch)
						}
						requireNoTestMCPMismatch(t, session)
					}
					matches, globErr := filepath.Glob(filepath.Join(tmp, embeddedStoreDirPattern))
					if globErr != nil || len(matches) != 0 {
						t.Fatalf("handoff mismatch allocated embedded store: %v (%v)", matches, globErr)
					}
				})
			}
		})
	}
}

// nextTestMCPResponse returns the session's next frame with the given id,
// skipping notifications.
func nextTestMCPResponse(t *testing.T, session *testMCPSession, id string) []byte {
	t.Helper()
	for {
		frame := session.next(t, testMCPColdWait)
		if testFrameHasID(frame, id) {
			return frame
		}
	}
}

// serveTestMCPCall sends tools/call until a daemon answers it and returns
// the text the daemon answered with. A -32098 must be the retryable outage
// form: a mismatch answer fails the test.
func serveTestMCPCall(t *testing.T, session *testMCPSession, firstID int) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for id := firstID; time.Now().Before(deadline); id++ {
		want := strconv.Itoa(id)
		session.send(t, `{"jsonrpc":"2.0","id":`+want+`,"method":"tools/call","params":{"name":"search","arguments":{"query":"x"}}}`)
		frame := nextTestMCPResponse(t, session, want)
		if decoded := decodeTestFrame(t, frame); decoded.Error != nil {
			if decoded.Error.Data["retryable"] != true || decoded.Error.Data["daemon_state"] == "incompatible" {
				t.Fatalf("tools/call = %s, want a result or the retryable -32098", frame)
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if texts := testResultTexts(t, frame); len(texts) > 0 {
			return texts[0]
		}
		t.Fatalf("result = %s, want a text naming the daemon", frame)
	}
	t.Fatalf("no daemon served a call within 5s; stderr:\n%s", session.stderr.String())
	return ""
}

// requireNoTestMCPMismatch fails if the session reported a mismatch on
// stderr or in the event log.
func requireNoTestMCPMismatch(t *testing.T, session *testMCPSession) {
	t.Helper()
	if strings.Contains(session.stderr.String(), "is incompatible with this binary") {
		t.Fatalf("the relay entered the mismatch state; stderr:\n%s", session.stderr.String())
	}
	for _, event := range readTestProxyEvents(t, defaultProxyEventLogPath()) {
		if event.Event == proxyEventMismatch {
			t.Fatalf("mismatch event recorded: %+v", event)
		}
	}
}
