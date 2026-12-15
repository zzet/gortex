package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/daemon"
)

func TestEnsureDaemonPinnedService(t *testing.T) {
	old := filepath.Join(t.TempDir(), "older binary")
	if err := os.WriteFile(old, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		program  string
		mismatch bool
	}{
		{"compatible", old, false},
		{"incompatible", old, true},
		{"unknown program", "", false},
		{"missing program", old + ".missing", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := installStaleDaemonFixture(t, "v0.64.12", "v0.64.13")
			serviceActive = func() bool { return true }
			serviceProgram = func() string { return tc.program }
			if tc.mismatch {
				runningDaemonInfo = func() daemonIdentity {
					return daemonIdentityFromMismatch(&daemon.ProtocolMismatchError{
						DaemonVersion:       "v0.64.12",
						DaemonProtocolKnown: true,
						DaemonProtocol:      daemon.ProtocolVersion - 1,
						ClientProtocol:      daemon.ProtocolVersion,
					})
				}
			}
			for range 3 {
				decision, observed, err := ensureDaemonReadyWithError(true)
				if tc.mismatch && (err == nil || !strings.Contains(err.Error(), "reload the service definition")) {
					t.Fatalf("missing service update guidance: %v", err)
				}
				if decision != daemonReady || observed.mismatch() != tc.mismatch ||
					errors.Is(err, daemon.ErrProtocolVersionMismatch) != tc.mismatch || (err != nil && !tc.mismatch) {
					t.Fatalf("decision=%v observed=%+v err=%v", decision, observed, err)
				}
			}
			if f.restarts.Load() != 0 || f.stops.Load() != 0 || f.spawns.Load() != 0 {
				t.Fatal("startup must leave a service pinned to another binary alone")
			}
		})
	}
}

func TestLoadedServiceProgram(t *testing.T) {
	script := newProbeScript(launchctlPrintNoService, launchctlNoSuchService, nil).
		answer("user/501/"+daemonServiceName, launchctlPrintRunning, 0, nil)
	st, ok := loadedLaunchdService(501, script.probe)
	if !ok || st.Program != "/opt/homebrew/bin/gortex" {
		t.Fatalf("loaded launchd program = %q, loaded=%v", st.Program, ok)
	}
	got := systemdProgram("{ path=/usr/local/bin/gortex ; argv[]=/usr/local/bin/gortex daemon start ; ignore_errors=no ; }\n")
	if got != "/usr/local/bin/gortex" || systemdProgram("not a program") != "" {
		t.Fatalf("loaded systemd program = %q", got)
	}
}

func TestServiceBinaryIdentity(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "gortex")
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(exe, []byte("new"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !sameServiceBinary(exe, exe) || sameServiceBinary(exe, other) || sameServiceBinary(exe, dir) {
		t.Fatal("a service must start the upgraded binary")
	}
	if err := os.WriteFile(other, []byte("new"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !sameServiceBinary(exe, other) {
		t.Fatal("the service has an identical copy")
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(exe, alias); err == nil && !sameServiceBinary(exe, alias) {
		t.Fatal("the service symlink points to this binary")
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(other, 0o600); err != nil {
			t.Fatal(err)
		}
		if sameServiceBinary(exe, other) {
			t.Fatal("a non-executable copy cannot replace a running service")
		}
	}
}
