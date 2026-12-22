package mcp

import (
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

func nativeFileURI(path string) string {
	slashPath := filepath.ToSlash(path)
	if runtime.GOOS == "windows" && !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	return (&url.URL{Scheme: "file", Path: slashPath}).String()
}

func setupContractMultiRepoServer(t *testing.T, names ...string) (*Server, *graph.Graph) {
	t.Helper()
	workspace := t.TempDir()
	entries := make([]config.RepoEntry, 0, len(names))
	for _, name := range names {
		root := filepath.Join(workspace, name)
		require.NoError(t, os.MkdirAll(root, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc Existing() {}\n"), 0o644))
		entries = append(entries, config.RepoEntry{Path: root, Name: name})
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	global := &config.GlobalConfig{Repos: entries}
	global.SetConfigPath(configPath)
	require.NoError(t, global.Save())
	manager, err := config.NewConfigManager(configPath)
	require.NoError(t, err)

	g := graph.New()
	multi := indexer.NewMultiIndexer(g, testRegistry(), search.NewNull(), manager, zap.NewNop())
	registerMCPFixtureRepos(t, multi, manager)

	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
	srv.multiIndexer = multi
	srv.RunAnalysis()
	return srv, g
}
