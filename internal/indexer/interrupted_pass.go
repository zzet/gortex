package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/merkle"
)

var errReindexStopped = fmt.Errorf("reindex stopped with work outstanding: %w", context.Canceled)

// Admission and parsing stop immediately. Give work on files already
// written a chance to finish: parking even a short save costs a repository
// resolve at the next start. No timer or sleep is needed on an idle stop.
const catchupStopGrace = 2 * time.Second

type watcherStop struct {
	context.Context
	cancel context.CancelFunc
	grace  time.Duration
	parkAt time.Time // published by cancel, read only after Done closes
}

func newWatcherStop() *watcherStop {
	ctx, cancel := context.WithCancel(context.Background())
	return &watcherStop{Context: ctx, cancel: cancel, grace: catchupStopGrace}
}

func (s *watcherStop) request(at time.Time) {
	s.parkAt = at.Add(s.grace)
	s.cancel()
}

func (s *watcherStop) parkDeadline() time.Time {
	if s == nil || s.Err() == nil {
		return time.Time{}
	}
	return s.parkAt
}

// A zero deadline means at least one caller still wants the work.
type reindexStop func() time.Time

func (stop reindexStop) requested() bool {
	return stop != nil && !stop().IsZero()
}

func (stop reindexStop) pastGrace() bool {
	at := stop()
	return !at.IsZero() && !time.Now().Before(at)
}

func stoppedByAllWaiters(waiters []*repositoryMutationWaiter) reindexStop {
	if len(waiters) == 0 {
		return nil
	}
	for _, waiter := range waiters {
		if waiter.stop == nil {
			return nil
		}
	}
	if len(waiters) == 1 {
		return waiters[0].stop.parkDeadline
	}
	return func() time.Time {
		var latest time.Time
		for _, waiter := range waiters {
			at := waiter.stop.parkDeadline()
			if at.IsZero() {
				return time.Time{}
			}
			if at.After(latest) {
				latest = at
			}
		}
		return latest
	}
}

func reportStopsWaitingForPass(waiters []*repositoryMutationWaiter, logger *zap.Logger) (end func()) {
	if logger == nil || stoppedByAllWaiters(waiters) != nil {
		return func() {}
	}
	var ends []func() bool
	for _, waiter := range waiters {
		if waiter.stop != nil {
			ends = append(ends, context.AfterFunc(waiter.stop, func() {
				logger.Info("indexer: stop waits for the whole reindex, another caller needs its result",
					zap.Int("callers", len(waiters)))
			}))
		}
	}
	return func() {
		for _, end := range ends {
			end()
		}
	}
}

func (idx *Indexer) reconcileTreeUntil(stop *watcherStop) (*IndexResult, error) {
	if err := idx.ensureRepositoryMutationRoot(idx.rootPath); err != nil {
		return nil, err
	}
	canonical, err := canonicalRepositoryMutationPaths(idx.rootPath, nil)
	if err != nil {
		return nil, err
	}
	return idx.repositoryMutations().reconcileWaiter(context.Background(), canonical, nil, stop)
}

func (idx *Indexer) leaveUnread(path string) bool {
	if !idx.passStopped.requested() {
		return false
	}
	if _, required := idx.passMustRead[path]; required {
		return false
	}
	idx.passUnread = append(idx.passUnread, path)
	return true
}

func (idx *Indexer) keepUnreadFilesChanged(root string, merkleMode bool) bool {
	unread := make(map[string]bool, len(idx.passUnread))
	var current []string
	for _, path := range idx.passUnread {
		rel := idx.relKey(path)
		unread[rel] = true
		if !idx.IsStale(rel) {
			current = append(current, rel)
		}
	}
	if len(current) > 0 {
		stale := make(map[string]int64, len(current))
		idx.mtimeMu.Lock()
		idx.ensureFileMtimesWritableLocked()
		for _, rel := range current {
			idx.fileMtimes[rel], stale[rel] = -1, -1
		}
		idx.mtimeMu.Unlock()
		if w, ok := idx.graph.(graph.FileMtimeWriter); ok {
			if err := w.BulkSetFileMtimes(idx.repoPrefix, stale); err != nil {
				idx.markFileMtimePersistenceDirty()
				idx.logger.Warn("persist unread file mtimes failed",
					zap.String("repo", idx.repoPrefix), zap.Error(err))
			}
		}
	}
	if !merkleMode {
		return true
	}
	treePath := merkleTreeFile(root)
	saved, err := merkle.Load(treePath)
	if err == nil && saved != nil {
		kept := merkle.MergeScope(saved, nil, func(rel string) bool { return unread[filepath.ToSlash(rel)] })
		err = kept.Save(treePath)
	}
	if err == nil {
		return true
	}
	removeErr := os.Remove(treePath)
	if removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
		idx.logger.Warn("indexer: merkle tree save failed after a stop, the next full reconcile compares every file",
			zap.String("repo", idx.repoPrefix), zap.Error(err))
		return true
	}
	idx.logger.Error("indexer: merkle tree still lists unread files as current, they stay stale until they change or the repository is indexed again",
		zap.String("repo", idx.repoPrefix), zap.Int("unread_files", len(unread)), zap.Error(errors.Join(err, removeErr)))
	return false
}
