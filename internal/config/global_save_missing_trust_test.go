package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedTrustedConfig writes a user config that tracks one repository, trusts
// every server in root and every server globally, and sets one other
// daemon-owned setting, then returns a long-lived instance loaded from it,
// as the daemon holds one.
func seedTrustedConfig(t *testing.T, path, repo, root string) *GlobalConfig {
	t.Helper()
	seed, err := LoadGlobal(path)
	require.NoError(t, err)
	require.NoError(t, seed.SetLSPBuildTrust(LSPBuildTrustModeProject, root))
	seed.LSP.BuildTrust.Global = []string{LSPBuildTrustAll}
	require.NoError(t, seed.AddRepo(RepoEntry{Path: repo, Name: "repo"}))
	seed.Daemon.MemoryLimit = "4GiB"
	require.NoError(t, seed.Save())

	daemon, err := LoadGlobal(path)
	require.NoError(t, err)
	require.Equal(t, LSPBuildTrustModeGlobal, daemon.LSPBuildTrustMode(root))
	return daemon
}

// Deleting the user config while the daemon runs resets build trust: the
// daemon's next save writes its roster back, but not lsp.build_trust, and a
// later save does not bring it back either.
func TestGlobalConfigSave_DeletedFileDropsBuildTrustKeepsRoster(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	repo, repo2, root := t.TempDir(), t.TempDir(), t.TempDir()
	daemon := seedTrustedConfig(t, path, repo, root)

	require.NoError(t, os.Remove(path))
	require.NoError(t, daemon.Save())

	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.NotNil(t, reloaded.FindRepoByPath(repo), "the roster is written back")
	assert.Equal(t, "4GiB", reloaded.Daemon.MemoryLimit, "other daemon-owned settings are written back")
	assert.Equal(t, LSPBuildTrustModeOff, reloaded.LSPBuildTrustMode(root))
	assert.Empty(t, reloaded.LSP.BuildTrust.Global)
	assert.Empty(t, reloaded.LSP.BuildTrust.Projects)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "build_trust")
	assert.Equal(t, LSPBuildTrustModeOff, daemon.LSPBuildTrustMode(root), "the saving instance follows the file")

	require.NoError(t, daemon.AddRepo(RepoEntry{Path: repo2, Name: "repo2"}))
	require.NoError(t, daemon.Save())
	reloaded, err = LoadGlobal(path)
	require.NoError(t, err)
	assert.NotNil(t, reloaded.FindRepoByPath(repo2))
	assert.Equal(t, LSPBuildTrustModeOff, reloaded.LSPBuildTrustMode(root), "a later save does not restore trust")
}

// An explicit trust change still writes trust when the file is missing, both
// from a fresh instance (a CLI command after the deletion) and from an
// instance that loaded the file before it was deleted.
func TestGlobalConfigSave_DeletedFileExplicitTrustIsWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	repo, root, root2 := t.TempDir(), t.TempDir(), t.TempDir()
	daemon := seedTrustedConfig(t, path, repo, root)
	require.NoError(t, os.Remove(path))

	cli, err := LoadGlobal(path)
	require.NoError(t, err)
	require.NoError(t, cli.SetLSPBuildTrust(LSPBuildTrustModeProject, root2))
	require.NoError(t, cli.Save())
	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.Equal(t, LSPBuildTrustModeProject, reloaded.LSPBuildTrustMode(root2))
	assert.Equal(t, LSPBuildTrustModeOff, reloaded.LSPBuildTrustMode(root))

	require.NoError(t, os.Remove(path))
	require.NoError(t, daemon.SetLSPBuildTrust(LSPBuildTrustModeGlobal, ""))
	require.NoError(t, daemon.Save())
	reloaded, err = LoadGlobal(path)
	require.NoError(t, err)
	assert.Equal(t, LSPBuildTrustModeGlobal, reloaded.LSPBuildTrustMode(root2))
}

// With the file present, a daemon save keeps build trust as before.
func TestGlobalConfigSave_PresentFileKeepsBuildTrust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	repo, repo2, root := t.TempDir(), t.TempDir(), t.TempDir()
	daemon := seedTrustedConfig(t, path, repo, root)

	require.NoError(t, daemon.AddRepo(RepoEntry{Path: repo2, Name: "repo2"}))
	require.NoError(t, daemon.Save())

	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.NotNil(t, reloaded.FindRepoByPath(repo2))
	assert.Equal(t, []string{LSPBuildTrustAll}, reloaded.LSP.BuildTrust.Global)
	require.Len(t, reloaded.LSP.BuildTrust.Projects, 1)
	assert.Equal(t, cleanTrustRoot(root), reloaded.LSP.BuildTrust.Projects[0].Root)
}

// Only the trust loaded from the deleted file is dropped: an entry this
// instance added after loading is written.
func TestGlobalConfigSave_DeletedFileKeepsTrustAddedSinceLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	repo, root, root2 := t.TempDir(), t.TempDir(), t.TempDir()
	daemon := seedTrustedConfig(t, path, repo, root)
	daemon.LSP.BuildTrust.Projects = append(daemon.LSP.BuildTrust.Projects, LSPBuildTrustProject{Root: root2, Servers: []string{"zls"}})

	require.NoError(t, os.Remove(path))
	require.NoError(t, daemon.Save())

	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.Empty(t, reloaded.LSP.BuildTrust.Global)
	require.Len(t, reloaded.LSP.BuildTrust.Projects, 1)
	assert.Equal(t, LSPBuildTrustProject{Root: root2, Servers: []string{"zls"}}, reloaded.LSP.BuildTrust.Projects[0])
	assert.Equal(t, reloaded.LSP.BuildTrust, daemon.LSP.BuildTrust)
}

// A file recreated by an explicit trust command after the deletion does not
// cost the daemon its roster: its next save keeps the roster and its other
// settings, and the trust exactly as the command wrote it.
func TestGlobalConfigSave_RecreatedFileKeepsRosterAndNewTrust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	repo, root, root2 := t.TempDir(), t.TempDir(), t.TempDir()
	daemon := seedTrustedConfig(t, path, repo, root)
	require.NoError(t, os.Remove(path))

	cli, err := LoadGlobal(path)
	require.NoError(t, err)
	require.NoError(t, cli.SetLSPBuildTrust(LSPBuildTrustModeProject, root2))
	require.NoError(t, cli.Save())

	require.NoError(t, daemon.Save())

	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.NotNil(t, reloaded.FindRepoByPath(repo), "the roster is kept")
	assert.Equal(t, "4GiB", reloaded.Daemon.MemoryLimit)
	assert.Empty(t, reloaded.LSP.BuildTrust.Global, "the loaded global trust stays dropped")
	require.Len(t, reloaded.LSP.BuildTrust.Projects, 1)
	assert.Equal(t, cleanTrustRoot(root2), reloaded.LSP.BuildTrust.Projects[0].Root)
	assert.Equal(t, reloaded.LSP.BuildTrust, daemon.LSP.BuildTrust)

	// The daemon now follows the recreated file: a repository another
	// process removes from it stays removed.
	other, err := LoadGlobal(path)
	require.NoError(t, err)
	require.NoError(t, other.RemoveRepo(repo))
	require.NoError(t, other.Save())
	require.NoError(t, daemon.Save())
	reloaded, err = LoadGlobal(path)
	require.NoError(t, err)
	assert.Nil(t, reloaded.FindRepoByPath(repo))
}
