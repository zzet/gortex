package indexer

import (
	"context"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/zzet/gortex/internal/graphview"
)

// A journal starts at a checked disk inventory. Every notification records a
// path before aggregation, and only a successful point publication can extend
// the chain of accepted source observations. A gap costs a full proof.
const relationPathLimit = 64

type relationJournal struct {
	coverageLost atomic.Bool
	events       atomic.Uint64
	active       atomic.Bool

	mu      sync.Mutex
	cert    *relationCertificate
	covered graphview.BaseSourceStamp
	dirty   map[string]bool // relative path -> published since the last notification

	barriers relationBarriers
	work     relationFlights
}

// directoryChanged reports the first permanent loss of coverage.
func (j *relationJournal) directoryChanged() bool {
	// The Linux backend does not report every failed dynamic inotify
	// registration. No later marker at the root can prove the missing
	// subtree. Only a new registration may establish coverage again.
	lost := runtime.GOOS == "linux" && j.coverageLost.CompareAndSwap(false, true)
	j.invalidate()
	return lost
}

func (j *relationJournal) discardLocked() {
	j.active.Store(false)
	j.cert = nil
	j.covered = graphview.BaseSourceStamp{}
	j.dirty = nil
}

// Keep counting notifications during a cold proof, but do not serialize
// ordinary saves on a journal no reader has published. Recheck active after
// the increment: a publisher racing the fast path must either see that event
// or let us record it under the lock.
func (j *relationJournal) lockEvent() bool {
	if !j.active.Load() {
		j.events.Add(1)
		if !j.active.Load() {
			return false
		}
		j.mu.Lock()
	} else {
		j.mu.Lock()
		j.events.Add(1)
	}
	return true
}

func (j *relationJournal) invalidate() {
	if j.lockEvent() {
		j.discardLocked()
		j.mu.Unlock()
	}
}

func (j *relationJournal) record(rel string) {
	if !j.lockEvent() {
		return
	}
	if j.cert != nil {
		j.recordLocked(filepath.ToSlash(rel), false)
	}
	j.mu.Unlock()
}

func (j *relationJournal) recordLocked(rel string, published bool) {
	_, directory := j.cert.inventory.directories[rel]
	_, known := j.dirty[rel]
	if directory || !known && len(j.dirty) >= relationPathLimit {
		j.discardLocked()
		return
	}
	if j.dirty == nil {
		j.dirty = make(map[string]bool)
	}
	j.dirty[rel] = published
}

func (j *relationJournal) advance(from, to graphview.BaseSourceStamp, rel string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.events.Add(1)
	if j.cert == nil || j.covered != from {
		j.discardLocked()
		return
	}
	j.covered = to
	j.recordLocked(rel, true)
}

func (j *relationJournal) recordCertificate(idx *Indexer, source graphview.BaseSourceStamp, stamp relationWatchStamp, inventory *relationInventory) {
	j.mu.Lock()
	defer j.mu.Unlock()
	// Arm before checking the counter, paired with lockEvent's second load.
	j.active.Store(true)
	if j.events.Load() != stamp.events || j.coverageLost.Load() {
		j.discardLocked()
		return
	}
	j.cert = &relationCertificate{index: weak.Make(idx), watch: stamp, inventory: inventory}
	j.covered = source
	j.dirty = nil
}

func (j *relationJournal) plan(idx *Indexer, source graphview.BaseSourceStamp, stamp relationWatchStamp) (*relationCertificate, []string, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	cert := j.cert
	if cert == nil || cert.index.Value() != idx || j.covered != source || j.events.Load() != stamp.events ||
		cert.watch.relationCoverage != stamp.relationCoverage {
		return nil, nil, false
	}
	if len(j.dirty) == 0 {
		// Filtered events alone do not require a mutation. Validate rechecks
		// the whole corpus before the reader can return an exact answer.
		if stamp.events != cert.watch.events || stamp.admitted != cert.watch.admitted {
			return nil, nil, false
		}
		return cert, nil, false
	}
	var refresh bool
	paths := make([]string, 0, len(j.dirty))
	for rel, published := range j.dirty {
		paths = append(paths, rel)
		refresh = refresh || !published
	}
	return cert, paths, refresh
}

// A reader may wait for a native save but must not shorten its debounce
// or retry backoff. The ordinary completion path wakes all waiting readers.
func (w *Watcher) settleRelationPoints(ctx context.Context) error {
	for {
		w.mu.Lock()
		if w.stopping || len(w.mutationWaiters) == 0 {
			w.mu.Unlock()
			return ctx.Err()
		}
		wake := w.relationWakeLocked()
		w.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return ctx.Err()
		case <-w.done:
			return errWatcherStopped
		}
	}
}

func (w *Watcher) relationWakeLocked() <-chan struct{} {
	if w.relationWake == nil {
		w.relationWake = make(chan struct{})
	}
	return w.relationWake
}

func (w *Watcher) wakeRelationReadersLocked() {
	if w.relationWake != nil {
		close(w.relationWake)
		w.relationWake = nil
	}
}
