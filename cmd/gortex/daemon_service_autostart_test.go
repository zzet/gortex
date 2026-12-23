package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/testenv"
)

func TestTrack_ServiceConfiguredSkipsAutostartAndPrintsServiceHint(t *testing.T) {
	testenv.Sandbox(t)
	t.Setenv("GORTEX_AUTOSTART", "on")
	t.Setenv("GORTEX_DAEMON_SOCKET", filepath.Join(t.TempDir(), "nonexistent.sock"))

	origName, origAsWorktree, origWait, origWaitTimeout, origForce := trackName, trackAsWorktree, trackWait, trackWaitTimeout, trackForce
	origEnsure, origNotify := trackEnsureDaemonReadyFn, trackNotifyDaemonTrackFn
	t.Cleanup(func() {
		trackName, trackAsWorktree, trackWait, trackWaitTimeout, trackForce = origName, origAsWorktree, origWait, origWaitTimeout, origForce
		trackEnsureDaemonReadyFn, trackNotifyDaemonTrackFn = origEnsure, origNotify
		restoreSeams()
	})

	var spawned atomic.Int32
	isDaemonRunning = func() bool { return false }
	stopIntentActive = func() bool { return false }
	serviceConfigured = func() bool { return true }
	spawnDaemon = func() error { spawned.Add(1); return nil }
	trackEnsureDaemonReadyFn = ensureDaemonReady

	repo := t.TempDir()
	trackName = ""
	trackAsWorktree = false
	trackWait = false
	trackWaitTimeout = 5 * time.Second
	trackForce = false

	cmd := &cobra.Command{}
	var errBuf bytes.Buffer
	cmd.SetErr(&errBuf)

	if err := runTrack(cmd, []string{repo}); err != nil {
		t.Fatalf("track with stopped service-managed daemon must succeed (config only), got: %v", err)
	}
	if spawned.Load() != 0 {
		t.Fatalf("track must not spawn a detached daemon when a service unit is configured, got %d spawns", spawned.Load())
	}
	out := errBuf.String()
	if !strings.Contains(out, "(config only") || !strings.Contains(out, "service-managed daemon is stopped") {
		t.Fatalf("expected service-managed config-only notice, got: %q", out)
	}
	if !strings.Contains(out, serviceStartHint()) {
		t.Fatalf("expected service start hint %q in output: %q", serviceStartHint(), out)
	}

	gc, err := config.LoadGlobal()
	if err != nil {
		t.Fatalf("LoadGlobal: %v", err)
	}
	if gc.FindRepoByPath(pathkey.CanonicalExistingRoot(repo)) == nil {
		t.Fatalf("repo must still be persisted to config when service-managed daemon is stopped")
	}

	// With --wait, the error should point to the service start hint rather than
	// telling the user to spawn a competing detached daemon.
	trackWait = true
	errBuf.Reset()
	err = runTrack(cmd, []string{repo})
	if err == nil {
		t.Fatal("track --wait must fail when the service-managed daemon is stopped")
	}
	if !strings.Contains(err.Error(), "service-managed daemon is stopped") || !strings.Contains(err.Error(), serviceStartHint()) {
		t.Fatalf("track --wait error must mention service-managed daemon and hint %q, got: %v", serviceStartHint(), err)
	}
}

func TestTrack_UnsupervisedAutostartPrintsDetachedNotice(t *testing.T) {
	testenv.Sandbox(t)
	t.Setenv("GORTEX_DAEMON_SOCKET", filepath.Join(t.TempDir(), "nonexistent.sock"))

	origName, origAsWorktree, origWait, origForce := trackName, trackAsWorktree, trackWait, trackForce
	origEnsure, origNotify := trackEnsureDaemonReadyFn, trackNotifyDaemonTrackFn
	t.Cleanup(func() {
		trackName, trackAsWorktree, trackWait, trackForce = origName, origAsWorktree, origWait, origForce
		trackEnsureDaemonReadyFn, trackNotifyDaemonTrackFn = origEnsure, origNotify
		restoreSeams()
	})

	serviceConfigured = func() bool { return false }
	trackEnsureDaemonReadyFn = func(bool) daemonDecision { return daemonAutostarted }
	trackNotifyDaemonTrackFn = func(string, string, time.Time) error { return nil }

	repo := t.TempDir()
	trackName = ""
	trackAsWorktree = false
	trackWait = false
	trackForce = false

	cmd := &cobra.Command{}
	var errBuf bytes.Buffer
	cmd.SetErr(&errBuf)

	if err := runTrack(cmd, []string{repo}); err != nil {
		t.Fatalf("runTrack: %v", err)
	}
	out := errBuf.String()
	if !strings.Contains(out, "(via daemon)") {
		t.Fatalf("expected legacy via-daemon line, got: %q", out)
	}
	if !strings.Contains(out, "started detached daemon") {
		t.Fatalf("expected explicit detached-daemon notice when autostarted, got: %q", out)
	}
}

func TestRunDaemonStart_LogsConflictWhenSocketHeld(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	logPath := filepath.Join(t.TempDir(), "daemon.log")
	t.Setenv("GORTEX_DAEMON_LOGFILE", logPath)
	t.Setenv("GORTEX_DAEMON_SOCKET", filepath.Join(t.TempDir(), "daemon.sock"))
	t.Setenv("GORTEX_DAEMON_PIDFILE", filepath.Join(t.TempDir(), "missing.pid"))

	origDetach := daemonDetach
	daemonDetach = false
	t.Cleanup(func() {
		daemonDetach = origDetach
		restoreSeams()
	})

	isDaemonRunning = func() bool { return true }
	err := runDaemonStart(&cobra.Command{}, nil)
	if err == nil || !strings.Contains(err.Error(), "daemon already running") {
		t.Fatalf("expected already-running error, got: %v", err)
	}

	raw, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("expected conflict log at %s: %v", logPath, readErr)
	}
	var entry map[string]any
	if unmarshalErr := json.Unmarshal(bytes.TrimSpace(raw), &entry); unmarshalErr != nil {
		t.Fatalf("conflict log must be valid JSON, got %q: %v", string(raw), unmarshalErr)
	}
	if msg, _ := entry["msg"].(string); !strings.Contains(msg, "another daemon") {
		t.Fatalf("expected conflict log message to name another daemon, got: %q", msg)
	}
	if reason, _ := entry["reason"].(string); !strings.Contains(reason, "socket") {
		t.Fatalf("expected conflict log reason to mention socket, got: %q", reason)
	}
}

func TestRunDaemonStart_LogsConflictWhenPIDHeld(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	logPath := filepath.Join(t.TempDir(), "daemon.log")
	pidPath := filepath.Join(t.TempDir(), "daemon.pid")
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GORTEX_DAEMON_LOGFILE", logPath)
	t.Setenv("GORTEX_DAEMON_SOCKET", filepath.Join(t.TempDir(), "daemon.sock"))
	t.Setenv("GORTEX_DAEMON_PIDFILE", pidPath)

	origDetach := daemonDetach
	daemonDetach = false
	t.Cleanup(func() {
		daemonDetach = origDetach
		restoreSeams()
	})

	isDaemonRunning = func() bool { return false }
	err := runDaemonStart(&cobra.Command{}, nil)
	if err == nil || !strings.Contains(err.Error(), "daemon already running (pid") {
		t.Fatalf("expected PID conflict error, got: %v", err)
	}

	raw, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("expected conflict log at %s: %v", logPath, readErr)
	}
	var entry map[string]any
	if unmarshalErr := json.Unmarshal(bytes.TrimSpace(raw), &entry); unmarshalErr != nil {
		t.Fatalf("conflict log must be valid JSON, got %q: %v", string(raw), unmarshalErr)
	}
	if reason, _ := entry["reason"].(string); !strings.Contains(reason, "pid") {
		t.Fatalf("expected conflict log reason to mention pid, got: %q", reason)
	}
	// The entry names the process that holds the PID file, not only the
	// one that gave up.
	if owner, _ := entry["owner_pid"].(float64); int(owner) != os.Getpid() {
		t.Fatalf("expected conflict log owner_pid %d, got: %v", os.Getpid(), entry["owner_pid"])
	}
}

// A stopped service-managed daemon must not send an MCP client to
// `gortex daemon start`: that starts a second daemon outside the supervisor,
// the conflict the autostart guard exists to prevent. The session keeps
// relaying; when nothing will start the daemon by itself (autostart off),
// -32098 names the service's own start command.
func TestRunMCP_ServiceConfiguredNamesServiceStart(t *testing.T) {
	testenv.Sandbox(t)
	stubUnavailableMCPDaemon(t)
	t.Cleanup(restoreSeams)

	var spawned atomic.Int32
	stopIntentActive = func() bool { return false }
	serviceConfigured = func() bool { return true }
	spawnDaemon = func() error { spawned.Add(1); return nil }

	for _, autostart := range []string{"on", "0"} {
		for _, forceProxy := range []bool{false, true} {
			t.Setenv("GORTEX_AUTOSTART", autostart)
			mcpForceProxy = forceProxy
			session := startTestMCP(t)
			session.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"x"}}}`)
			message, data := testMCPError(t, session.next(t, testMCPColdWait), "1", proxyDaemonUnavailableCode)
			if strings.Contains(message, "`gortex daemon start`") {
				t.Fatalf("autostart=%s proxy=%v: -32098 %q must not suggest an unsupervised start", autostart, forceProxy, message)
			}
			if autostart == "0" && (!strings.Contains(message, serviceStartHint()) || data["required_action"] != "start_daemon") {
				t.Fatalf("autostart=%s proxy=%v: -32098 %q (data %v), want the service start command %q", autostart, forceProxy, message, data, serviceStartHint())
			}
			if err := session.close(t); err != nil {
				t.Fatalf("autostart=%s proxy=%v: runMCP after stdin EOF = %v", autostart, forceProxy, err)
			}
		}
	}
	if spawned.Load() != 0 {
		t.Fatalf("runMCP spawned %d detached daemons behind a configured service", spawned.Load())
	}
}
