package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/daemon"
)

func isolateServiceDefinitions(t *testing.T, installed bool) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if !installed {
		return
	}
	for _, locate := range []func() (string, error){launchdPlistPath, systemdUnitPath} {
		path, err := locate()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEnsureDaemonPinnedService(t *testing.T) {
	old := filepath.Join(t.TempDir(), "older binary")
	if err := os.WriteFile(old, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		probe func() (serviceTarget, bool)
	}{
		{"different program", func() (serviceTarget, bool) { return serviceTarget{program: old, pid: "27574"}, true }},
		{"unknown program", func() (serviceTarget, bool) { return serviceTarget{program: "", pid: "27574"}, true }},
		{"missing program", func() (serviceTarget, bool) { return serviceTarget{program: old + ".missing", pid: "27574"}, true }},
		{"launchd unreadable", func() (serviceTarget, bool) {
			// A missing service in one domain says nothing about a domain we could not read.
			script := newProbeScript(launchctlPrintNoService, launchctlNoSuchService, nil).
				answer("gui/501/"+daemonServiceName, "", 1, nil)
			return handoffTarget("darwin", 501, script.probe, nil)
		}},
		{"system-wide user unit", func() (serviceTarget, bool) {
			return handoffTarget("linux", 501, nil, func() (string, error) {
				return "ActiveState=active\nMainPID=27574\nExecStart={ path=" + old + " ; argv[]=" + old + " daemon start ; }\n", nil
			})
		}},
		{"systemd unreachable", func() (serviceTarget, bool) {
			return systemdHandoffTarget("", errors.New("bus unavailable"))
		}},
		{"systemd activating", func() (serviceTarget, bool) {
			return systemdHandoffTarget("ActiveState=activating\n", nil)
		}},
	} {
		for label, incompatible := range map[string]bool{"compatible": false, "incompatible": true} {
			t.Run(tc.name+"/"+label, func(t *testing.T) {
				isolateServiceDefinitions(t, tc.name == "systemd unreachable" || tc.name == "launchd unreadable")
				f := installStaleDaemonFixture(t, "v0.64.12", "v0.64.13")
				serviceProgram = tc.probe
				if incompatible {
					runningDaemonInfo = func() daemonIdentity {
						return daemonIdentityFromMismatch(&daemon.ProtocolMismatchError{
							DaemonVersion:       "v0.64.12",
							PeerPID:             27574,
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

func TestPinnedServiceDiagnostic(t *testing.T) {
	f := installStaleDaemonFixture(t, "v0.64.12", "v0.64.13")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pinned := filepath.Join(t.TempDir(), "pinned binary")
	if err := os.WriteFile(pinned, []byte("older"), 0o700); err != nil {
		t.Fatal(err)
	}
	serviceProgram = func() (serviceTarget, bool) {
		return serviceTarget{program: pinned, pid: "27574"}, true
	}
	stderr, _ := captureLegacyStderr(t, func() { ensureDaemonReady(true) })
	if !strings.Contains(stderr, strconv.Quote(pinned)) || !strings.Contains(stderr, strconv.Quote(exe)) || f.restarts.Load() != 0 {
		t.Fatalf("missing pinned program or client in diagnostic: %q", stderr)
	}
}

func TestEnsureDaemonStalledSupervisor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the launchd and systemd probes use POSIX commands")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for goos, command := range map[string]string{"darwin": "launchctl", "linux": "systemctl"} {
		t.Run(goos, func(t *testing.T) {
			isolateServiceDefinitions(t, true)
			path := filepath.Join(dir, command)
			if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf 1 >> \"$0.calls\"\nexec /bin/sleep 10\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			f := installStaleDaemonFixture(t, "v0.64.12", "v0.64.13")
			serviceProgram = func() (serviceTarget, bool) {
				return probeServiceProgram(goos, 100*time.Millisecond)
			}
			started := time.Now()
			decision, _, err := ensureDaemonReadyWithError(true)
			if elapsed := time.Since(started); elapsed < 100*time.Millisecond || elapsed > 5*time.Second {
				t.Fatalf("stalled %s probe took %s", command, elapsed)
			}
			calls, errRead := os.ReadFile(path + ".calls")
			if errRead != nil || string(calls) != "1" {
				t.Fatalf("%s must share one deadline across probes: calls=%q err=%v", command, calls, errRead)
			}
			if decision != daemonReady || err != nil || f.restarts.Load() != 0 || f.stops.Load() != 0 || f.spawns.Load() != 0 {
				t.Fatalf("stalled probe changed daemon: decision=%v err=%v", decision, err)
			}
		})
	}
}

func TestLoadedServiceProgram(t *testing.T) {
	script := newProbeScript(launchctlPrintNoService, launchctlNoSuchService, nil).
		answer("user/501/"+daemonServiceName, launchctlPrintRunning, 0, nil)
	exe, ok := handoffTarget("darwin", 501, script.probe, nil)
	if !ok || exe.pid != "27574" || exe.program != "/opt/homebrew/bin/gortex" {
		t.Fatalf("loaded launchd program = %q, loaded=%v", exe.program, ok)
	}
	got, ok := systemdHandoffTarget("ExecStart={ path=/usr/local/bin/gortex ; argv[]=/usr/local/bin/gortex daemon start ; ignore_errors=no ; }\nActiveState=active\nMainPID=27574\n", nil)
	if !ok || got.pid != "27574" || got.program != "/usr/local/bin/gortex" || systemdProgram("not a program") != "" {
		t.Fatalf("loaded systemd program = %q", got.program)
	}
}

func TestEnsureDaemonRestartsVerifiedDomain(t *testing.T) {
	f := installStaleDaemonFixture(t, "v0.64.12", "v0.64.13")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := "user/501/" + daemonServiceName
	script := newProbeScript(launchctlPrintNoService, launchctlNoSuchService, nil).
		answer(path, "program = "+exe+"\npid = 27574\n", 0, nil)
	serviceProgram = func() (serviceTarget, bool) { return handoffTarget("darwin", 501, script.probe, nil) }
	var restarted string
	launchdKickstart = func(w io.Writer, target string) error {
		restarted = target
		return serviceRestart(w)
	}
	decision, _, err := ensureDaemonReadyWithError(true)
	if err != nil || decision != daemonReady || restarted != path || f.restarts.Load() != 1 || f.stops.Load() != 0 || f.spawns.Load() != 0 {
		t.Fatalf("restarted %q, want %q: decision=%v err=%v", restarted, path, decision, err)
	}
}

func TestEnsureDaemonChecksSocketOwnership(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		servicePID string
		peerPID    int
		restart    bool
	}{
		{"matching socket", "27574", 27574, true},
		{"separate socket", "27574", 27575, false},
		{"unknown service", "", 27574, false},
		{"unknown peer", "27574", 0, false},
		{"zero identities", "0", 0, false},
	} {
		for label, incompatible := range map[string]bool{"compatible": false, "incompatible": true} {
			t.Run(tc.name+"/"+label, func(t *testing.T) {
				f := installStaleDaemonFixture(t, "v0.64.12", "v0.64.13")
				serviceProgram = func() (serviceTarget, bool) {
					return systemdHandoffTarget("ActiveState=active\nMainPID="+tc.servicePID+"\nExecStart={ path="+exe+" ; argv[]="+exe+" daemon start ; }\n", nil)
				}
				fresh := runningDaemonInfo
				runningDaemonInfo = func() daemonIdentity {
					if f.restarts.Load() != 0 {
						return fresh()
					}
					if incompatible {
						return daemonIdentityFromMismatch(&daemon.ProtocolMismatchError{
							DaemonVersion: "v0.64.12", DaemonProtocolKnown: true, DaemonProtocol: daemon.ProtocolVersion - 1,
							ClientProtocol: daemon.ProtocolVersion, PeerPID: tc.peerPID,
						})
					}
					return daemonIdentity{version: "v0.64.12", protocol: daemon.ProtocolVersion, protocolKnown: true, peerPID: tc.peerPID}
				}
				decision, observed, err := ensureDaemonReadyWithError(true)
				if tc.restart {
					if decision != daemonReady || err != nil || f.restarts.Load() != 1 || f.stops.Load() != 0 || f.spawns.Load() != 0 {
						t.Fatalf("verified owner did not restart once: decision=%v err=%v", decision, err)
					}
					return
				}
				if decision != daemonReady || observed.mismatch() != incompatible || errors.Is(err, daemon.ErrProtocolVersionMismatch) != incompatible || (!incompatible && err != nil) {
					t.Fatalf("decision=%v observed=%+v err=%v", decision, observed, err)
				}
				if f.stops.Load() != 0 || f.spawns.Load() != 0 || f.restarts.Load() != 0 {
					t.Fatal("an unverified socket must not trigger a replacement")
				}
			})
		}
	}
}

func TestEnsureDaemonSupervisorAbsent(t *testing.T) {
	isolateServiceDefinitions(t, false)
	for name, probe := range map[string]func() (serviceTarget, bool){
		"unreachable systemd without unit": func() (serviceTarget, bool) {
			return systemdHandoffTarget("", errors.New("bus unavailable"))
		},
		"unreadable launchd without plist": func() (serviceTarget, bool) {
			return handoffTarget("darwin", 501, newProbeScript("", 1, nil).probe, nil)
		},
		"timed out systemd without unit": func() (serviceTarget, bool) {
			return systemdHandoffTarget("", os.ErrDeadlineExceeded)
		},
		"launchd absent": func() (serviceTarget, bool) {
			return handoffTarget("darwin", 501, newProbeScript(launchctlPrintNoService, launchctlNoSuchService, nil).probe, nil)
		},
		"systemctl missing": func() (serviceTarget, bool) {
			return systemdHandoffTarget("", &exec.Error{Name: "systemctl", Err: exec.ErrNotFound})
		},
		"systemd inactive": func() (serviceTarget, bool) {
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
	deadline := time.Now().Add(time.Minute)
	if !sameServiceBinary(exe, exe, deadline) || sameServiceBinary(exe, other, deadline) || sameServiceBinary(exe, dir, deadline) {
		t.Fatal("a service must start the upgraded binary")
	}
	if err := os.WriteFile(other, []byte("new"), 0o700); err != nil {
		t.Fatal(err)
	}
	if sameServiceBinary(exe, other, time.Now()) {
		t.Fatal("an expired probe budget cannot authorize a copied executable")
	}
	if !sameServiceBinary(exe, other, deadline) {
		t.Fatal("the service has an identical copy")
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(exe, alias); err == nil && !sameServiceBinary(exe, alias, deadline) {
		t.Fatal("the service symlink points to this binary")
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(other, 0o600); err != nil {
			t.Fatal(err)
		}
		if sameServiceBinary(exe, other, deadline) {
			t.Fatal("a non-executable copy cannot replace a running service")
		}
	}
}
