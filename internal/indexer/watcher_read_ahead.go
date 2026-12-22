package indexer

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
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
	// pointReadAheadReaders is how many files are read at once. It leaves
	// store connections to queries; a save that comes on top does not wait.
	pointReadAheadReaders = 4
)

// pointReadAhead remembers which files were saved lately and which are being
// read. Its lock is never held during a read.
type pointReadAhead struct {
	mu      sync.Mutex
	saved   map[string]time.Time
	reading map[string]chan struct{}
	read    func(ctx context.Context, idx *Indexer, path string) error // replaced by tests
}

// begin reports whether the caller is to read path, and must then call end.
// If another save of path reads it already, it returns that read's end.
func (a *pointReadAhead) begin(path string, readers int) (read bool, other <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if saved, ok := a.saved[path]; ok && time.Since(saved) < pointReadAheadFresh {
		a.saved[path] = time.Now()
		return false, nil
	}
	if done, ok := a.reading[path]; ok {
		return false, done
	}
	if len(a.reading) >= readers {
		return false, nil
	}
	if a.reading == nil {
		a.reading = make(map[string]chan struct{})
	}
	a.reading[path] = make(chan struct{})
	return true, nil
}

// end releases path. A read cut short leaves the rest to the next save too.
func (a *pointReadAhead) end(path string, complete bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	close(a.reading[path])
	delete(a.reading, path)
	if !complete {
		return
	}
	if a.saved == nil || len(a.saved) >= pointReadAheadFiles {
		a.saved = make(map[string]time.Time)
	}
	a.saved[path] = time.Now()
}

func readStoredFileInputs(ctx context.Context, idx *Indexer, path string) error {
	store, stored := idx.graph.(*store_sqlite.Store)
	if !stored || idx.resolver == nil {
		return nil
	}
	path = idx.prefixPath(idx.relKey(path))
	if err := store.ReadFileInputPages(ctx, path, graph.MaxIncomingSourceCandidateRows); err != nil {
		return err
	}
	return idx.resolver.ReadFileInputs(ctx, path)
}

// readPointInputs brings the stored rows a save of path reads into memory
// before the save queues for the repository lane. The lane then waits for no
// disk reads of a file nobody saved lately, and other saves do not wait for
// them either. The save uses nothing read here: it reads every row again, and
// goes on whatever happens to the read.
//
// The edit is acknowledged before its attempt starts, so this delays only the
// attempt, which would otherwise wait for the same reads under the lane. The
// attempt holds its admission slot meanwhile, so reads never take the last one.
func (w *Watcher) readPointInputs(path string) {
	idx := w.currentMutationIndexer()
	if idx == nil {
		return
	}
	read, other := w.readAhead.begin(path, min(pointReadAheadReaders, cap(w.mutationSlots())-1))
	if !read && other == nil {
		return
	}
	ctx, stop := contextWithDoneChannel(context.Background(), w.done)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, pointReadAheadLimit)
	defer cancel()
	if !read {
		select {
		case <-other:
		case <-ctx.Done():
		}
		return
	}
	started, complete := time.Now(), false
	defer func() {
		// The attempt's own recover would fail the save for a storage panic and
		// end the process for any other.
		recovered := recover()
		w.readAhead.end(path, complete)
		if recovered != nil && w.logger != nil {
			w.logger.Error("watcher: reading a save's inputs ahead failed", zap.String("path", path), zap.Any("panic", recovered), zap.Stack("stack"))
		}
	}()
	run := w.readAhead.read
	if run == nil {
		run = readStoredFileInputs
	}
	err := run(ctx, idx, path)
	complete = err == nil
	if w.logger != nil {
		w.logger.Debug("watcher: save inputs read ahead", zap.String("path", path),
			zap.Duration("elapsed", time.Since(started)), zap.Error(err))
	}
}
