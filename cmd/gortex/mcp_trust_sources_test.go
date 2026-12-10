package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/semantic/lsp"
)

// TestEmbeddedMCPIgnoresTrustEnvironment: the embedded startup path switches
// the process to ignore the build trust variables and names the ones it
// ignores in one warning.
func TestEmbeddedMCPIgnoresTrustEnvironment(t *testing.T) {
	t.Setenv("GORTEX_LSP_TRUST_BUILD", "1")
	t.Cleanup(func() { lsp.IgnoreTrustEnvironment(false) })
	core, logs := observer.New(zap.WarnLevel)

	ignoreEmbeddedTrustEnvironment(zap.New(core))

	entries := logs.All()
	require.Len(t, entries, 1)
	assert.Contains(t, entries[0].ContextMap()["variables"], "GORTEX_LSP_TRUST_BUILD")
	assert.Contains(t, lsp.IgnoreTrustEnvironment(true), "GORTEX_LSP_TRUST_BUILD",
		"the switch is on after the embedded path ran")
}

// TestEmbeddedMCPConfigInsideRepository: a user config that lies inside a
// repository about to be served, directly or through a symbolically linked
// config directory, does not enable embedded mode; one elsewhere does.
func TestEmbeddedMCPConfigInsideRepository(t *testing.T) {
	body := []byte("mcp:\n  allow_embedded: true\n")
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	inRepo := filepath.Join(repo, ".cfg", "gortex", "config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(inRepo), 0o755))
	require.NoError(t, os.WriteFile(inRepo, body, 0o600))

	_, err = loadEmbeddedMCPGlobalConfig(inRepo, repo)
	require.Error(t, err, "a config inside the served repository")
	assert.Contains(t, err.Error(), "inside")

	link := filepath.Join(t.TempDir(), "xdg")
	if err := os.Symlink(filepath.Join(repo, ".cfg"), link); err == nil {
		_, err = loadEmbeddedMCPGlobalConfig(filepath.Join(link, "gortex", "config.yaml"), repo)
		require.Error(t, err, "a config reached through a symbolic link into the repository")
	}

	own := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(own, body, 0o600))
	cfg, err := loadEmbeddedMCPGlobalConfig(own, repo)
	require.NoError(t, err, "the user's own config")
	assert.True(t, cfg.MCP.AllowEmbedded)
}

// TestLSPBuildTrustStatusConfigInsideRepository: status reports a config
// that lies inside a repository as not used, and the setting as off.
func TestLSPBuildTrustStatusConfigInsideRepository(t *testing.T) {
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	xdg := filepath.Join(repo, ".cfg")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	require.NoError(t, os.MkdirAll(filepath.Join(xdg, "gortex"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(xdg, "gortex", "config.yaml"),
		[]byte("lsp:\n  build_trust:\n    global: [all]\n"), 0o600))

	var out bytes.Buffer
	configLSPBuildTrustCmd.SetOut(&out)
	require.NoError(t, configLSPBuildTrustCmd.RunE(configLSPBuildTrustCmd, []string{"status", repo}))
	assert.Contains(t, out.String(), ": off")
	assert.Contains(t, out.String(), "not used for build trust or embedded mode")
	assert.Equal(t, "off", currentLSPBuildTrust(repo))
}

// TestPrepareEmbeddedMCP: the embedded startup preamble makes the process
// ignore the build trust variables, and refuses a user config inside the
// launch directory even when that directory comes from $PWD rather than the
// working directory.
func TestPrepareEmbeddedMCP(t *testing.T) {
	body := []byte("mcp:\n  allow_embedded: true\n")

	t.Run("ignores the trust environment", func(t *testing.T) {
		t.Setenv("GORTEX_LSP_TRUST_BUILD", "1")
		t.Cleanup(func() { lsp.IgnoreTrustEnvironment(false) })
		lsp.IgnoreTrustEnvironment(false)
		own := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(own, body, 0o600))
		core, logs := observer.New(zap.WarnLevel)

		_, err := prepareEmbeddedMCP(context.Background(), own, t.TempDir(), zap.New(core), io.Discard)
		require.NoError(t, err)
		assert.True(t, lsp.TrustEnvironmentIgnored())
		require.Len(t, logs.All(), 1)
	})

	// The launch directory comes from $PWD, since the working directory is
	// the filesystem root. It is either the inferred index root, or — when
	// it holds tracked repositories — refused as one but still the launch
	// directory.
	for name, tracked := range map[string]bool{"inferred index root": false, "refused index root": true} {
		t.Run("config inside the launch directory: "+name, func(t *testing.T) {
			repo, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			inRepo := filepath.Join(repo, ".cfg", "gortex", "config.yaml")
			require.NoError(t, os.MkdirAll(filepath.Dir(inRepo), 0o755))
			cfg := append([]byte(nil), body...)
			if tracked {
				sub := filepath.Join(repo, "sub")
				require.NoError(t, os.MkdirAll(sub, 0o755))
				cfg = append(cfg, "repos:\n  - path: "+sub+"\n"...)
			}
			require.NoError(t, os.WriteFile(inRepo, cfg, 0o600))
			t.Chdir(string(filepath.Separator))
			t.Setenv("PWD", repo)

			_, err = prepareEmbeddedMCP(context.Background(), inRepo, "", zap.NewNop(), io.Discard)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "inside")
		})
	}
}
