package store_sqlite

import (
	"context"
	"sync/atomic"
	"time"
)

type rebindWaitLimit struct{ left atomic.Int64 }

func (s *Store) LimitRebindWaits(budget time.Duration) (restore func()) {
	limit := &rebindWaitLimit{}
	limit.left.Store(int64(budget))
	prev := s.rebindWaits.Swap(limit)
	return func() { s.rebindWaits.CompareAndSwap(limit, prev) }
}

func (s *Store) lockForRebind(window time.Duration, outlastIndexBuild bool) error {
	limit := s.rebindWaits.Load()
	if limit == nil {
		return s.writeMu.lockWithin(window, outlastIndexBuild)
	}
	if s.writeMu.TryLock() {
		return nil
	}
	left := time.Duration(limit.left.Load())
	if left <= 0 {
		return context.DeadlineExceeded
	}
	started := time.Now()
	err := s.writeMu.lockWithin(min(window, left), false)
	limit.left.Add(-int64(time.Since(started)))
	return err
}
