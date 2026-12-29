//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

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
	defer w.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, abandon := context.WithCancel(ctx)
	defer abandon()
	started, publish := make(chan struct{}), make(chan struct{})
	key := relationFlightKey{index: idx, verify: true}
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
	defer w.Stop()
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
	j.publish(idx, key.source, stamp, &relationInventory{directories: map[string]struct{}{"pkg": {}}})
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
		j.publish(idx, key.source, stamp, nil)
		base, _, _ = j.plan(idx, key.source, stamp)
		require.Nil(t, base, "a full scan cannot prove a new directory acquired its inotify watch")
	}
}
