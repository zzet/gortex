package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/merkle"
)

var errReindexStopped = fmt.Errorf("reindex stopped with changed files unread: %w", context.Canceled)

// Only discovery can stop without advancing the mutation's source witness.
// Once the Merkle baseline or file writes begin, leaveUnread and the normal
// catch-up tail must retain retry evidence for a partially applied pass.
var errRelationDiscoveryStopped = fmt.Errorf("relation discovery stopped: %w", context.Canceled)

func (mode *incrementalPathMode) discoveryStopped() bool {
	return mode.relationsOnly && mode.stopped()
}

func stoppedByAllWaiters(waiters []*repositoryMutationWaiter) func() bool {
	if len(waiters) == 0 {
		return nil
	}
	for _, waiter := range waiters {
		if waiter.stop == nil {
			return nil
		}
	}
	return func() bool {
		for _, waiter := range waiters {
			if waiter.stop.Err() == nil {
				return false
			}
		}
		return true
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

func (idx *Indexer) reconcileTreeUntil(stop context.Context) (*IndexResult, error) {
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
	if idx.passStopped == nil || !idx.passStopped() {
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
