package lsp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestUserBuildTrustSeesSameSizeRewrite: a user config rewritten with content
// of the same size inside one file-timestamp tick is still re-read. Filesystems
// with coarse timestamps (seen on Windows) otherwise kept serving the previous
// trust settings.
func TestUserBuildTrustSeesSameSizeRewrite(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	prev := userConfigPath
	userConfigPath = func() string { return cfg }
	t.Cleanup(func() { userConfigPath = prev })

	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	write := func(root string) {
		t.Helper()
		body := "lsp:\n  build_trust:\n    projects:\n      - root: " + root + "\n"
		require.NoError(t, os.WriteFile(cfg, []byte(body), 0o600))
		require.NoError(t, os.Chtimes(cfg, stamp, stamp))
	}

	a := filepath.Join(t.TempDir(), "aaaa")
	b := filepath.Join(filepath.Dir(a), "bbbb")

	write(a)
	require.True(t, loadUserBuildTrust().Trusts(a, "zls"))
	require.False(t, loadUserBuildTrust().Trusts(b, "zls"))

	write(b)
	require.True(t, loadUserBuildTrust().Trusts(b, "zls"), "the rewritten config trusts b")
	require.False(t, loadUserBuildTrust().Trusts(a, "zls"), "the rewritten config no longer trusts a")
}

// TestUserBuildTrustFollowsConfiguredPath verifies that when a daemon loads a
// non-default config via --config, lsp.build_trust follows that file and
// reloads when it changes, while clearing the override restores the default.
func TestUserBuildTrustFollowsConfiguredPath(t *testing.T) {
	dir := t.TempDir()
	defaultCfg := filepath.Join(dir, "default.yaml")
	customCfg := filepath.Join(dir, "daemon.yaml")
	repo := filepath.Join(dir, "repo")
	other := filepath.Join(dir, "other")

	require.NoError(t, os.WriteFile(defaultCfg, []byte("repos: []\n"), 0o600))
	require.NoError(t, os.WriteFile(customCfg, []byte("lsp:\n  build_trust:\n    projects:\n      - root: "+repo+"\n"), 0o600))

	prev := userConfigPath
	userConfigPath = func() string { return defaultCfg }
	t.Cleanup(func() {
		SetUserConfigPath("")
		userConfigPath = prev
	})

	require.False(t, loadUserBuildTrust().Trusts(repo, "zls"), "default config does not trust repo")

	SetUserConfigPath(customCfg)
	require.True(t, loadUserBuildTrust().Trusts(repo, "zls"), "custom daemon config trusts repo")
	require.False(t, loadUserBuildTrust().Trusts(other, "zls"))

	require.NoError(t, os.WriteFile(customCfg, []byte("lsp:\n  build_trust:\n    projects:\n      - root: "+other+"\n"), 0o600))
	require.True(t, loadUserBuildTrust().Trusts(other, "zls"), "rewritten custom config reloads live")
	require.False(t, loadUserBuildTrust().Trusts(repo, "zls"))

	SetUserConfigPath("")
	require.False(t, loadUserBuildTrust().Trusts(other, "zls"), "clearing override returns to default config")
}
