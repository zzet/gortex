package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/semantic/lsp"
)

// TestAutostartDaemonDropsTrustEnvironment: a daemon Gortex starts on its own
// does not receive the build trust variables, and the spawning process warns
// once naming them; a daemon the user starts receives them. The child here is
// the test binary, started through the same command builder the daemon
// spawn uses, and reports the trust variables it sees.
func TestAutostartDaemonDropsTrustEnvironment(t *testing.T) {
	set := []string{"GORTEX_LSP_TRUST_BUILD", "GORTEX_LSP_SWIFT_TRUST_BUILD", "GORTEX_ALLOW_LOCAL_BUILD_SERVERS"}
	for _, name := range set {
		t.Setenv(name, "1")
	}
	childSees := func(t *testing.T, automatic bool) (seen []string, warning string) {
		t.Helper()
		var warn bytes.Buffer
		cmd, err := detachedDaemonCommand(os.Args[0],
			[]string{"-test.run=^TestTrustEnvChildHelper$", "-test.count=1"}, automatic, &warn)
		require.NoError(t, err)
		report := filepath.Join(t.TempDir(), "seen")
		cmd.Env = append(cmd.Env, "GORTEX_TRUST_ENV_CHILD_REPORT="+report)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		data, err := os.ReadFile(report)
		require.NoError(t, err)
		return strings.Fields(string(data)), warn.String()
	}

	seen, warning := childSees(t, true)
	assert.Empty(t, seen, "an autostarted daemon sees no trust variable")
	for _, name := range set {
		assert.Contains(t, warning, name)
	}
	assert.Equal(t, 1, strings.Count(warning, "\n"), "one warning")
	assert.Contains(t, warning, "gortex config lsp-build-trust")

	seen, warning = childSees(t, false)
	assert.ElementsMatch(t, set, seen, "a daemon the user starts keeps them")
	assert.Empty(t, warning)
}

// TestTrustEnvChildHelper is the child of TestAutostartDaemonDropsTrustEnvironment:
// it writes the build trust variables set in its environment to the report
// file.
func TestTrustEnvChildHelper(t *testing.T) {
	report := os.Getenv("GORTEX_TRUST_ENV_CHILD_REPORT")
	if report == "" {
		t.Skip("subprocess helper")
	}
	var seen []string
	for _, name := range lsp.TrustEnvNames() {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			seen = append(seen, name)
		}
	}
	require.NoError(t, os.WriteFile(report, []byte(strings.Join(seen, "\n")), 0o600))
}

// TestAutostartSpawnIsMarkedAutomatic: the daemon autostart starts brings up
// is spawned as an automatic start (so without the build trust variables),
// and `gortex daemon start --detach` as a user start.
func TestAutostartSpawnIsMarkedAutomatic(t *testing.T) {
	isolateSpawnLock(t)
	defer restoreSeams()
	prev := spawnDetachedDaemonFn
	t.Cleanup(func() { spawnDetachedDaemonFn = prev })
	var calls []bool
	spawnDetachedDaemonFn = func(_ []string, automatic bool) error {
		calls = append(calls, automatic)
		return nil
	}
	isDaemonRunning = func() bool { return false }
	stopIntentActive = func() bool { return false }

	require.Equal(t, daemonAutostarted, ensureDaemonReady(true))
	require.NoError(t, spawnDetachedDaemon(nil))
	assert.Equal(t, []bool{true, false}, calls)
}
