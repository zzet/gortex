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
		name  string
		probe func() (string, bool)
	}{
		{"different program", func() (string, bool) { return old, true }},
		{"unknown program", func() (string, bool) { return "", true }},
		{"missing program", func() (string, bool) { return old + ".missing", true }},
		{"launchd unreadable", func() (string, bool) {
			// A missing service in one domain says nothing about a domain we could not read.
			script := newProbeScript(launchctlPrintNoService, launchctlNoSuchService, nil).
				answer("gui/501/"+daemonServiceName, "", 1, nil)
			return launchdHandoffTarget(501, script.probe)
		}},
		{"systemd unreachable", func() (string, bool) {
			return systemdHandoffTarget("", errors.New("bus unavailable"))
		}},
		{"systemd activating", func() (string, bool) {
			return systemdHandoffTarget("ActiveState=activating\n", nil)
		}},
	} {
		for label, incompatible := range map[string]bool{"compatible": false, "incompatible": true} {
			t.Run(tc.name+"/"+label, func(t *testing.T) {
				f := installStaleDaemonFixture(t, "v0.64.12", "v0.64.13")
				serviceProgram = tc.probe
				if incompatible {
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
					if incompatible && (err == nil || !strings.Contains(err.Error(), "reload the service definition")) {
						t.Fatalf("missing service update guidance: %v", err)
					}
					if decision != daemonReady || observed.mismatch() != incompatible ||
						errors.Is(err, daemon.ErrProtocolVersionMismatch) != incompatible || (err != nil && !incompatible) {
						t.Fatalf("decision=%v observed=%+v err=%v", decision, observed, err)
					}
				}
				if f.restarts.Load() != 0 || f.stops.Load() != 0 || f.spawns.Load() != 0 {
					t.Fatal("startup must leave a pinned or unreadable service alone")
				}
			})
		}
	}
}

func TestLoadedServiceProgram(t *testing.T) {
	script := newProbeScript(launchctlPrintNoService, launchctlNoSuchService, nil).
		answer("user/501/"+daemonServiceName, launchctlPrintRunning, 0, nil)
	exe, ok := launchdHandoffTarget(501, script.probe)
	if !ok || exe != "/opt/homebrew/bin/gortex" {
		t.Fatalf("loaded launchd program = %q, loaded=%v", exe, ok)
	}
	got, ok := systemdHandoffTarget("ExecStart={ path=/usr/local/bin/gortex ; argv[]=/usr/local/bin/gortex daemon start ; ignore_errors=no ; }\nActiveState=active\n", nil)
	if !ok || got != "/usr/local/bin/gortex" || systemdProgram("not a program") != "" {
		t.Fatalf("loaded systemd program = %q", got)
	}
}

func TestEnsureDaemonSupervisorAbsent(t *testing.T) {
	for name, probe := range map[string]func() (string, bool){
		"launchd absent": func() (string, bool) {
			return launchdHandoffTarget(501, newProbeScript(launchctlPrintNoService, launchctlNoSuchService, nil).probe)
		},
		"systemd inactive": func() (string, bool) {
			return systemdHandoffTarget("ActiveState=inactive\n", nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := installStaleDaemonFixture(t, "v0.64.12", "v0.64.13")
			serviceProgram = probe
			decision, _, err := ensureDaemonReadyWithError(true)
			if decision != daemonAutostarted || err != nil || f.stops.Load() != 1 || f.spawns.Load() != 1 || f.restarts.Load() != 0 {
				t.Fatalf("confirmed absence did not allow a manual handoff: decision=%v err=%v", decision, err)
			}
		})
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
