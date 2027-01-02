//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gortexhq/fsnotify"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
)

// A reader joins the flight before selecting on its cancellation. Observing
// that select gives the test a scheduling-independent enrollment boundary.
type relationJoinContext struct {
	context.Context
	once   sync.Once
	joined chan struct{}
}

func (c *relationJoinContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.joined) })
	return c.Context.Done()
}

func TestRelationFlightCancellationAndGenerationIsolation(t *testing.T) {
	idx := &Indexer{rootPath: t.TempDir()}
	w, err := NewWatcher(idx, config.WatchConfig{}, zap.NewNop())
	require.NoError(t, err)
	w.degradedNoFsnotify = true // no native loop in this coordination fixture
	defer func() { require.NoError(t, w.Stop()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, abandon := context.WithCancel(ctx)
	defer abandon()
	started, publish := make(chan struct{}), make(chan struct{})
	key := relationFlightKey{index: idx, watch: relationWatchStamp{status: &RepoWatchStatus{}}, verify: true}
	first := make(chan error, 1)
	go func() {
		_, err := w.shareRelationWork(reader, key, func(work context.Context) (*relationInventory, error) {
			close(started)
			select {
			case <-work.Done():
				return nil, work.Err()
			case <-publish:
				return &relationInventory{directories: map[string]struct{}{"first": {}}}, nil
			}
		})
		first <- err
	}()
	<-started
	second := &relationJoinContext{Context: ctx, joined: make(chan struct{})}
	verified := make(chan error, 1)
	go func() {
		dirs, err := w.shareRelationWork(second, key, func(context.Context) (*relationInventory, error) {
			return nil, errors.New("duplicate scan of the same stable generation")
		})
		if err == nil {
			if _, ok := dirs.directories["first"]; !ok {
				err = errors.New("lost shared inventory")
			}
		}
		verified <- err
	}()
	<-second.joined
	abandon()
	require.ErrorIs(t, <-first, context.Canceled)
	newer := key
	newer.watch.events++
	dirs, err := w.shareRelationWork(ctx, newer, func(context.Context) (*relationInventory, error) {
		return &relationInventory{directories: map[string]struct{}{"second": {}}}, nil
	})
	close(publish)
	require.NoError(t, err)
	require.Contains(t, dirs.directories, "second")
	require.NoError(t, <-verified)
}

func TestRelationBarrierOrdersConcurrentWaiters(t *testing.T) {
	w, err := NewWatcher(&Indexer{rootPath: t.TempDir()}, config.WatchConfig{}, zap.NewNop())
	require.NoError(t, err)
	w.degradedNoFsnotify = true // no native loop in this coordination fixture
	defer func() { require.NoError(t, w.Stop()) }()
	// Post-marker arrivals must not accept the first acknowledgment. The
	// second cohort shares a failed marker and must demand a full proof.
	first, unblock := make(chan struct{}), make(chan struct{})
	issued := 0
	issue := func() bool {
		issued++
		if issued == 1 {
			close(first)
			select {
			case <-unblock:
			case <-w.done:
			}
			return true
		}
		return false
	}
	start := func() <-chan bool {
		ctx := &relationJoinContext{Context: t.Context(), joined: make(chan struct{})}
		done := make(chan bool, 1)
		go func() { done <- w.waitRelationBarrier(ctx, issue, 5*time.Second) }()
		<-ctx.joined
		return done
	}
	lead := start()
	<-first
	a, b := start(), start()
	close(unblock)
	require.True(t, <-lead)
	require.False(t, <-a)
	require.False(t, <-b)
	require.Equal(t, 2, issued)
}

func TestRelationJournalRejectsIncompleteEvidence(t *testing.T) {
	idx := &Indexer{}
	var j relationJournal
	var stamp relationWatchStamp
	var key relationFlightKey
	j.recordCertificate(idx, key.source, stamp, &relationInventory{directories: map[string]struct{}{"pkg": {}}})
	j.record("caller.go")
	stamp.events++
	base, paths, refresh := j.plan(idx, key.source, stamp)
	require.NotNil(t, base)
	require.True(t, refresh)
	require.Equal(t, []string{"caller.go"}, paths)
	j.record("pkg")
	stamp.events++
	base, _, _ = j.plan(idx, key.source, stamp)
	require.Nil(t, base, "a removed directory cannot be verified like a single file")
	if runtime.GOOS == "linux" {
		j.directoryChanged()
		stamp.events++
		j.recordCertificate(idx, key.source, stamp, nil)
		base, _, _ = j.plan(idx, key.source, stamp)
		require.Nil(t, base, "a full scan cannot prove a new directory acquired its inotify watch")
	}
}

func TestRelationUnfencedReadersShareOnlyTheNextPass(t *testing.T) {
	idx := &Indexer{rootPath: t.TempDir()}
	w, err := NewWatcher(idx, config.WatchConfig{}, zap.NewNop())
	require.NoError(t, err)
	w.degradedNoFsnotify = true
	defer func() { require.NoError(t, w.Stop()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	key := relationFlightKey{index: idx, verify: true}
	scanned, finish := make(chan struct{}), make(chan struct{})
	old := errors.New("old inventory")
	updated := errors.New("new inventory")
	start := func(work relationWork) <-chan error {
		joined := &relationJoinContext{Context: ctx, joined: make(chan struct{})}
		done := make(chan error, 1)
		go func() { _, err := w.shareRelationWork(joined, key, work); done <- err }()
		<-joined.joined
		return done
	}
	first := start(func(ctx context.Context) (*relationInventory, error) {
		close(scanned)
		select {
		case <-finish:
		case <-ctx.Done():
		}
		return nil, old
	})
	<-scanned
	second := start(func(context.Context) (*relationInventory, error) { return nil, updated })
	third := start(func(context.Context) (*relationInventory, error) { return nil, errors.New("duplicate scan") })
	close(finish)
	require.ErrorIs(t, <-first, old)
	require.ErrorIs(t, <-second, updated)
	require.ErrorIs(t, <-third, updated)
}

func TestRelationBarrierCancellationCleansUpMarker(t *testing.T) {
	root := t.TempDir()
	git := filepath.Join(root, ".git")
	require.NoError(t, os.Mkdir(git, 0755))
	w, err := NewWatcher(&Indexer{rootPath: root}, config.WatchConfig{}, zap.NewNop())
	require.NoError(t, err)
	w.degradedNoFsnotify = true
	defer func() { require.NoError(t, w.Stop()) }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, resume, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	done := make(chan bool, 1)
	go func() {
		done <- w.waitRelationBarrier(ctx, func() bool {
			defer close(finished)
			close(started)
			<-resume
			return w.issueRelationMarker()
		}, time.Second)
	}()
	<-started
	cancel()
	result := <-done
	close(resume)
	<-finished
	require.False(t, result)
	entries, err := os.ReadDir(git)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestRelationOrdinarySaveDoesNotStartJournal(t *testing.T) {
	idx, _, root := newAuthorityTestIndexer(t, nil)
	git := filepath.Join(root, ".git")
	require.NoError(t, os.MkdirAll(git, 0755))
	monitor, err := fsnotify.NewWatcher()
	require.NoError(t, err)
	defer func() { require.NoError(t, monitor.Close()) }()
	require.NoError(t, monitor.Add(git))
	w, err := NewWatcher(idx, config.WatchConfig{DebounceMs: 5}, zap.NewNop())
	require.NoError(t, err)
	w.degradedNoFsnotify = true
	defer func() { require.NoError(t, w.Stop()) }()
	path := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(path, []byte("package main\nfunc Updated() {}\n"), 0644))
	filter := watcherExcludeFilter{w: w}
	admitted := make(chan bool, 1)
	// A save with no active proof cannot depend on the journal mutex.
	w.relations.mu.Lock()
	go func() { admitted <- filter.ShouldInclude(path) }()
	select {
	case ok := <-admitted:
		w.relations.mu.Unlock()
		require.True(t, ok)
	case <-time.After(2 * time.Second):
		w.relations.mu.Unlock()
		t.Fatal("ordinary event blocked on idle journal")
	}
	w.scheduleNativeEvent(path, ChangeModified)
	select {
	case <-w.Events():
	case <-time.After(5 * time.Second):
		t.Fatal("ordinary save did not publish")
	}
	require.NotNil(t, idx.graph.GetNode("authority-repo/main.go::Updated"))
	require.False(t, w.relations.active.Load())
	require.Positive(t, w.relations.events.Load())
	// A sentinel after publication orders all earlier marker events.
	sentinel := filepath.Join(git, "done")
	require.NoError(t, os.WriteFile(sentinel, nil, 0644))
	for {
		select {
		case e := <-monitor.Events:
			require.NotContains(t, filepath.Base(e.Name), probeMarker)
			if e.Name == sentinel {
				return
			}
		case err := <-monitor.Errors:
			t.Fatal(err)
		case <-time.After(2 * time.Second):
			t.Fatal("missing sentinel")
		}
	}
}

func TestRelationWaitDoesNotFlushPartialSave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "save.go"
		fired := make(chan struct{})
		timer := time.AfterFunc(150*time.Millisecond, func() { close(fired) })
		w := &Watcher{pending: map[string]*time.Timer{path: timer}, pendingGeneration: map[string]uint64{path: 1}, mutationWaiters: map[string]map[uint64]mutationWaiter{path: {1: {native: true}}}}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, w.settleRelationPoints(ctx), context.DeadlineExceeded)
		select {
		case <-fired:
			t.Fatal("read exposed a truncated file before the save debounce elapsed")
		default:
		}
		<-fired
	})
}
