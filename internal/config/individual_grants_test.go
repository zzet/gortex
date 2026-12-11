package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepoFileGrantsSurviveGlobalConfigSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("repos:\n  - name: example\n    path: /example\n    file_grants:\n      - path: /selected.md\n        target: /selected.md\n        identity: example-file-id\n"), 0600))
	global, err := LoadGlobal(path)
	require.NoError(t, err)
	require.NoError(t, global.Save())
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(saved), "example-file-id")
}

func TestIndividualFileGrantsFollowActiveProject(t *testing.T) {
	shared := RepoEntry{Name: "owner", Path: "/repo"}
	approved := shared
	approved.FileGrants = []FileGrant{{Path: "/note.md"}}
	projects := map[string]ProjectConfig{"private": {Repos: []RepoEntry{approved}}, "public": {Repos: []RepoEntry{shared}}}
	for _, name := range []string{"private", "public", "invalid", ""} {
		cfg := &GlobalConfig{Repos: []RepoEntry{shared}, Projects: projects, ActiveProject: name}
		require.Equal(t, name == "private", len(cfg.GrantedFileRepos()) > 0, name)
	}
}
