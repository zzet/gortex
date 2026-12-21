package indexer

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

type gitWatcherStateStore struct {
	graph.Store
	mu     sync.Mutex
	states []graph.RepoIndexState
}

func (store *gitWatcherStateStore) SetRepoIndexState(state graph.RepoIndexState) error {
	store.mu.Lock()
	store.states = append(store.states, state)
	store.mu.Unlock()
	return nil
}

func (store *gitWatcherStateStore) snapshotStates() []graph.RepoIndexState {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]graph.RepoIndexState(nil), store.states...)
}

func gitWatcherBoundaryIndexer(t *testing.T, store graph.Store, repoPath, prefix string) *Indexer {
	t.Helper()
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	cfg := config.Default()
	cfg.Index.Workers = 1
	idx := New(store, registry, cfg.Index, zap.NewNop())
	idx.SetRepoPrefix(prefix)
	idx.rootPath = repoPath
	return idx
}

func runGitWatcherGit(t *testing.T, repoPath string, args ...string) string {
	t.Helper()
	commandArgs := append([]string{"-C", repoPath}, args...)
	cmd := exec.Command("git", commandArgs...)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), output)
	return strings.TrimSpace(string(output))
}

func initGitWatcherRepo(t *testing.T) (string, string) {
	t.Helper()
	repoPath := t.TempDir()
	runGitWatcherGit(t, repoPath, "init")
	runGitWatcherGit(t, repoPath, "config", "user.name", "Gortex Test")
	runGitWatcherGit(t, repoPath, "config", "user.email", "gortex@example.invalid")
	runGitWatcherGit(t, repoPath, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(repoPath, "main.go"), []byte("package main\n"), 0o644))
	runGitWatcherGit(t, repoPath, "add", "main.go")
	runGitWatcherGit(t, repoPath, "commit", "-m", "initial")
	return repoPath, runGitWatcherGit(t, repoPath, "rev-parse", "HEAD")
}
