package lsp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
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

	trustFor := func(root string) config.LSPBuildTrust {
		trust, _ := loadUserBuildTrust(root)
		return trust
	}
	a := filepath.Join(t.TempDir(), "aaaa")
	b := filepath.Join(filepath.Dir(a), "bbbb")

	write(a)
	require.True(t, trustFor(a).Trusts(a, "zls"))
	require.False(t, trustFor(b).Trusts(b, "zls"))

	write(b)
	require.True(t, trustFor(b).Trusts(b, "zls"), "the rewritten config trusts b")
	require.False(t, trustFor(a).Trusts(a, "zls"), "the rewritten config no longer trusts a")
}

// TestUserBuildTrustHonorsXDGConfigHome verifies that loadUserBuildTrust reads
// config.yaml from XDG_CONFIG_HOME/gortex when set.
func TestUserBuildTrustHonorsXDGConfigHome(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	cfgDir := filepath.Join(xdg, "gortex")
	require.NoError(t, os.MkdirAll(cfgDir, 0o700))

	repo := filepath.Join(t.TempDir(), "repo")
	cfg := filepath.Join(cfgDir, "config.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte("lsp:\n  build_trust:\n    projects:\n      - root: "+repo+"\n"), 0o600))

	trust, inside := loadUserBuildTrust(repo)
	require.Empty(t, inside)
	require.True(t, trust.Trusts(repo, "zls"))
}
