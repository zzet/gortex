package indexer

import "sync"

// tierSignal tells readers waiting for mutation tiers that one may have changed.
// It carries no state and proves nothing: a woken reader reads the tiers again.
// Changes that arrive between two reads collapse into one wake, and with no
// reader waiting a change costs one uncontended lock.
//
// A reader must take changed() before it reads the tiers. A publication that
// lands between that read and the wait then closes the channel it already holds.
//
// Its lock is a leaf: notify may be called under any watcher or indexer lock.
type tierSignal struct {
	mu   sync.Mutex
	wake chan struct{}
}

// changed returns a channel closed by the next notify; nil on a nil signal.
func (s *tierSignal) changed() <-chan struct{} {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wake == nil {
		s.wake = make(chan struct{})
	}
	return s.wake
}

func (s *tierSignal) notify() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wake != nil {
		close(s.wake)
		s.wake = nil
	}
}

// TiersChanged returns a channel closed once a tier that TierPaths reports may
// have been published, failed, repaired or dropped. Take it before TierPaths.
// It is nil when this watcher cannot tell.
func (w *Watcher) TiersChanged() <-chan struct{} {
	return w.tiersChanged.changed()
}

// TiersChanged is Watcher.TiersChanged for every repository, and for the shared
// relation boundary MultiIndexer.RelationsPending reports.
func (mw *MultiWatcher) TiersChanged() <-chan struct{} {
	return mw.multi.tierChanges().changed()
}

func (mi *MultiIndexer) tierChanges() *tierSignal {
	if mi == nil {
		return nil
	}
	return &mi.tiersChanged
}
