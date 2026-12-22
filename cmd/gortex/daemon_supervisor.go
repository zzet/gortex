package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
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
	serviceProgram    = defaultServiceProgram
	serviceConfigured = defaultServiceConfigured
	serviceStop       = defaultServiceStop
	serviceRestart    = defaultServiceRestart
	launchdKickstart  = defaultLaunchdKickstart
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

const pinnedServiceRemedy = "if the service points to another binary, update the executable path, reload the service definition and start the new version"
const olderDaemonRemedy = pinnedServiceRemedy + ". Otherwise run `gortex daemon restart`"

type serviceTarget struct {
	pid         string
	program     string
	launchdPath string
}

const serviceProbeBudget = 2 * time.Second

func defaultServiceProgram() (serviceTarget, bool) {
	return probeServiceProgram(runtime.GOOS, serviceProbeBudget)
}

// Both launchd domains share a deadline while the startup lock is held.
func probeServiceProgram(goos string, timeout time.Duration) (serviceTarget, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return handoffTarget(goos, os.Getuid(), func(path string) (string, int, error) {
		return launchctlPrintContext(ctx, path)
	}, func() (string, error) {
		return runServiceProbe(ctx, "systemctl", "--user", "show", "--property=ActiveState,MainPID,ExecStart", daemonServiceName)
	})
}

func runServiceProbe(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if _, bounded := ctx.Deadline(); bounded {
		cmd.WaitDelay = 250 * time.Millisecond
	}
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return string(out), err
}

// A failed query releases manual upgrades only when the service definition is absent.
func serviceDefinitionMayExist(path string, err error) bool {
	if err != nil {
		return true
	}
	_, err = os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}

// A loaded unit can come from a system-wide user-unit directory, independent of the user's home.
func handoffTarget(goos string, uid int, launchd launchdProbe, systemd func() (string, error)) (serviceTarget, bool) {
	switch goos {
	case "darwin":
		state, lookup := loadedLaunchdService(uid, launchd)
		if lookup == launchdUnreadable {
			return serviceTarget{}, serviceDefinitionMayExist(launchdPlistPath())
		}
		return serviceTarget{program: state.Program, pid: state.PID, launchdPath: state.ServicePath}, lookup != launchdAbsent
	case "linux":
		return systemdHandoffTarget(systemd())
	default:
		return serviceTarget{}, false
	}
}

func systemdHandoffTarget(out string, err error) (serviceTarget, bool) {
	if err != nil {
		return serviceTarget{}, serviceDefinitionMayExist(systemdUnitPath())
	}
	var program, state, pid string
	for line := range strings.SplitSeq(out, "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "ActiveState":
			state = value
		case "MainPID":
			pid = value
		case "ExecStart":
			program = systemdProgram(value)
		}
	}
	switch state {
	case "active":
		return serviceTarget{program: program, pid: pid}, true
	case "inactive", "failed":
		return serviceTarget{}, false
	case "":
		return serviceTarget{}, serviceDefinitionMayExist(systemdUnitPath())
	default:
		return serviceTarget{}, true
	}
}

// A user-domain LaunchAgent can differ from the one registered in the GUI domain.
func (target serviceTarget) restart(w io.Writer) error {
	if target.launchdPath != "" {
		return launchdKickstart(w, target.launchdPath)
	}
	return serviceRestart(w)
}

func systemdProgram(out string) string {
	fields, ok := strings.CutPrefix(strings.TrimSpace(out), "{ path=")
	if !ok {
		return ""
	}
	path, _, ok := strings.Cut(fields, " ; argv[]=")
	if !ok {
		return ""
	}
	return path
}

// Never run the service executable to discover its version: even a version query can refresh agent files.
func sameServiceBinary(exe, program string, deadline time.Time) bool {
	if !filepath.IsAbs(program) {
		return false
	}
	// A copied binary can match byte for byte and still lack execute permission.
	if runtime.GOOS != "windows" {
		if _, err := exec.LookPath(program); err != nil {
			return false
		}
	}
	local, err := os.Stat(exe)
	if err != nil || !local.Mode().IsRegular() {
		return false
	}
	target, err := os.Stat(program)
	if err != nil || !target.Mode().IsRegular() || target.Size() != local.Size() {
		return false
	}
	if os.SameFile(local, target) {
		return true
	}
	// Both file scans share the supervisor probe budget while callers wait on the spawn lock.
	buf := make([]byte, 128*1024)
	digest := func(path string) (string, error) {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		h := sha256.New()
		for time.Now().Before(deadline) {
			n, readErr := f.Read(buf)
			_, _ = h.Write(buf[:n])
			if readErr == io.EOF {
				return string(h.Sum(nil)), nil
			}
			if readErr != nil {
				return "", readErr
			}
		}
		return "", context.DeadlineExceeded
	}
	a, err := digest(exe)
	if err != nil {
		return false
	}
	b, err := digest(program)
	return err == nil && a == b && time.Now().Before(deadline)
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
		if err := launchdKickstart(w, label); err != nil {
			return err
		}
	default:
		return fmt.Errorf("supervised restart not supported on %s", runtime.GOOS)
	}
	fmt.Fprintln(w, "[gortex daemon] restarted via service supervisor")
	return nil
}

func defaultLaunchdKickstart(w io.Writer, servicePath string) error {
	if err := runCmd(w, "launchctl", "kickstart", "-k", servicePath); err != nil {
		return fmt.Errorf("launchctl kickstart -k: %w", err)
	}
	return nil
}
