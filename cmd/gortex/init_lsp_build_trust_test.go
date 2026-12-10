package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

// isolateUserConfig points the user config at a fresh directory.
func isolateUserConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	return filepath.Join(dir, "gortex", "config.yaml")
}

// TestInitWizard_LSPBuildTrustStep: with build-running servers installed, the
// wizard asks about them after the options; the default stays off, and a pick
// other than the current setting is handed to init.
func TestInitWizard_LSPBuildTrustStep(t *testing.T) {
	defaults := defaultDefaults()
	defaults.lspServers = []string{"sourcekit-lsp (swift)"}
	defaults.lspTrust = "off"
	m := newInitWizardModel(".", sampleRegistered(), sampleDetected(), defaults)

	m = pressSpecial(m, tea.KeyEnter) // agents → options
	m = pressKey(m, "N")              // options → build trust
	require.Equal(t, stepLSPTrust, m.step)
	view := m.View()
	assert.Contains(t, view, "run code as you")
	assert.Contains(t, view, "sourcekit-lsp (swift)")
	assert.Equal(t, "off", m.lspTrust.Value(), "off is the default")

	m = pressSpecial(m, tea.KeyRight) // off → this project
	m = pressSpecial(m, tea.KeyEnter) // → confirm
	require.Equal(t, stepConfirm, m.step)
	m = pressSpecial(m, tea.KeyEnter)
	require.True(t, m.confirmed)
	assert.Equal(t, "project", m.lspTrustPicked)

	// Leaving the current setting as it is changes nothing.
	m = newInitWizardModel(".", sampleRegistered(), sampleDetected(), defaults)
	m = pressSpecial(m, tea.KeyEnter)
	m = pressKey(m, "N")
	m = pressSpecial(m, tea.KeyEnter)
	m = pressSpecial(m, tea.KeyEnter)
	require.True(t, m.confirmed)
	assert.Empty(t, m.lspTrustPicked)
}

// TestInitWizard_NoBuildServersSkipsTrustStep: without such servers on PATH
// the wizard goes straight from the options to the confirmation.
func TestInitWizard_NoBuildServersSkipsTrustStep(t *testing.T) {
	m := newInitWizardModel(".", sampleRegistered(), sampleDetected(), defaultDefaults())
	m = pressSpecial(m, tea.KeyEnter)
	m = pressKey(m, "N")
	assert.Equal(t, stepConfirm, m.step)
}

// TestApplyLSPBuildTrust records each mode in the user config, never in the
// repository, and reads it back.
func TestApplyLSPBuildTrust(t *testing.T) {
	cfg := isolateUserConfig(t)
	repo := t.TempDir()
	var out bytes.Buffer

	require.NoError(t, applyLSPBuildTrust(&out, "project", repo, false))
	gc, err := config.LoadGlobal(cfg)
	require.NoError(t, err)
	assert.Equal(t, config.LSPBuildTrustModeProject, gc.LSPBuildTrustMode(repo))
	assert.Equal(t, config.LSPBuildTrustModeOff, gc.LSPBuildTrustMode(t.TempDir()), "another repository stays off")
	assert.NoFileExists(t, filepath.Join(repo, ".gortex.yaml"), "the repository is not written")

	require.NoError(t, applyLSPBuildTrust(&out, "global", repo, false))
	assert.Equal(t, config.LSPBuildTrustModeGlobal, currentLSPBuildTrust(t.TempDir()))

	require.NoError(t, applyLSPBuildTrust(&out, "off", repo, false))
	assert.Equal(t, config.LSPBuildTrustModeOff, currentLSPBuildTrust(repo))

	// Dry run reports and writes nothing.
	before, _ := os.ReadFile(cfg)
	require.NoError(t, applyLSPBuildTrust(&out, "global", repo, true))
	after, _ := os.ReadFile(cfg)
	assert.Equal(t, before, after)

	require.Error(t, applyLSPBuildTrust(&out, "yes", repo, false))
}

// TestConfigLSPBuildTrustCommand drives `gortex config lsp-build-trust`.
func TestConfigLSPBuildTrustCommand(t *testing.T) {
	cfg := isolateUserConfig(t)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		configLSPBuildTrustCmd.SetOut(&out)
		require.NoError(t, configLSPBuildTrustCmd.RunE(configLSPBuildTrustCmd, args))
		return out.String()
	}
	status := run("status", repo)
	assert.Contains(t, status, ": off")
	assert.Contains(t, status, cfg, "status prints the user config file it reads")
	run("project", repo)
	assert.Contains(t, run("status", repo), ": project")
	run("off", repo)
	assert.Contains(t, run("status", repo), ": off")
}

// TestConfigLSPBuildTrustCommand_IgnoresDaemonConfigFlag verifies that a
// lsp.build_trust block in a --config server file does not grant trust, that
// `status` reports the user config path it actually reads, and that modifying
// trust writes the user config without rewriting the --config file.
func TestConfigLSPBuildTrustCommand_IgnoresDaemonConfigFlag(t *testing.T) {
	defaultCfg := isolateUserConfig(t)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	customCfg := filepath.Join(t.TempDir(), "daemon.yaml")
	customBody := []byte("index:\n  batch_size: 42\nlsp:\n  build_trust:\n    global: [all]\n    projects:\n      - root: " + repo + "\n")
	require.NoError(t, os.WriteFile(customCfg, customBody, 0o600))

	prevCfgFile := cfgFile
	cfgFile = customCfg
	t.Cleanup(func() { cfgFile = prevCfgFile })

	var out bytes.Buffer
	configLSPBuildTrustCmd.SetOut(&out)
	require.NoError(t, configLSPBuildTrustCmd.RunE(configLSPBuildTrustCmd, []string{"status", repo}))
	assert.Contains(t, out.String(), ": off", "trust block in --config file must not count")
	assert.Contains(t, out.String(), defaultCfg, "status must report the user config file it reads")
	assert.NotContains(t, out.String(), customCfg)

	out.Reset()
	configLSPBuildTrustCmd.SetOut(&out)
	require.NoError(t, configLSPBuildTrustCmd.RunE(configLSPBuildTrustCmd, []string{"project", repo}))
	assert.Contains(t, out.String(), defaultCfg)
	assert.FileExists(t, defaultCfg)

	afterCustom, err := os.ReadFile(customCfg)
	require.NoError(t, err)
	assert.Equal(t, customBody, afterCustom, "--config file must not be rewritten")

	gc, err := config.LoadGlobal(defaultCfg)
	require.NoError(t, err)
	assert.Equal(t, config.LSPBuildTrustModeProject, gc.LSPBuildTrustMode(repo))
}

// TestInitRejectsUnknownLSPBuildTrust: the flag accepts only the three modes.
func TestInitRejectsUnknownLSPBuildTrust(t *testing.T) {
	isolateUserConfig(t)
	prev := initLSPBuildTrust
	t.Cleanup(func() { initLSPBuildTrust = prev })
	initLSPBuildTrust = "always"
	err := runInit(initCmd, []string{t.TempDir()})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--lsp-build-trust")
}

// TestApplyLSPBuildTrustReportsEffectiveSetting: after a change the command
// prints the setting now in effect, names a parent entry it removed, warns
// about a trust variable in the environment, and words the restart note by
// direction.
func TestApplyLSPBuildTrustReportsEffectiveSetting(t *testing.T) {
	isolateUserConfig(t)
	t.Setenv("GORTEX_LSP_TRUST_BUILD", "")
	t.Setenv("GORTEX_LSP_SWIFT_TRUST_BUILD", "")
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	child := filepath.Join(parent, "app")
	require.NoError(t, os.MkdirAll(child, 0o755))

	var on bytes.Buffer
	require.NoError(t, applyLSPBuildTrust(&on, "project", parent, false))
	assert.Contains(t, on.String(), "build-running language servers for "+parent+": project")
	assert.Contains(t, on.String(), "no restart needed")

	var off bytes.Buffer
	require.NoError(t, applyLSPBuildTrust(&off, "off", child, false))
	assert.Contains(t, off.String(), "removed the trust entry for "+parent)
	assert.Contains(t, off.String(), child+": off")
	assert.Contains(t, off.String(), "until the daemon restarts")
	assert.NotContains(t, off.String(), "warning:")

	t.Setenv("GORTEX_LSP_SWIFT_TRUST_BUILD", "1")
	var status bytes.Buffer
	configLSPBuildTrustCmd.SetOut(&status)
	require.NoError(t, configLSPBuildTrustCmd.RunE(configLSPBuildTrustCmd, []string{"status", child}))
	assert.Contains(t, status.String(), "warning: GORTEX_LSP_SWIFT_TRUST_BUILD=1")
}

// TestInitWizard_UntouchedNarrowSettingIsKept: a narrower setting than any
// pick (a global list of one server) is shown and left alone when the user
// does not change the pick.
func TestInitWizard_UntouchedNarrowSettingIsKept(t *testing.T) {
	defaults := defaultDefaults()
	defaults.lspServers = []string{"sourcekit-lsp (swift)"}
	defaults.lspTrust = "global: swift"
	m := newInitWizardModel(".", sampleRegistered(), sampleDetected(), defaults)
	m = pressSpecial(m, tea.KeyEnter)
	m = pressKey(m, "N")
	require.Equal(t, stepLSPTrust, m.step)
	assert.Contains(t, m.View(), "global: swift")
	m = pressSpecial(m, tea.KeyEnter)
	m = pressSpecial(m, tea.KeyEnter)
	require.True(t, m.confirmed)
	assert.Empty(t, m.lspTrustPicked, "an untouched pick must not rewrite the setting")
}

// TestConfigLSPBuildTrustCommand_AfterConfigDeleted: deleting the user config
// resets build trust even though the daemon's next save writes its roster
// back, and the command still records trust when the file is missing.
func TestConfigLSPBuildTrustCommand_AfterConfigDeleted(t *testing.T) {
	cfg := isolateUserConfig(t)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		configLSPBuildTrustCmd.SetOut(&out)
		require.NoError(t, configLSPBuildTrustCmd.RunE(configLSPBuildTrustCmd, args))
		return out.String()
	}
	run("project", repo)
	daemon, err := config.LoadGlobal(cfg)
	require.NoError(t, err)
	require.NoError(t, daemon.AddRepo(config.RepoEntry{Path: repo}))

	require.NoError(t, os.Remove(cfg))
	require.NoError(t, daemon.Save())
	assert.Contains(t, run("status", repo), ": off", "deleting the config turned trust off")
	gc, err := config.LoadGlobal(cfg)
	require.NoError(t, err)
	assert.NotNil(t, gc.FindRepoByPath(repo), "the roster was written back")

	require.NoError(t, os.Remove(cfg))
	run("project", repo)
	assert.Contains(t, run("status", repo), ": project", "the command writes trust into a missing file")

	// The daemon's next save keeps its roster in the file the command
	// recreated, and the trust as the command wrote it.
	require.NoError(t, daemon.Save())
	assert.Contains(t, run("status", repo), ": project")
	gc, err = config.LoadGlobal(cfg)
	require.NoError(t, err)
	assert.NotNil(t, gc.FindRepoByPath(repo), "the roster survives the recreated file")
}
