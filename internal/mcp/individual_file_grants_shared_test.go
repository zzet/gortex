package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/zzet/gortex/internal/config"
)

func configureTestFileGrants(t *testing.T, server *Server, repo, prefix string, grants []config.FileGrant) func([]config.FileGrant) {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	write := func(grants []config.FileGrant) {
		t.Helper()
		body, err := yaml.Marshal(map[string]any{"repos": []config.RepoEntry{{
			Name: prefix, Path: repo, FileGrants: grants,
		}}})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(configPath, body, 0600))
	}
	write(grants)
	manager, err := config.NewConfigManager(configPath)
	require.NoError(t, err)
	server.configManager = manager
	return func(grants []config.FileGrant) {
		write(grants)
		require.NoError(t, manager.Reload())
	}
}
