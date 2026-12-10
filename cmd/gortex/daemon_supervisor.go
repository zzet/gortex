package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// Supervisor-aware stop / restart.
//
// When the daemon is owned by an OS supervisor installed via
// `gortex daemon install-service` (systemd --user on Linux, launchd on macOS),
// a plain socket-level `daemon stop` just kills the worker — and the supervisor
// promptly restarts it (launchd KeepAlive; systemd on a non-clean exit). So
// when a supervisor owns the daemon we drive the lifecycle THROUGH it:
//
//   - stop    → tell the supervisor to stop the unit (stays installed/enabled),
//   - restart → tell the supervisor to bounce the unit, keeping its ownership.
//
// A manual stop+start under a supervisor would orphan the freshly-started
// daemon from the unit (the unit reads inactive while a hand-started process
// holds the socket), so restart must route through the supervisor too.
//
// The entry points are function vars so the routing in runDaemonStop /
// runDaemonRestart / ensureDaemonReady is testable without a real systemd /
// launchd.
var (
	serviceActive     = defaultServiceActive
	serviceConfigured = defaultServiceConfigured
	serviceStop       = defaultServiceStop
	serviceRestart    = defaultServiceRestart
)

// defaultServiceConfigured reports whether a user-level OS service unit
// (systemd --user on Linux, launchd LaunchAgent on macOS) is installed and
// configured to own the daemon — even if the unit is currently stopped or
// restarting. Callers such as `ensureDaemonReady` consult this before
// auto-spawning an unsupervised detached daemon so CLI commands never race a
// service supervisor over the socket or store.
//
// Like defaultServiceActive, it short-circuits on a missing unit file so the
// common unsupervised case never shells out.
func defaultServiceConfigured() bool {
	switch runtime.GOOS {
	case "linux":
		path, err := systemdUnitPath()
		if err != nil {
			return false
		}
		if _, err := os.Stat(path); err != nil {
			return false
		}
		return systemdUnitConfigured(systemdIsEnabled)
	case "darwin":
		path, err := launchdPlistPath()
		if err != nil {
			return false
		}
		_, err = os.Stat(path)
		return err == nil
	default:
		return false
	}
}

func systemdIsEnabled(unit string) (string, error) {
	out, err := exec.Command("systemctl", "--user", "is-enabled", unit).Output()
	return string(out), err
}

// systemdUnitConfigured interprets `systemctl --user is-enabled` once the
// unit file has been confirmed on disk. Only explicit disabled/masked/absent
// states release the unit; an unreachable D-Bus session (e.g. headless SSH)
// keeps the installed unit treated as configured so CLI commands never spawn
// a rogue detached daemon behind it. A missing systemctl releases it too: no
// systemd supervisor can run the unit on this host.
func systemdUnitConfigured(probe func(string) (string, error)) bool {
	out, err := probe(daemonServiceName)
	if errors.Is(err, exec.ErrNotFound) {
		return false
	}
	switch strings.TrimSpace(out) {
	case "disabled", "masked", "masked-runtime", "not-found":
		return false
	default:
		return true
	}
}

// serviceStartHint returns the OS-appropriate command to start a configured
// service-managed daemon.
func serviceStartHint() string {
	switch runtime.GOOS {
	case "linux":
		return fmt.Sprintf("systemctl --user start %s", daemonServiceName)
	case "darwin":
		if path, err := launchdPlistPath(); err == nil {
			return fmt.Sprintf("launchctl load -w %s", path)
		}
		return "gortex daemon install-service"
	default:
		return "gortex daemon start --detach"
	}
}

// daemonStartCommand names the command that brings the daemon up: the service
// unit's start command when one is configured, because `gortex daemon start`
// would run a second daemon outside the supervisor.
func daemonStartCommand() string {
	if serviceConfigured() {
		return serviceStartHint()
	}
	return "gortex daemon start"
}

// defaultServiceActive reports whether an installed service unit currently owns
// the daemon (unit file present AND the supervisor reports it active/loaded).
// It short-circuits on a missing unit file so the common, unsupervised case
// never shells out.
func defaultServiceActive() bool {
	switch runtime.GOOS {
	case "linux":
		path, err := systemdUnitPath()
		if err != nil {
			return false
		}
		if _, err := os.Stat(path); err != nil {
			return false
		}
		out, _ := exec.Command("systemctl", "--user", "is-active", daemonServiceName).Output()
		return strings.TrimSpace(string(out)) == "active"
	case "darwin":
		path, err := launchdPlistPath()
		if err != nil {
			return false
		}
		if _, err := os.Stat(path); err != nil {
			return false
		}
		// Ask the domains the agent is actually bootstrapped into. The legacy
		// `launchctl list <label>` searches only the caller's own domain, so
		// it reported a loaded agent as absent and sent stop and restart down
		// the manual path — which is precisely what this detector exists to
		// avoid, because a hand-started daemon orphans itself from the unit
		// that owns it. defaultServiceStop and defaultServiceRestart below
		// already address the service by its full domain path; this brings
		// the detector that gates them into line.
		return launchdServiceLoaded(os.Getuid(), launchctlPrint)
	default:
		return false
	}
}

// defaultServiceStop stops the daemon via its supervisor so it stays down — the
// unit remains installed/enabled and comes back at next login or an explicit
// `daemon start`.
func defaultServiceStop(w io.Writer) error {
	switch runtime.GOOS {
	case "linux":
		if err := runCmd(w, "systemctl", "--user", "stop", daemonServiceName); err != nil {
			return fmt.Errorf("systemctl --user stop: %w", err)
		}
	case "darwin":
		// bootout stops + unloads for this login session; KeepAlive can't
		// resurrect a booted-out agent. RunAtLoad reloads it at next login.
		label := fmt.Sprintf("gui/%d/%s", os.Getuid(), daemonServiceName)
		if err := runCmd(w, "launchctl", "bootout", label); err != nil {
			return fmt.Errorf("launchctl bootout: %w", err)
		}
	default:
		return fmt.Errorf("supervised stop not supported on %s", runtime.GOOS)
	}
	fmt.Fprintln(w, "[gortex daemon] stopped via service supervisor")
	return nil
}

// defaultServiceRestart bounces the daemon through its supervisor so the
// supervisor keeps owning the new process.
func defaultServiceRestart(w io.Writer) error {
	switch runtime.GOOS {
	case "linux":
		if err := runCmd(w, "systemctl", "--user", "restart", daemonServiceName); err != nil {
			return fmt.Errorf("systemctl --user restart: %w", err)
		}
	case "darwin":
		label := fmt.Sprintf("gui/%d/%s", os.Getuid(), daemonServiceName)
		if err := runCmd(w, "launchctl", "kickstart", "-k", label); err != nil {
			return fmt.Errorf("launchctl kickstart -k: %w", err)
		}
	default:
		return fmt.Errorf("supervised restart not supported on %s", runtime.GOOS)
	}
	fmt.Fprintln(w, "[gortex daemon] restarted via service supervisor")
	return nil
}
