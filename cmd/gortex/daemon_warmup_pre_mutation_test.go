package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// restartWarmupFixture runs f's first warmup, closes its multi-indexer and
// swaps in a fresh one over the same store and config, as a daemon restart
// sees them: every repository has persisted mtimes and none is registered.
func restartWarmupFixture(t *testing.T, f *warmupWALRetryFixture) {
	t.Helper()
	watcher, first := warmupDaemonStateContext(context.Background(), f.state, zap.NewNop(), func() {}, nil)
	if watcher != nil {
		require.NoError(t, watcher.Stop())
	}
	require.Equal(t, len(f.repos), first.reposChanged, "the first warmup indexes every repository")
	require.NoError(t, f.mi.Close(context.Background()))
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	f.mi = indexer.NewMultiIndexer(f.g, reg, search.NewNull(), f.state.configManager, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, f.mi.Close(context.Background())) })
	f.state = &daemonState{graph: f.g, multiIndexer: f.mi, configManager: f.state.configManager}
}

// warmupOutcome is what the restarted warmup decided about the workspace.
type warmupOutcome struct {
	changedRepos  int64
	exactFrontier bool
}

func runObservedWarmup(t *testing.T, f *warmupWALRetryFixture) warmupOutcome {
	t.Helper()
	core, logs := observer.New(zap.InfoLevel)
	watcher, _ := warmupDaemonStateContext(context.Background(), f.state, zap.New(core), func() {}, nil)
	if watcher != nil {
		t.Cleanup(func() { _ = watcher.Stop() })
	}
	var out warmupOutcome
	sawChanges, sawFrontier := false, false
	for _, event := range logs.All() {
		switch event.Message {
		case "daemon: warmup change detection":
			out.changedRepos, sawChanges = event.ContextMap()["changed_repos"].(int64)
		case "daemon: warmup delta frontier":
			out.exactFrontier, sawFrontier = event.ContextMap()["exact"].(bool)
		}
	}
	require.True(t, sawChanges && sawFrontier, "the warmup never reported its change detection")
	return out
}

func touchGoFile(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(path, later, later))
}

// addGoFiles gives a repository enough files that editing one stays a scoped
// reconcile: a change to more than 40% of a repository is a full retrack,
// which ends the exact frontier on its own.
func addGoFiles(t *testing.T, repo string) {
	t.Helper()
	for i := range 4 {
		name := fmt.Sprintf("f%d.go", i)
		require.NoError(t, os.WriteFile(filepath.Join(repo, name), []byte(fmt.Sprintf("package a\nfunc F%d() {}\n", i)), 0o644))
	}
}

func requireLoadRefusedBeforeMutation(t *testing.T, f *warmupWALRetryFixture, name string) {
	t.Helper()
	load, ok := f.mi.RepoLoadFor(f.repos[name])
	require.True(t, ok)
	assert.Equal(t, indexer.RepoLoadFailed, load.State)
	assert.Contains(t, load.Reason, "repository mutation coordinator is closed")
	assert.Nil(t, f.mi.GetMetadata(name))
}

// A repository whose mutation lane refuses its startup load wrote nothing, so
// it must not cost the other repositories the warm-restart fast path or the
// exact delta frontier. A failure the lane did not refuse at admission may
// have written part of a repository and still invalidates both.
func TestWarmupLoadRefusedBeforeMutationKeepsWarmRestartAccounting(t *testing.T) {
	t.Run("refused reconcile keeps the fast path", func(t *testing.T) {
		f := newWarmupWALRetryFixture(t, "a", "b", "c")
		restartWarmupFixture(t, f)
		nodesBefore := len(f.g.GetRepoNodes("a"))
		require.NotZero(t, nodesBefore)
		f.mi.CloseRepositoryMutationAdmissionForTest("a")

		out := runObservedWarmup(t, f)

		assert.Zero(t, out.changedRepos, "a refused reconcile was counted as a change")
		requireLoadRefusedBeforeMutation(t, f, "a")
		assert.Len(t, f.g.GetRepoNodes("a"), nodesBefore, "the refused reconcile touched the graph")
		assert.NotNil(t, f.mi.GetMetadata("b"))
		assert.NotNil(t, f.mi.GetMetadata("c"))
	})

	t.Run("refused track keeps the fast path", func(t *testing.T) {
		f := newWarmupWALRetryFixture(t, "a", "b")
		restartWarmupFixture(t, f)
		// d is configured after the store last saw the workspace, so its load
		// is a cold track rather than a reconcile.
		d := filepath.Join(filepath.Dir(f.repos["a"]), "d")
		require.NoError(t, os.MkdirAll(d, 0o755))
		touchGoFile(t, filepath.Join(d, "main.go"), "package d\nfunc D() {}\n")
		f.repos["d"] = d
		f.state.configManager.Global().ReplaceRepos(append(f.state.configManager.Global().ReposSnapshot(),
			config.RepoEntry{Path: d, Name: "d"}))
		f.mi.CloseRepositoryMutationAdmissionForTest("d")

		out := runObservedWarmup(t, f)

		assert.Zero(t, out.changedRepos, "a refused track was counted as a change")
		requireLoadRefusedBeforeMutation(t, f, "d")
		assert.Empty(t, f.g.GetRepoNodes("d"), "the refused track touched the graph")
	})

	t.Run("refusal keeps the exact frontier of a changed repository", func(t *testing.T) {
		f := newWarmupWALRetryFixture(t, "a", "b", "c")
		addGoFiles(t, f.repos["b"])
		restartWarmupFixture(t, f)
		touchGoFile(t, filepath.Join(f.repos["b"], "main.go"), "package a\nfunc A() {}\nfunc B() {}\n")
		f.mi.CloseRepositoryMutationAdmissionForTest("a")

		out := runObservedWarmup(t, f)

		assert.Equal(t, int64(1), out.changedRepos, "only the edited repository changed")
		assert.True(t, out.exactFrontier, "a refused load dropped the exact delta frontier")
		requireLoadRefusedBeforeMutation(t, f, "a")
	})

	t.Run("another load failure still invalidates", func(t *testing.T) {
		f := newWarmupWALRetryFixture(t, "a", "b", "c")
		addGoFiles(t, f.repos["b"])
		restartWarmupFixture(t, f)
		touchGoFile(t, filepath.Join(f.repos["b"], "main.go"), "package a\nfunc A() {}\nfunc B() {}\n")
		require.NoError(t, os.RemoveAll(f.repos["c"]))

		out := runObservedWarmup(t, f)

		assert.Equal(t, int64(2), out.changedRepos, "a failed load is counted as a possible change")
		assert.False(t, out.exactFrontier, "a failed load kept the exact delta frontier")
		load, ok := f.mi.RepoLoadFor(f.repos["c"])
		require.True(t, ok)
		assert.NotEqual(t, indexer.RepoLoadReady, load.State)
	})
}
