package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// setupMultiWatcherTest creates a MultiIndexer with two repos, indexes them,
// and returns the MultiWatcher, repo dirs, and cleanup function.
func setupMultiWatcherTest(t *testing.T) (*MultiWatcher, *MultiIndexer, string, string) {
	t.Helper()

	g := graph.New()
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	cm := newTestConfigManager(t)

	// Create two repo directories.
	repoADir := filepath.Join(t.TempDir(), "repo-a")
	repoBDir := filepath.Join(t.TempDir(), "repo-b")
	require.NoError(t, os.MkdirAll(repoADir, 0o755))
	require.NoError(t, os.MkdirAll(repoBDir, 0o755))

	writeFile(t, filepath.Join(repoADir, "main.go"), `package main

func HelloA() {}
`)
	writeFile(t, filepath.Join(repoBDir, "main.go"), `package main

func HelloB() {}
`)

	// Add repos to config manager so ActiveRepos returns them.
	cm.Global().ReplaceRepos([]config.RepoEntry{
		{Path: repoADir, Name: "repo-a"},
		{Path: repoBDir, Name: "repo-b"},
	})

	mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	_, err := mi.IndexAll()
	require.NoError(t, err)

	configs := map[string]config.WatchConfig{
		"repo-a": {
			Enabled:    true,
			DebounceMs: 50,
			Exclude:    []string{"**/*.tmp"},
		},
		"repo-b": {
			Enabled:    true,
			DebounceMs: 50,
			Exclude:    []string{"**/*.tmp"},
		},
	}

	mw, err := NewMultiWatcher(mi, configs, zap.NewNop())
	require.NoError(t, err)

	return mw, mi, repoADir, repoBDir
}
