package indexer

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const (
	// pointReadAheadLimit bounds how long a save may read before it queues for
	// the lane. What is left is read under the lane, as without reading ahead.
	pointReadAheadLimit = 5 * time.Second
	// pointReadAheadFresh is how long a file's rows count as in memory after a
	// save of it. Reading them again sooner would only slow the save.
	pointReadAheadFresh = 10 * time.Minute
	pointReadAheadFiles = 4096
)

// pointReadAhead remembers which files were saved lately.
type pointReadAhead struct {
	mu    sync.Mutex
	saved map[string]time.Time
	slots chan struct{}
}

// stale reports whether path was not saved lately.
func (a *pointReadAhead) stale(path string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	saved, ok := a.saved[path]
	return !ok || time.Since(saved) >= pointReadAheadFresh
}

func (a *pointReadAhead) note(path string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.saved == nil || len(a.saved) >= pointReadAheadFiles {
		a.saved = make(map[string]time.Time)
	}
	a.saved[path] = time.Now()
}

func (a *pointReadAhead) slot() chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.slots == nil {
		a.slots = make(chan struct{}, 2)
	}
	return a.slots
}

// readPointInputs brings the stored rows a save of path reads into memory
// before the save queues for the repository lane. The lane then waits for no
// disk reads of a file nobody saved lately, and other saves do not wait for
// them either. The save uses nothing read here: it reads every row again.
//
// The edit is acknowledged before its attempt starts, so this delays only the
// attempt, which would otherwise wait for the same reads under the lane.
func (w *Watcher) readPointInputs(path string) {
	idx := w.currentMutationIndexer()
	if idx == nil || idx.resolver == nil {
		return
	}
	if _, stored := idx.graph.(*store_sqlite.Store); !stored {
		return
	}
	if !w.readAhead.stale(path) {
		w.readAhead.note(path)
		return
	}
	ctx, stop := contextWithDoneChannel(context.Background(), w.done)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, pointReadAheadLimit)
	defer cancel()
	slot := w.readAhead.slot()
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	case <-ctx.Done():
		return
	}
	started := time.Now()
	err := idx.resolver.ReadFileInputs(ctx, idx.prefixPath(idx.relKey(path)))
	if err == nil {
		// A read cut short leaves the rest to the next save as well.
		w.readAhead.note(path)
	}
	if w.logger != nil {
		w.logger.Debug("watcher: save inputs read ahead", zap.String("path", path),
			zap.Duration("elapsed", time.Since(started)), zap.Error(err))
	}
}
