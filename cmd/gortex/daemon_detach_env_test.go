package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/killpoint"
	"github.com/zzet/gortex/internal/platform"
)

func TestDetachedDaemonEnvCarriesSQLiteTmpdir(t *testing.T) {
	dir := t.TempDir()
	parent := []string{"SQLITE_TMPDIR=/wrong", "KEEP=unchanged", "TMPDIR=/general-temp", "GORTEX_DAEMON_CHILD=0", "SQLITE_TMPDIR=/also-wrong"}
	before := append([]string(nil), parent...)
	for _, test := range []struct {
		name, path, want string
	}{
		{name: "explicit", path: filepath.Join(dir, "store volume", "custom.sqlite"), want: filepath.Join(dir, "store volume")},
		{name: "default", path: "", want: platform.StoreDir()},
	} {
		t.Run(test.name, func(t *testing.T) {
			env, err := detachedDaemonEnv(parent, test.path)
			require.NoError(t, err)
			var sqlite []string
			for _, entry := range env {
				if strings.HasPrefix(entry, "SQLITE_TMPDIR=") {
					sqlite = append(sqlite, entry)
				}
			}
			require.Equal(t, []string{"SQLITE_TMPDIR=" + test.want}, sqlite)
			require.Contains(t, env, "GORTEX_DAEMON_CHILD=1")
			require.NotContains(t, env, "GORTEX_DAEMON_CHILD=0")
			require.Contains(t, env, "TMPDIR=/general-temp")
			require.Contains(t, env, "KEEP=unchanged")
			require.Equal(t, before, parent)
		})
	}
	// The environment must fail setup before exec if the intended parent is
	// unusable. It must not silently select the system temp directory.
	file := filepath.Join(dir, "not-a-directory")
	require.NoError(t, os.WriteFile(file, []byte("owned fixture"), 0o600))
	_, err := detachedDaemonEnv(parent, filepath.Join(file, "store.sqlite"))
	require.ErrorContains(t, err, "resolve detached SQLite temp directory")
}

// TestAutostartDaemonEnvDropsKillPoint: a daemon Gortex starts on its own
// never inherits the crash-test seam, and dropping it is not a trust warning.
func TestAutostartDaemonEnvDropsKillPoint(t *testing.T) {
	var warn bytes.Buffer
	got := autostartDaemonEnv([]string{"PATH=/bin", killpoint.EnvVar + "=published", "HOME=/h"}, &warn)
	require.Equal(t, []string{"PATH=/bin", "HOME=/h"}, got)
	require.Empty(t, warn.String())
}

// A daemon the user starts detached keeps the crash-test variable on purpose,
// but says so on the terminal, so an exported variable never arms a daemon
// silently through `daemon start --detach`, `daemon restart` or an upgrade.
func TestDetachedStartWarnsWhenKillPointIsForwarded(t *testing.T) {
	var warn bytes.Buffer
	warnKillPointForwarded([]string{"PATH=/bin", killpoint.EnvVar + "=published"}, &warn)
	require.Contains(t, warn.String(), killpoint.EnvVar+"=published")
	require.Equal(t, 1, strings.Count(warn.String(), "\n"), "one line")

	warn.Reset()
	warnKillPointForwarded([]string{"PATH=/bin", killpoint.EnvVar + "=  "}, &warn)
	require.Empty(t, warn.String(), "a blank value does not arm, so it is not reported")

	warnKillPointForwarded([]string{"PATH=/bin"}, nil) // no writer: no panic
}
