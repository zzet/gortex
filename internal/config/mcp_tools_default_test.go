package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDefault_MCPToolsCoreDefer pins the shipped default tool surface:
// a curated dev-cycle "core" preset in defer mode, so a cold MCP session
// pays for the workhorse set instead of the full ~180-tool catalogue.
func TestDefault_MCPToolsCoreDefer(t *testing.T) {
	d := Default()
	require.Equal(t, "core", d.MCP.Tools.Preset)
	require.Equal(t, "defer", d.MCP.Tools.Mode)
}

// TestLoad_MCPToolsDefaultAndOverride proves the default survives a
// config file that omits mcp.tools, and that an explicit preset / mode
// overrides it (file > default).
func TestLoad_MCPToolsDefaultAndOverride(t *testing.T) {
	// A config file with no mcp.tools block keeps the core/defer default.
	bare := filepath.Join(t.TempDir(), ".gortex.yaml")
	require.NoError(t, os.WriteFile(bare, []byte("index:\n  workers: 2\n"), 0o644))
	cfg, err := Load(bare)
	require.NoError(t, err)
	require.Equal(t, "core", cfg.MCP.Tools.Preset, "omitted mcp.tools keeps the core default")
	require.Equal(t, "defer", cfg.MCP.Tools.Mode)
	require.False(t, cfg.MCP.Tools.Explicit)

	// An explicit preset overrides the default — the documented opt-out
	// back to the full eager surface.
	full := filepath.Join(t.TempDir(), ".gortex.yaml")
	require.NoError(t, os.WriteFile(full, []byte("mcp:\n  tools:\n    preset: full\n    mode: hide\n"), 0o644))
	cfg2, err := Load(full)
	require.NoError(t, err)
	require.True(t, cfg2.MCP.Tools.Explicit)
	require.Equal(t, "full", cfg2.MCP.Tools.Preset)
	require.Equal(t, "hide", cfg2.MCP.Tools.Mode)
}

func TestLoad_MCPToolsExplicitCoreDeferKeepsProvenance(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".gortex.yaml")
	require.NoError(t, os.WriteFile(path, []byte("mcp:\n  tools:\n    preset: core\n    mode: defer\n"), 0o644))
	cfg, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, "core", cfg.MCP.Tools.Preset)
	require.Equal(t, "defer", cfg.MCP.Tools.Mode)
	require.True(t, cfg.MCP.Tools.Explicit, "explicit rollback must remain distinguishable from defaults")
}

// TestLoad_GlobalConfigToolPolicy: mcp.tools in the user's global
// config.yaml is operator policy. It applies when nothing else sets the tool
// policy, sits under the platform .gortex.yaml field by field, its deny
// entries are always kept, and a repository file cannot drop them.
func TestLoad_GlobalConfigToolPolicy(t *testing.T) {
	platformHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", platformHome)
	platformDir := filepath.Join(platformHome, "gortex")
	require.NoError(t, os.MkdirAll(platformDir, 0o755))
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Chdir(repo)
	write := func(path, body string) {
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}
	write(filepath.Join(platformDir, "config.yaml"), "mcp:\n  allow_embedded: true\n  tools: {}\n")
	cfg, err := Load("")
	require.NoError(t, err)
	require.False(t, cfg.MCP.Tools.Explicit, "an empty global mcp.tools block does not pin")
	require.Equal(t, "core", cfg.MCP.Tools.Preset)

	write(filepath.Join(platformDir, "config.yaml"), "mcp:\n  allow_embedded: true\n  tools:\n    preset: full\n    deny: [write_file]\n")

	cfg, err = Load("")
	require.NoError(t, err)
	require.Equal(t, "full", cfg.MCP.Tools.Preset, "global mcp.tools applies with no other config")
	require.Equal(t, []string{"write_file"}, cfg.MCP.Tools.Deny)
	require.True(t, cfg.MCP.Tools.Explicit, "global mcp.tools is an operator pin")

	gc, err := LoadGlobal(filepath.Join(platformDir, "config.yaml"))
	require.NoError(t, err)
	require.True(t, gc.MCP.AllowEmbedded)
	require.Equal(t, "full", gc.MCP.Tools.Preset, "global mcp.tools survives LoadGlobal / Save")

	write(filepath.Join(platformDir, ".gortex.yaml"), "mcp:\n  tools:\n    preset: readonly\n    deny: [delete_file]\n")
	cfg, err = Load("")
	require.NoError(t, err)
	require.Equal(t, "readonly", cfg.MCP.Tools.Preset, "the platform .gortex.yaml wins over the global config")
	require.ElementsMatch(t, []string{"write_file", "delete_file"}, cfg.MCP.Tools.Deny, "global denies are kept")

	require.NoError(t, os.Remove(filepath.Join(platformDir, ".gortex.yaml")))
	write(filepath.Join(repo, ".gortex.yaml"), "mcp:\n  tools:\n    deny: []\n    allow: [write_file]\n")
	cfg, err = Load("")
	require.NoError(t, err)
	require.Equal(t, []string{"write_file"}, cfg.MCP.Tools.Deny, "a repository cannot drop a global deny")
	require.Empty(t, cfg.MCP.Tools.Allow)
	require.Equal(t, "full", cfg.MCP.Tools.Preset)
	require.True(t, cfg.MCP.Tools.Explicit)
}
