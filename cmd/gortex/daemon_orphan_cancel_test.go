package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// Admission is held before real SQL work. This distinguishes lost cancellation
// from an expensive purge already in progress; no large fixture is needed.
type admittedOrphanPurge struct {
	*store_sqlite.Store
	entered      chan struct{}
	release      chan struct{}
	once         sync.Once
	legacy       atomic.Int32
	drainEntered chan struct{}
	drainRelease chan struct{}
}

func (p *admittedOrphanPurge) admit() { p.once.Do(func() { close(p.entered) }); <-p.release }
func (p *admittedOrphanPurge) PurgeRepo(prefix string) error {
	p.legacy.Add(1)
	p.admit()
	return p.Store.PurgeRepo(prefix)
}
func (p *admittedOrphanPurge) PurgeRepoContext(ctx context.Context, prefix string) error {
	p.admit()
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.Store.PurgeRepo(prefix)
}

func (p *admittedOrphanPurge) ResumeStartupOrphan(ctx context.Context, prefix string, resume *store_sqlite.StartupOrphanResume, committed func(string, int)) error {
	return p.Store.ResumeStartupOrphan(ctx, prefix, resume, func(phase string, n int) {
		committed(phase, n)
		if phase == "finalizing" {
			p.admit()
		}
	})
}

func (p *admittedOrphanPurge) DrainStartupOrphanBaseRowsContext(ctx context.Context, prefix string, committed func(string, int)) error {
	if p.drainEntered != nil {
		close(p.drainEntered)
		select {
		case <-p.drainRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return p.Store.DrainStartupOrphanBaseRowsContext(ctx, prefix, committed)
}

func TestWarmupOrphanPurgeRetainsCancellationAtAdmission(t *testing.T) {
	root := t.TempDir()
	store, err := store_sqlite.Open(filepath.Join(root, "tiny.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	const id = "gone/main.go::RetainedOnCancel"
	store.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: "RetainedOnCancel", FilePath: "gone/main.go", RepoPrefix: "gone"})
	require.NotNil(t, store.GetNode(id))
	cm, err := config.NewConfigManager(filepath.Join(root, "config.yaml"))
	require.NoError(t, err)
	cm.Global().ReplaceRepos(nil)
	registry := parser.NewRegistry()
	mi := indexer.NewMultiIndexer(store, registry, nil, cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	purger := &admittedOrphanPurge{Store: store, entered: make(chan struct{}), release: make(chan struct{})}
	state := &daemonState{graph: purger, multiIndexer: mi, configManager: cm}
	task := newDaemonWarmup(context.Background())
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(purger.release) }) }
	t.Cleanup(func() { task.cancel(); release(); task.wait() })
	require.True(t, task.start(func(ctx context.Context) { warmupDaemonStateContext(ctx, state, zap.NewNop(), nil, nil) }))
	select {
	case <-purger.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("tiny orphan purge did not enter admission")
	}
	task.cancel()
	release()
	joined := make(chan struct{})
	go func() { task.wait(); close(joined) }()
	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("tiny canceled warmup did not join")
	}
	require.NotNil(t, store.GetNode(id), "canceled admission must not delete a real orphan row")
	require.Zero(t, purger.legacy.Load(), "context-aware maintenance must receive the producer lifetime")
}

// Hold the final sweep after real bounded chunks have committed. A configured
// survivor must be queryable while the generic purge is still pending.
func TestWarmupServesConfiguredRepoWhileOrphanPurgeIsPending(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "survivor")
	const orphan = "gone"
	nodes := make([]*graph.Node, 1100)
	for i := range nodes {
		name := fmt.Sprintf("Old%04d", i)
		nodes[i] = &graph.Node{
			ID: "gone/main.go::" + name, Name: name, Kind: graph.KindFunction,
			FilePath: "gone/main.go", RepoPrefix: orphan,
		}
	}
	// A file sentinel is retained by the base drain and removed by the
	// residue walker before the marker-only final transaction.
	f.g.AddNode(&graph.Node{ID: "gone/main.go", Name: "main.go", Kind: graph.KindFile, FilePath: "gone/main.go", RepoPrefix: orphan, Language: "go"})
	f.g.AddBatch(nodes, nil)
	require.Equal(t, []string{orphan}, f.g.OrphanRepoPrefixes([]string{"survivor"}))

	purger := &admittedOrphanPurge{
		Store: f.g, entered: make(chan struct{}), release: make(chan struct{}),
		drainEntered: make(chan struct{}), drainRelease: make(chan struct{}),
	}
	f.state.graph = purger
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	f.state.orphanTask = newDaemonWarmup(ctx)
	release := sync.OnceFunc(func() { close(purger.release) })
	releaseDrain := sync.OnceFunc(func() { close(purger.drainRelease) })
	ready := make(chan struct{})
	markReady := sync.OnceFunc(func() { close(ready) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		watcher, _ := warmupDaemonStateContext(ctx, f.state, zap.NewNop(), markReady, nil)
		if watcher != nil {
			_ = watcher.Stop()
		}
	}()
	t.Cleanup(func() {
		cancel()
		releaseDrain()
		release()
		<-done
		f.state.orphanTask.wait()
	})
	select {
	case <-purger.drainEntered:
	case <-ctx.Done():
		t.Fatal("generic orphan drain was never admitted")
	}
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("configured survivor did not reach readiness before generic orphan purge completed")
	}
	require.NotNil(t, f.g.GetNode("survivor/main.go::A"))
	require.Len(t, f.g.GetRepoNodes(orphan), len(nodes)+1, "readiness must precede the first orphan delete")
	releaseDrain()
	select {
	case <-purger.entered:
	case <-ctx.Done():
		t.Fatal("generic orphan drain did not reach the final sweep")
	}
	ctl := &realController{
		graph: f.g, multiIndexer: f.mi, configManager: f.state.configManager,
		orphanPurge: f.state.orphanPurge.Load,
	}
	status, err := ctl.Status(ctx)
	require.NoError(t, err)
	require.NotNil(t, status.OrphanPurge)
	require.Equal(t, orphan, status.OrphanPurge.Prefix)
	require.Equal(t, "finalizing", status.OrphanPurge.Phase)
	require.Positive(t, status.OrphanPurge.NodesRemoved, "status must count committed chunks")
	require.Empty(t, f.g.GetRepoNodes(orphan), "residue walker must remove the sentinel before the final cut")
	require.True(t, f.g.StartupOrphanPending(orphan), "the final cut still owns the durable fence")
	release()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("warmup did not join after releasing the generic purge")
	}
	f.state.orphanTask.wait()
	status, err = ctl.Status(ctx)
	require.NoError(t, err)
	require.NotNil(t, status.OrphanPurge)
	require.Equal(t, "completed", status.OrphanPurge.Phase)
	require.Equal(t, len(nodes), status.OrphanPurge.NodesRemoved)
	require.Empty(t, f.g.OrphanRepoPrefixes([]string{"survivor"}))
	require.NotNil(t, f.g.GetNode("survivor/main.go::A"))
}

// A pending generic purge must either fence same-prefix tracking until its
// last write or yield authority. It must never erase a newly published row.
func TestWarmupOrphanPurgePreservesRetrackedPrefix(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "survivor")
	const prefix = "gone"
	const oldID = "gone/old.go::Old"
	const newID = "gone/main.go::Fresh"
	f.g.AddNode(&graph.Node{ID: oldID, Kind: graph.KindFunction, Name: "Old", FilePath: "gone/old.go", RepoPrefix: prefix})
	require.Equal(t, []string{prefix}, f.g.OrphanRepoPrefixes([]string{"survivor"}))

	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package fresh\nfunc Fresh() {}\n"), 0o600))
	entry := config.RepoEntry{Path: root, Name: prefix}
	purger := &admittedOrphanPurge{Store: f.g, entered: make(chan struct{}), release: make(chan struct{})}
	f.state.graph = purger
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	f.state.orphanTask = newDaemonWarmup(ctx)
	release := sync.OnceFunc(func() { close(purger.release) })
	warmup := make(chan struct{})
	go func() {
		defer close(warmup)
		watcher, _ := warmupDaemonStateContext(ctx, f.state, zap.NewNop(), func() {}, nil)
		if watcher != nil {
			_ = watcher.Stop()
		}
	}()
	t.Cleanup(func() {
		cancel()
		release()
		<-warmup
		f.state.orphanTask.wait()
	})
	select {
	case <-purger.entered:
	case <-ctx.Done():
		t.Fatal("generic orphan purge was never admitted")
	}

	tracked := make(chan error, 1)
	trackDone := make(chan struct{})
	go func() {
		defer close(trackDone)
		_, err := f.mi.TrackRepoCtx(ctx, entry)
		tracked <- err
	}()
	t.Cleanup(func() {
		cancel()
		release()
		<-trackDone
	})
	require.Eventually(t, func() bool {
		lane, ok := f.mi.RepositoryLane(prefix)
		return ok && lane.LaneWaiting > 0
	}, 3*time.Second, 10*time.Millisecond, "real track did not wait for the pending purge lane")
	require.Nil(t, f.g.GetNode(newID), "waiting track published a row before cleanup")
	release()
	select {
	case err := <-tracked:
		require.NoError(t, err, "same-prefix track did not succeed after the purge released its lane")
	case <-ctx.Done():
		t.Fatal("same-prefix track did not finish")
	}
	<-trackDone
	select {
	case <-warmup:
	case <-ctx.Done():
		t.Fatal("old generic purge did not join")
	}
	f.state.orphanTask.wait()
	purge := f.state.orphanPurge.Load()
	require.NotNil(t, purge)
	require.Equal(t, "completed", purge.Phase)
	require.Nil(t, f.g.GetNode(oldID))
	require.NotNil(t, f.g.GetNode(newID), "generic purge erased the newly tracked row")
}

type deferredStartupOrphanStore struct {
	*store_sqlite.Store
	finalized bool
	cancel    context.CancelFunc
}

func (s *deferredStartupOrphanStore) DrainStartupOrphanBaseRowsContext(context.Context, string, func(string, int)) error {
	s.cancel()
	return store_sqlite.ErrStartupOrphanDeferred
}

func (s *deferredStartupOrphanStore) ResumeStartupOrphan(ctx context.Context, prefix string, resume *store_sqlite.StartupOrphanResume, committed func(string, int)) error {
	s.finalized = true
	return s.Store.ResumeStartupOrphan(ctx, prefix, resume, committed)
}

func TestStartupOrphanDeferralSkipsFinalSweep(t *testing.T) {
	f := newWarmupWALRetryFixture(t)
	const oldID = "gone/main.go::Old"
	f.g.AddNode(&graph.Node{ID: oldID, Kind: graph.KindFunction, RepoPrefix: "gone", FilePath: "gone/main.go"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := &deferredStartupOrphanStore{Store: f.g, cancel: cancel}
	f.state.graph = store
	f.state.purgeStartupOrphans(ctx, zap.NewNop(), nil, nil, nil)
	require.False(t, store.finalized)
	require.NotNil(t, f.g.GetNode(oldID))
	status := f.state.orphanPurge.Load()
	require.NotNil(t, status)
	require.Equal(t, "deferred", status.Phase)
	require.Zero(t, status.NodesRemoved)
}

func TestStartupOrphanCancellationKeepsCommittedProgress(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "survivor")
	const prefix = "gone"
	nodes := make([]*graph.Node, 1801)
	for i := range nodes {
		name := fmt.Sprintf("Old%04d", i)
		nodes[i] = &graph.Node{
			ID: "gone/main.go::" + name, Name: name, Kind: graph.KindFunction,
			FilePath: "gone/main.go", RepoPrefix: prefix,
		}
	}
	f.g.AddBatch(nodes, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	task := newDaemonWarmup(ctx)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	pause := sync.OnceFunc(func() {
		close(entered)
		<-release
	})
	restore := store_sqlite.SetBaseDrainChunkHookForTest(func(repo, phase string, _ int) {
		if repo == prefix && phase == "unreferenced_nodes" {
			pause()
		}
	})
	t.Cleanup(restore)
	t.Cleanup(func() {
		cancel()
		unblock()
		task.wait()
	})
	require.True(t, task.start(func(ctx context.Context) {
		f.state.purgeStartupOrphans(ctx, zap.NewNop(), nil, nil, nil)
	}))
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("startup orphan worker never committed its first node chunk")
	}
	progress := f.state.orphanPurge.Load()
	require.NotNil(t, progress)
	require.Equal(t, "unreferenced_nodes", progress.Phase)
	require.Positive(t, progress.NodesRemoved)
	remaining := len(f.g.GetRepoNodes(prefix))
	require.Positive(t, remaining)
	require.Equal(t, len(nodes), progress.NodesRemoved+remaining)
	task.cancel()
	unblock()
	task.wait()

	terminal := f.state.orphanPurge.Load()
	require.NotNil(t, terminal)
	require.Equal(t, "incomplete", terminal.Phase)
	require.Equal(t, progress.NodesRemoved, terminal.NodesRemoved)
	require.Len(t, f.g.GetRepoNodes(prefix), remaining)
	require.Equal(t, []string{prefix}, f.g.OrphanRepoPrefixes([]string{"survivor"}))
}

func TestStartupOrphanRestartKeepsConfiguredTrackPending(t *testing.T) {
	const prefix = "gone"
	const oldID = "gone/old.go::Old"
	const newID = "gone/main.go::Fresh"
	dir := t.TempDir()
	path := filepath.Join(dir, "store.sqlite")
	first, err := store_sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })
	first.AddNode(&graph.Node{ID: oldID, Kind: graph.KindFunction, Name: "Old", FilePath: "gone/old.go", RepoPrefix: prefix})
	require.NoError(t, first.ClaimStartupOrphan(t.Context(), prefix))
	require.NoError(t, first.Close())

	reopened, err := store_sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package fresh\nfunc Fresh() {}\n"), 0o600))
	entry := config.RepoEntry{Path: root, Name: prefix}
	cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	mi := indexer.NewMultiIndexer(reopened, reg, search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	state := &daemonState{graph: reopened, multiIndexer: mi, configManager: cm}

	_, err = mi.TrackRepoCtx(t.Context(), entry)
	require.ErrorIs(t, err, indexer.ErrStartupOrphanPending)
	require.Nil(t, reopened.GetNode(newID))
	require.NotNil(t, reopened.GetNode(oldID))
	state.purgeStartupOrphans(t.Context(), zap.NewNop(), []config.RepoEntry{entry}, nil, nil)
	require.False(t, reopened.StartupOrphanPending(prefix))
	require.Nil(t, reopened.GetNode(oldID))
	_, err = mi.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)
	require.NotNil(t, reopened.GetNode(newID))
}
