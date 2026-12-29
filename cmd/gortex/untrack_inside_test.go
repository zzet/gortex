package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/textsafe"
)

func TestEnclosingRepoPathPicksTheClosestRepository(t *testing.T) {
	outer := t.TempDir()
	inner := filepath.Join(outer, "inner")
	below := filepath.Join(inner, "below")
	require.NoError(t, os.MkdirAll(below, 0o755))
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: inner}, {Path: outer}}}

	assert.Equal(t, inner, enclosingRepoPath(gc, below))
	assert.Equal(t, outer, enclosingRepoPath(gc, filepath.Join(outer, "other")))
	assert.Empty(t, enclosingRepoPath(gc, t.TempDir()))
	assert.Empty(t, enclosingRepoPath(gc, "a-prefix"))

	require.NoError(t, os.Mkdir(filepath.Join(below, ".git"), 0o755))
	assert.Empty(t, enclosingRepoPath(gc, below), "a repository of its own")
	assert.Empty(t, enclosingRepoPath(gc, filepath.Join(below, "deeper")), "below a repository of its own")
}

func TestReportNotTrackedNamesTheEnclosingRepository(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	gc, err := config.LoadGlobal()
	require.NoError(t, err)
	gc.Repos = []config.RepoEntry{{Path: root}}
	require.NoError(t, gc.Save())

	var out bytes.Buffer
	require.NoError(t, reportNotTracked(&out, nested))
	assert.Contains(t, out.String(), nested+" is not tracked; nothing was removed")
	assert.Contains(t, out.String(), "To remove that repository: gortex untrack "+textsafe.ShellArg(root, "<path>"))

	gc, err = config.LoadGlobal()
	require.NoError(t, err)
	assert.Len(t, gc.Repos, 1)
}
