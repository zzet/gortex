package indexer

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// pacedWalks records when the full-tree walks of a watcher start, in the
// synthetic time of a synctest bubble.
type pacedWalks struct {
	w     *Watcher
	begun time.Time
	walk  func(call int, stop context.Context) (*IndexResult, error)

	mu     sync.Mutex
	starts []time.Duration
}

func newPacedWalks(t *testing.T, logger *zap.Logger) *pacedWalks {
	t.Helper()
	w, err := NewWatcher(newTestIndexer(graph.New()), config.WatchConfig{Enabled: true}, logger)
	require.NoError(t, err)
	// Never started, so Stop has no event loop to join.
	w.degradedNoFsnotify = true
	// A walk may still wait for its turn when a test ends.
	t.Cleanup(func() {
		w.stopCtx.cancel()
		w.asyncWork.Wait()
	})
	p := &pacedWalks{w: w, begun: time.Now()}
	w.treeReindex = func(stop *watcherStop) (*IndexResult, error) {
		p.mu.Lock()
		p.starts = append(p.starts, time.Since(p.begun))
		call := len(p.starts)
		p.mu.Unlock()
		if p.walk != nil {
			return p.walk(call, stop)
		}
		return &IndexResult{}, nil
	}
	return p
}

func (p *pacedWalks) started() []time.Duration {
	synctest.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]time.Duration(nil), p.starts...)
}

// loseEvents reports a lost event every 100 ms.
func (p *pacedWalks) loseEvents(lasting time.Duration) {
	for end := time.Now().Add(lasting); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		p.w.triggerOverflowReconcile("queue-overflow")
	}
}

func TestLostEventWalksKeepADoublingPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPacedWalks(t, zap.NewNop())
		p.loseEvents(time.Minute)
		time.Sleep(time.Minute)
		starts := p.started()
		require.Equal(t, []time.Duration{0, 1 * time.Second, 3 * time.Second, 7 * time.Second, 11 * time.Second}, starts[:5])
		require.Len(t, starts, 18, "a minute of lost events")
		require.Greater(t, starts[17], 59900*time.Millisecond, "the last lost event needs a walk after it")
	})
}

func TestLostEventAfterAQuietSpellIsWalkedAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPacedWalks(t, zap.NewNop())
		p.loseEvents(10 * time.Second)
		time.Sleep(time.Minute)
		before := len(p.started())

		resumed := time.Since(p.begun)
		p.loseEvents(2 * time.Second)
		require.Equal(t, []time.Duration{resumed, resumed + time.Second}, p.started()[before:],
			"the pauses start over")
	})
}

// A pause ends a little late on a real clock. That must not count as quiet.
func TestLatePauseEndDoesNotStartThePausesOver(t *testing.T) {
	var pace reconcilePace
	now := time.Now()
	for range 6 {
		pace.finished(now, false)
		pace.signalled(now.Add(time.Millisecond))
		now = now.Add(pace.pause + 5*time.Millisecond)
		require.Zero(t, pace.delay(now))
	}
	require.Equal(t, reconcilePauseMax, pace.pause)
}

func TestWalkThatFindsAChangeShortensThePause(t *testing.T) {
	for name, found := range map[string]*IndexResult{
		"changed":   {StaleFileCount: 1},
		"deleted":   {DeletedFileCount: 1},
		"retracked": {FullRetrack: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newPacedWalks(t, zap.NewNop())
				p.walk = func(call int, _ context.Context) (*IndexResult, error) {
					if call == 4 {
						return found, nil
					}
					return &IndexResult{}, nil
				}
				p.loseEvents(10500 * time.Millisecond)
				require.Equal(t, []time.Duration{0, 1 * time.Second, 3 * time.Second, 7 * time.Second, 8 * time.Second, 10 * time.Second}, p.started())
			})
		})
	}
}

func TestExpectedWalkDoesNotWaitForThePause(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newPacedWalks(t, zap.NewNop())
			p.w.triggerOverflowReconcile("queue-overflow")
			require.Len(t, p.started(), 1)
			p.w.triggerFullTreeReconcile("exclude-policy-changed", true)
			require.Equal(t, []time.Duration{0, 0}, p.started())
		})
	})
	t.Run("walk_waiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newPacedWalks(t, zap.NewNop())
			p.w.triggerOverflowReconcile("queue-overflow")
			require.Len(t, p.started(), 1)
			p.w.triggerOverflowReconcile("queue-overflow")
			time.Sleep(200 * time.Millisecond)
			p.w.triggerFullTreeReconcile("exclude-policy-changed", true)
			p.w.triggerFullTreeReconcile("exclude-policy-changed", true)
			require.Equal(t, []time.Duration{0, 200 * time.Millisecond}, p.started()[:2])
			time.Sleep(time.Minute)
			require.LessOrEqual(t, len(p.started()), 3)
		})
	})
	t.Run("walk_running", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newPacedWalks(t, zap.NewNop())
			p.walk = func(int, context.Context) (*IndexResult, error) {
				time.Sleep(300 * time.Millisecond)
				return &IndexResult{}, nil
			}
			p.w.triggerOverflowReconcile("queue-overflow")
			time.Sleep(100 * time.Millisecond)
			p.w.triggerFullTreeReconcile("exclude-policy-changed", true)
			time.Sleep(time.Minute)
			require.Equal(t, []time.Duration{0, 300 * time.Millisecond}, p.started())
		})
	})
}

func TestStopEndsThePauseAndStillWalks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPacedWalks(t, zap.NewNop())
		var stopped []bool
		p.walk = func(_ int, stop context.Context) (*IndexResult, error) {
			stopped = append(stopped, stop.Err() != nil)
			return &IndexResult{}, nil
		}
		p.w.triggerOverflowReconcile("queue-overflow")
		require.Len(t, p.started(), 1)
		p.w.triggerOverflowReconcile("queue-overflow")
		time.Sleep(100 * time.Millisecond)

		require.NoError(t, p.w.Stop())
		require.Equal(t, []time.Duration{0, 100 * time.Millisecond}, p.started(), "Stop must not sit out the pause")
		require.Equal(t, []bool{false, true}, stopped, "the last walk sees the stop and leaves its record")
	})
}

func TestWalkThatPanicsKeepsThePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPacedWalks(t, zap.NewNop())
		p.walk = func(int, context.Context) (*IndexResult, error) {
			panic(&store_sqlite.StorageError{})
		}
		p.loseEvents(2900 * time.Millisecond)
		require.Equal(t, []time.Duration{0, 1 * time.Second}, p.started())
	})
}

func TestLostEventWarningNamesTheDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		p := newPacedWalks(t, zap.New(core))
		p.w.triggerOverflowReconcile("queue-overflow")
		p.started()
		time.Sleep(400 * time.Millisecond)
		p.w.triggerOverflowReconcile("queue-overflow")
		time.Sleep(time.Second)
		p.started()

		var delays []any
		for _, entry := range logs.FilterMessageSnippet("event signal lost").All() {
			delays = append(delays, entry.ContextMap()["delay"])
		}
		require.Equal(t, []any{time.Duration(0), 600 * time.Millisecond}, delays)
	})
}
