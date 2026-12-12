package main

import (
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/killpoint"
	"github.com/zzet/gortex/internal/semantic/lsp"
	"github.com/zzet/gortex/internal/serverstack"
)

func detachedDaemonEnv(parent []string, backendPath string) ([]string, error) {
	path, err := serverstack.ResolveStorePath(backendPath)
	if err != nil {
		return nil, fmt.Errorf("resolve detached SQLite temp directory: %w", err)
	}
	child := make([]string, 0, len(parent)+2)
	for _, entry := range parent {
		key, _, _ := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if key != "SQLITE_TMPDIR" && key != "GORTEX_DAEMON_CHILD" {
			child = append(child, entry)
		}
	}
	// SQLite/libc may cache the environment at first use. Set this before
	// exec, replacing inherited duplicates. General TMPDIR is deliberately
	// preserved: only SQLite's scratch placement changes.
	return append(child, "GORTEX_DAEMON_CHILD=1", "SQLITE_TMPDIR="+filepath.Dir(path)), nil
}

// autostartDaemonEnv removes every build trust variable (lsp.TrustEnvNames)
// from env, the environment of a daemon Gortex starts on its own. Those
// variables apply only to a daemon the user starts: an autostarted one
// inherits whatever environment the MCP client or hook that triggered it
// had. When it drops any it writes one warning to w naming them.
//
// It also drops the crash-test seam variable (killpoint.EnvVar) without a
// warning: a test arms the daemon it starts itself, and an armed client must
// not hand the seam to a daemon it happens to start.
func autostartDaemonEnv(env []string, w io.Writer) []string {
	names := lsp.TrustEnvNames()
	kept := make([]string, 0, len(env))
	var dropped []string
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if key == killpoint.EnvVar {
			continue
		}
		if !slices.Contains(names, key) {
			kept = append(kept, entry)
			continue
		}
		if strings.TrimSpace(value) != "" && !slices.Contains(dropped, key) {
			dropped = append(dropped, key)
		}
	}
	if len(dropped) > 0 && w != nil {
		slices.Sort(dropped)
		fmt.Fprintf(w, "[gortex] warning: %s not passed to the daemon started automatically; build trust variables apply only to a daemon you start yourself (`gortex daemon start`). Use `gortex config lsp-build-trust` to turn these language servers on.\n",
			strings.Join(dropped, ", "))
	}
	return kept
}

// warnKillPointForwarded writes one warning to w when env arms the
// crash-test seam (killpoint.EnvVar) for a daemon the user starts detached.
// Such a start forwards the variable on purpose, so a test can arm a daemon it
// starts itself; the warning stops an exported variable from arming a daemon
// silently through `daemon start --detach`, `daemon restart` or an upgrade.
func warnKillPointForwarded(env []string, w io.Writer) {
	if w == nil {
		return
	}
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if key == killpoint.EnvVar && strings.TrimSpace(value) != "" {
			fmt.Fprintf(w, "[gortex] warning: %s=%s is set; the daemon started now will stop at that crash-test point. Unset it unless a crash-recovery test started this daemon.\n",
				killpoint.EnvVar, strings.TrimSpace(value))
			return
		}
	}
}
