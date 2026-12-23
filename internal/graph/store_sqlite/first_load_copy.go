package store_sqlite

import (
	"context"
	"sync/atomic"
	"time"
)

// The loader of a first index checkpoints the log itself.
//
// It holds the store's only writer for the whole load. A copy it runs between
// two of its batches meets no other writer, so it completes, and its next
// write starts the log over: no reset hold is needed. A background attempt at
// the same time only takes the checkpoint lock away from it. Its copies then
// failed as busy, the background never finished either, and the log of a first
// index grew to 7-10 GB.
//
// So while such a window is open the background stands aside, and after a batch
// that leaves the log at or over the reclaim threshold the loader copies all of
// it. A long reader can still keep the log from starting over. Over the bound
// the loader then waits, holding nothing and at most walBoundMaxPark, for the
// readers its last copy met, names the oldest one in the log and goes on at
// full speed; it tries again after every batch.
//
// The window opens only on a store without any graph, so a repository already
// in the store is never behind it. An edit or an interactive read of one that
// was added during the load may be: a copy that has used the ordinary passive
// window gives way to them.
//
// A coordinated load of several repositories is not covered. It has many
// writers, and the reclaim resets the log for those that wait at the bound.

const (
	firstLoadCopyWindow = 10 * time.Second
	// firstLoadCopyAbsent: a loader that has not reached a copy for this long
	// (one very long statement, other writers inside its window) leaves the log
	// to the background again.
	firstLoadCopyAbsent = 30 * time.Second
	firstLoadCopyPoll   = 20 * time.Millisecond
)

type firstLoadCopyState struct {
	owned   atomic.Bool  // the loader of an open standalone window copies
	started atomic.Int64 // unix nanos the last own copy began, 0 before the first
	seen    atomic.Int64 // unix nanos the window opened or its last copy ended
}

// sync follows the bulk window's edges; the caller holds writeMu.
func (c *firstLoadCopyState) sync(owned bool) {
	if owned && !c.owned.Load() {
		c.started.Store(0)
		c.seen.Store(time.Now().UnixNano())
	}
	c.owned.Store(owned)
}

// firstLoadWindowOpen reports the bulk window of a first index, coordinated or
// not, but not the one of a worktree build.
func (s *Store) firstLoadWindowOpen() bool {
	if !s.bulkWindowOpen.Load() {
		return false
	}
	c := &s.backgroundCheckpoint
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generationLease == 0
}

// firstLoadCopies reports that the loader of an open first index looks after
// the log. Below the threshold nothing needs a copy.
func (s *Store) firstLoadCopies(now time.Time) bool {
	threshold := s.walBound.threshold.Load()
	return threshold > 0 && s.firstLoadCopy.owned.Load() && s.firstLoadWindowOpen() &&
		(now.Sub(time.Unix(0, s.firstLoadCopy.seen.Load())) < firstLoadCopyAbsent ||
			s.retirementLogBytes() < threshold)
}

// firstLoadCopyBlocked reports a reader the loader's last copy met that still
// runs: it may keep the log from starting over.
func (s *Store) firstLoadCopyBlocked(now time.Time) bool {
	started := s.firstLoadCopy.started.Load()
	if started == 0 {
		return false
	}
	_, blocked := s.readGate.oldestReaderAtCheckpointStart(time.Unix(0, started), now)
	return blocked
}

// copyFirstLoadLogLocked runs the loader's copy when the log is due for one.
// The caller holds writeMu and the pinned writer. It reports whether it ran; a
// failed copy is tried again after the next batch.
func (s *Store) copyFirstLoadLogLocked() bool {
	threshold := s.walBound.threshold.Load()
	if !s.firstLoadCopy.owned.Load() || s.generationBulkLoad != 0 || threshold <= 0 || s.retirementLogBytes() < threshold {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), firstLoadCopyWindow)
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	ordinary := s.passiveCheckpointWindow()
	go func() {
		timer := time.NewTimer(ordinary)
		defer timer.Stop()
		select {
		case <-done:
			return
		case <-timer.C:
		}
		poll := time.NewTicker(firstLoadCopyPoll)
		defer poll.Stop()
		for {
			if s.foldWriteIntents.Load() > 0 || s.walReclaim.interactive.active.Load() > 0 {
				cancel()
				return
			}
			select {
			case <-done:
				return
			case <-poll.C:
			}
		}
	}()
	s.firstLoadCopy.started.Store(time.Now().UnixNano())
	_, _ = s.checkpointBulkWALPassiveResultLocked(ctx, "log_limit")
	s.firstLoadCopy.seen.Store(time.Now().UnixNano())
	return true
}
