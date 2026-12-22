//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/search"
)

// stageGate is a progress reporter that holds the indexer at the first tick
// of one stage until released.
type stageGate struct {
	stage   string
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

func newStageGate(stage string) *stageGate {
	return &stageGate{stage: stage, reached: make(chan struct{}), release: make(chan struct{})}
}

func (g *stageGate) Report(stage string, _, _ int) {
	if stage != g.stage {
		return
	}
	g.once.Do(func() {
		close(g.reached)
		<-g.release
	})
}

// TestRetrackRepoAnswersRebuilding holds a warmup whole-repo re-track after
// its parse stage and checks the repository reads as rebuilding, with its
// own file progress, for the evict-to-publish window; that a second loading
// repository keeps its own state; and that publication ends the rebuild.
func TestRetrackRepoAnswersRebuilding(t *testing.T) {
	dir := t.TempDir()
	repoPath := filepath.Join(dir, "repo")
	other := filepath.Join(dir, "other")
	writeRepoLoadSource(t, repoPath)
	writeFile(t, filepath.Join(repoPath, "b.go"), "package main\n\nfunc B() {}\n")
	writeRepoLoadSource(t, other)

	cfgPath := filepath.Join(dir, "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: repoPath, Name: "repo"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	first := NewMultiIndexer(graph.Store(s), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	_, err = first.IndexAll()
	require.NoError(t, err)
	prior := first.FileMtimes("repo")

	// The restart: a fresh indexer over the same store, warmup forced to
	// re-track the whole repository.
	t.Setenv("GORTEX_WARMUP_FULL_RETRACK", "1")
	mi := NewMultiIndexer(graph.Store(s), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	mi.ExpectRepos([]config.RepoEntry{{Path: repoPath, Name: "repo"}, {Path: other}})
	mi.StartRepoLoad(repoPath)
	mi.StartRepoLoad(other)

	gate := newStageGate("resolving references")
	ctx := progress.WithReporter(context.Background(), gate)
	done := make(chan error, 1)
	var res *IndexResult
	go func() {
		var e error
		res, e = mi.ReconcileRepoCtx(ctx, config.RepoEntry{Path: repoPath, Name: "repo"}, prior)
		done <- e
	}()
	select {
	case <-gate.reached:
	case e := <-done:
		t.Fatalf("the re-track finished before reaching the gate: %v", e)
	case <-time.After(30 * time.Second):
		t.Fatal("the re-track never reached the gate")
	}

	rec, ok := mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	assert.Equal(t, RepoLoadRebuilding, rec.State)
	assert.True(t, rec.State.Loading(), "a rebuilding repository is still loading for every admission check")
	stage, filesDone, filesTotal, percent, rebuilding := rec.RebuildProgress()
	require.True(t, rebuilding)
	assert.Equal(t, "resolving references", stage)
	assert.Equal(t, 2, filesTotal)
	assert.Equal(t, 2, filesDone)
	assert.Equal(t, 99, percent, "a rebuild reads below 100% until it publishes")
	pending, isPending := mi.PendingRepoForPath(filepath.Join(repoPath, "main.go"))
	require.True(t, isPending, "a path in a rebuilding repository is pending, never untracked")
	assert.Equal(t, RepoLoadRebuilding, pending.State)

	otherRec, _ := mi.RepoLoadFor(other)
	assert.Equal(t, RepoLoadRunning, otherRec.State)
	_, _, _, _, otherRebuilding := otherRec.RebuildProgress()
	assert.False(t, otherRebuilding)

	close(gate.release)
	require.NoError(t, <-done)
	require.NotNil(t, res)
	assert.True(t, res.FullRetrack)
	rec, _ = mi.RepoLoadFor(repoPath)
	assert.Equal(t, RepoLoadReady, rec.State)
	_, _, _, _, rebuilding = rec.RebuildProgress()
	assert.False(t, rebuilding)
}

// TestRetrackRebuildingClearsOnFailure pins the rebuilding transitions: only
// a running warmup job can start one, its progress reads through record
// copies, and a failed job leaves failed with its reason, not rebuilding.
func TestRetrackRebuildingClearsOnFailure(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	root, queued := t.TempDir(), t.TempDir()
	mi.ExpectRepos([]config.RepoEntry{{Path: root}, {Path: queued}})

	assert.Nil(t, mi.BeginRepoRebuild(queued), "a queued repository is not re-tracking")
	rec, _ := mi.RepoLoadFor(queued)
	assert.Equal(t, RepoLoadQueued, rec.State)

	mi.StartRepoLoad(root)
	reporter := mi.BeginRepoRebuild(root)
	require.NotNil(t, reporter)
	rec, _ = mi.RepoLoadFor(root)
	stage, _, _, percent, ok := rec.RebuildProgress()
	require.True(t, ok)
	assert.Equal(t, "evicting", stage, "before the first tick the rebuild is evicting")
	assert.Zero(t, percent)

	reporter.Report("parsing", 3, 12)
	reporter.Report("resolving references", 0, 0)
	stage, filesDone, filesTotal, percent, _ := rec.RebuildProgress()
	assert.Equal(t, "resolving references", stage, "a record read before the tick sees it")
	assert.Equal(t, 3, filesDone)
	assert.Equal(t, 12, filesTotal)
	assert.Equal(t, 25, percent)
	assert.Nil(t, mi.BeginRepoRebuild(root), "a rebuild does not restart itself")

	mi.FinishRepoLoad(root, errors.New("re-track failed"))
	rec, _ = mi.RepoLoadFor(root)
	assert.Equal(t, RepoLoadFailed, rec.State)
	assert.Equal(t, "re-track failed", rec.Reason)
	_, _, _, _, ok = rec.RebuildProgress()
	assert.False(t, ok)
}
