package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
)

// Issue #2120: a config entry that names an already tracked checkout under a
// doubled-slash spelling must not be tracked a second time on reload.
func TestControllerReloadHealsADoubleSlashDuplicate(t *testing.T) {
	ctx := context.Background()
	c, _, _, dir := buildCatalogController(t)

	repo := filepath.Join(dir, "reload-repo")
	wtGit(t, dir, "init", "-q", "-b", "main", "--", "reload-repo")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "lib.go"),
		[]byte("package lib\n\nfunc L() {}\n"), 0o644))
	wtGit(t, repo, "add", ".")
	wtGit(t, repo, "commit", "-q", "-m", "init")

	_, err := c.Track(ctx, daemon.TrackParams{Path: repo, Name: "reload-repo"})
	require.NoError(t, err)

	sep := string(filepath.Separator)
	doubled := filepath.Dir(repo) + sep + sep + filepath.Base(repo)
	gc := c.configManager.Global()
	gc.ReplaceRepos(append(gc.ReposSnapshot(), config.RepoEntry{Path: doubled, Name: "reload-repo-dup"}))
	require.NoError(t, gc.Save())

	got := reloadCounts(t, c)
	assert.Equal(t, 0, got.Added, "the doubled-slash spelling names the tracked checkout")

	saved, err := config.LoadGlobal(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	require.Len(t, saved.Repos, 1, "the duplicate entry is dropped from the config")
	assert.Equal(t, repo, saved.Repos[0].Path, "the first spelling survives")
}
