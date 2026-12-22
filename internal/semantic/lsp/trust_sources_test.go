package lsp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTrustEnvironmentOnlyInDaemon: the build trust variables turn servers on
// in the daemon, and an embedded `gortex mcp`, which runs with its MCP
// client's environment, ignores them.
func TestTrustEnvironmentOnlyInDaemon(t *testing.T) {
	useHelper(t, helperLSPGraceful, 0)
	for _, env := range []string{allTrustEnvName, swiftTrustEnvName} {
		t.Run(env, func(t *testing.T) {
			clearBuildTrustEnv(t)
			root := gitRepo(t, map[string]string{"Package.swift": testManifest, "Sources/App/a.swift": testSource})
			t.Setenv(env, "1")

			require.NoError(t, spawnSpec(t, "sourcekit-lsp", root), "the daemon reads trust from its environment")

			t.Cleanup(func() { IgnoreTrustEnvironment(false) })
			assert.Contains(t, IgnoreTrustEnvironment(true), env, "the ignored variable is reported")
			err := spawnSpec(t, "sourcekit-lsp", root)
			require.Error(t, err, "an embedded server ignores the environment")
			assert.Contains(t, err.Error(), "is off")
		})
	}

	t.Run(buildServerOptInEnv, func(t *testing.T) {
		clearBuildTrustEnv(t)
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "buildServer.json"), []byte(`{"argv":["x"]}`), 0o644))
		t.Setenv(buildServerOptInEnv, "1")
		_, refused := localBuildServerRefusal("sourcekit-lsp", "sourcekit-lsp", nil, root)
		require.False(t, refused, "the daemon reads the opt-in from its environment")

		t.Cleanup(func() { IgnoreTrustEnvironment(false) })
		IgnoreTrustEnvironment(true)
		_, refused = localBuildServerRefusal("sourcekit-lsp", "sourcekit-lsp", nil, root)
		require.True(t, refused, "an embedded server ignores it")
	})
}

// TestUserConfigInsideRepositoryGrantsNoTrust: a user config that resolves to
// a place inside a repository — the workspace, a repository it tracks, or the
// working directory, directly or through a symbolic link — trusts nothing. A
// user config elsewhere still does.
func TestUserConfigInsideRepositoryGrantsNoTrust(t *testing.T) {
	useHelper(t, helperLSPGraceful, 0)
	files := map[string]string{"Package.swift": testManifest, "Sources/App/a.swift": testSource}
	trustAll := []byte("lsp:\n  build_trust:\n    global: [all]\n")
	// configAt points XDG_CONFIG_HOME at xdg and writes a config trusting
	// every server, plus extra, there.
	configAt := func(t *testing.T, xdg, extra string) {
		t.Helper()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		require.NoError(t, os.MkdirAll(filepath.Join(xdg, "gortex"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(xdg, "gortex", "config.yaml"), append(trustAll, extra...), 0o600))
	}

	t.Run("outside any repository", func(t *testing.T) {
		clearBuildTrustEnv(t)
		root := gitRepo(t, files)
		configAt(t, t.TempDir(), "")
		require.NoError(t, spawnSpec(t, "sourcekit-lsp", root))
	})
	t.Run("under the workspace root", func(t *testing.T) {
		clearBuildTrustEnv(t)
		root := gitRepo(t, files)
		configAt(t, filepath.Join(root, ".cfg"), "")
		err := spawnSpec(t, "sourcekit-lsp", root)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not used for build trust")
	})
	t.Run("symbolic link into the workspace root", func(t *testing.T) {
		clearBuildTrustEnv(t)
		root := gitRepo(t, files)
		configAt(t, filepath.Join(root, ".cfg"), "")
		link := filepath.Join(t.TempDir(), "xdg")
		if err := os.Symlink(filepath.Join(root, ".cfg"), link); err != nil {
			t.Skipf("symbolic links unavailable: %v", err)
		}
		t.Setenv("XDG_CONFIG_HOME", link)
		require.Error(t, spawnSpec(t, "sourcekit-lsp", root))
	})
	t.Run("under a tracked repository", func(t *testing.T) {
		clearBuildTrustEnv(t)
		root := gitRepo(t, files)
		tracked := gitRepo(t, map[string]string{"README.md": "x\n"})
		configAt(t, filepath.Join(tracked, ".cfg"), "repos:\n  - path: "+tracked+"\n")
		require.Error(t, spawnSpec(t, "sourcekit-lsp", root))
	})
	t.Run("under the working directory", func(t *testing.T) {
		clearBuildTrustEnv(t)
		root := gitRepo(t, files)
		cwd := gitRepo(t, map[string]string{"README.md": "x\n"})
		configAt(t, filepath.Join(cwd, ".cfg"), "")
		t.Chdir(cwd)
		require.Error(t, spawnSpec(t, "sourcekit-lsp", root))
	})
}
