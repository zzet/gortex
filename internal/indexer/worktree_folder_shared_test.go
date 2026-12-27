package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reconcile"
)

// writeLinkedFolder writes the files that make root the linked worktree of the
// entry it returns.
func writeLinkedFolder(tb testing.TB, common, name, root string) store_sqlite.Checkout {
	tb.Helper()
	admin := filepath.Join(common, "worktrees", name)
	require.NoError(tb, os.MkdirAll(admin, 0o755))
	require.NoError(tb, os.MkdirAll(root, 0o755))
	require.NoError(tb, os.WriteFile(filepath.Join(admin, "commondir"), []byte("../..\n"), 0o644))
	require.NoError(tb, os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: "+admin+"\n"), 0o644))
	return store_sqlite.Checkout{
		CheckoutID: name, RootPath: root, GitDir: admin, AdminName: name,
		EffectiveMode: store_sqlite.CheckoutModeAutomatic,
	}
}

func TestVerifyCheckoutFolder(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "users", "me")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	common := filepath.Join(base, "repo", ".git")

	hidden := writeLinkedFolder(t, common, "hidden", filepath.Join(home, ".codex", "worktrees", "a"))
	assert.NoError(t, VerifyCheckoutFolder(nil, hidden), "agents keep worktrees in hidden folders")

	// An accepted folder is refused as soon as its .git file is another one.
	marker := filepath.Join(hidden.RootPath, ".git")
	good, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(marker, []byte("gitdir: elsewhere\n"), 0o644))
	assert.ErrorIs(t, VerifyCheckoutFolder(nil, hidden), gitstate.ErrWorktreeNotLinked)
	require.NoError(t, os.WriteFile(marker, good, 0o644))
	require.NoError(t, VerifyCheckoutFolder(nil, hidden))
	require.NoError(t, os.Remove(marker))
	assert.ErrorIs(t, VerifyCheckoutFolder(nil, hidden), gitstate.ErrWorktreeNotLinked)
	require.NoError(t, os.WriteFile(marker, good, 0o644))

	atHome := writeLinkedFolder(t, common, "home", home)
	above := writeLinkedFolder(t, common, "above", filepath.Dir(home))
	for _, checkout := range []store_sqlite.Checkout{atHome, above} {
		assert.ErrorIs(t, VerifyCheckoutFolder(nil, checkout), reconcile.ErrRootRefused, checkout.RootPath)
	}

	cfgPath := filepath.Join(base, "config.yaml")
	global := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: home, Name: "home", AllowBroadRoot: true}}}
	global.SetConfigPath(cfgPath)
	require.NoError(t, global.Save())
	cfg, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	assert.NoError(t, VerifyCheckoutFolder(cfg, atHome), "the user opted in for this folder")
	assert.ErrorIs(t, VerifyCheckoutFolder(cfg, above), reconcile.ErrRootRefused)

	gone := hidden
	gone.RootPath = filepath.Join(base, "away")
	assert.NoError(t, VerifyCheckoutFolder(nil, gone), "a folder that is away has its own handling")

	// Missing for the file system, and the hidden worktree once cleaned.
	sep := string(filepath.Separator)
	gone.RootPath = filepath.Join(base, "away") + sep + ".." + sep + "users"
	assert.ErrorIs(t, VerifyCheckoutFolder(nil, gone), gitstate.ErrWorktreeNotLinked)
}

func BenchmarkVerifyCheckoutFolder(b *testing.B) {
	base := b.TempDir()
	checkout := writeLinkedFolder(b, filepath.Join(base, "repo", ".git"), "wt", filepath.Join(base, "wt"))
	for b.Loop() {
		if err := VerifyCheckoutFolder(nil, checkout); err != nil {
			b.Fatal(err)
		}
	}
}
