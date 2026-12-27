package store_sqlite

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

const spentRebindWait = 50 * time.Millisecond

type rebindWaitLimit struct{ left atomic.Int64 }

// WithRebindWaitBudget returns a handle on the same store whose rebinds wait
// for a busy writer for budget in total; other handles keep their full wait.
func (s *Store) WithRebindWaitBudget(budget time.Duration) graph.Store {
	limited := *s
	limited.ownsCore = false
	limited.rebindWaits = &rebindWaitLimit{}
	limited.rebindWaits.left.Store(int64(budget))
	return &limited
}

func (s *Store) lockForRebind(window time.Duration, outlastIndexBuild bool) error {
	limit := s.rebindWaits
	if limit == nil {
		return s.writeMu.lockWithin(window, outlastIndexBuild)
	}
	left := time.Duration(limit.left.Load())
	if left <= 0 {
		if s.writeMu.held() {
			return context.DeadlineExceeded
		}
		left = spentRebindWait
	}
	started := time.Now()
	err := s.writeMu.lockWithin(min(window, left), false)
	limit.left.Add(-int64(time.Since(started)))
	return err
}
