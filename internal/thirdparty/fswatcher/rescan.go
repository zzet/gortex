package fswatcher

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
)

// maxPendingRescans bounds how many distinct directory paths may queue in
// rescanScheduler before sibling paths are collapsed upward.
const maxPendingRescans = 64

// rescanScheduler serializes and coalesces manual directory rescans onto a
// single worker goroutine so repeated FSEvents drop flags cannot spawn
// unbounded concurrent walks or starve event callbacks.
type rescanScheduler struct {
	ctx         context.Context
	scan        func(string)
	watchedRoot func(string) string

	mu          sync.Mutex
	pending     []string
	active      string
	activeDirty bool
	closed      bool

	notify chan struct{}
	done   chan struct{}
}

func newRescanScheduler(ctx context.Context, scan func(string), watchedRoot func(string) string) *rescanScheduler {
	if ctx == nil {
		ctx = context.Background()
	}
	s := &rescanScheduler{
		ctx:         ctx,
		scan:        scan,
		watchedRoot: watchedRoot,
		notify:      make(chan struct{}, 1),
		done:        make(chan struct{}),
	}
	go s.run()
	return s
}

// enqueue schedules path for a coalesced manual rescan without blocking.
func (s *rescanScheduler) enqueue(path string) {
	if path == "" {
		return
	}
	clean := filepath.Clean(path)

	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.insertPendingLocked(clean)
	if len(s.pending) > maxPendingRescans {
		s.collapsePendingLocked()
	}
	s.mu.Unlock()

	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *rescanScheduler) insertPendingLocked(clean string) {
	if s.active != "" && (clean == s.active || isSubpath(s.active, clean)) {
		s.activeDirty = true
		return
	}
	for _, existing := range s.pending {
		if existing == clean || isSubpath(existing, clean) {
			return
		}
	}
	kept := s.pending[:0]
	for _, existing := range s.pending {
		if isSubpath(clean, existing) {
			continue
		}
		kept = append(kept, existing)
	}
	// Clear any dropped tail slots so old strings are not retained.
	for i := len(kept); i < len(s.pending); i++ {
		s.pending[i] = ""
	}
	s.pending = append(kept, clean)
}

func (s *rescanScheduler) collapsePendingLocked() {
	// Lift each pending path one directory level (never above its watched root)
	// so bursts spanning many sibling subdirectories (e.g. .git/objects/00..ff)
	// coalesce to their shared excluded parent instead of forcing a root walk.
	lifted := make([]string, 0, len(s.pending))
	for _, p := range s.pending {
		root := ""
		if s.watchedRoot != nil {
			root = s.watchedRoot(p)
		}
		// A path outside every watched root has no bound to stop at, so it
		// is kept as is rather than climbing toward the filesystem root.
		if root == "" || p == root {
			lifted = append(lifted, p)
			continue
		}
		parent := filepath.Dir(p)
		if parent == p || (parent != root && !isSubpath(root, parent)) {
			lifted = append(lifted, p)
			continue
		}
		lifted = append(lifted, parent)
	}
	s.pending = nil
	for _, p := range lifted {
		s.insertPendingLocked(p)
	}
	if len(s.pending) <= maxPendingRescans {
		return
	}

	// Still over cap across unrelated subtrees — collapse to watched roots.
	roots := make([]string, 0, len(s.pending))
	for _, p := range s.pending {
		if s.watchedRoot != nil {
			if root := s.watchedRoot(p); root != "" {
				roots = append(roots, root)
				continue
			}
		}
		roots = append(roots, p)
	}
	s.pending = nil
	for _, p := range roots {
		s.insertPendingLocked(p)
	}
}

func (s *rescanScheduler) next() (path string, ok bool, stopped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return "", false, true
	}
	if len(s.pending) == 0 {
		return "", false, false
	}
	path = s.pending[0]
	copy(s.pending, s.pending[1:])
	s.pending[len(s.pending)-1] = ""
	s.pending = s.pending[:len(s.pending)-1]
	s.active = path
	s.activeDirty = false
	return path, true, false
}

func (s *rescanScheduler) finish(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rerun := s.activeDirty && !s.closed && s.ctx.Err() == nil
	s.active = ""
	s.activeDirty = false
	if rerun {
		s.insertPendingLocked(path)
	}
}

func (s *rescanScheduler) run() {
	defer close(s.done)
	for {
		path, ok, stopped := s.next()
		if stopped {
			return
		}
		if !ok {
			select {
			case <-s.ctx.Done():
				return
			case <-s.notify:
				continue
			}
		}
		s.scan(path)
		s.finish(path)
	}
}

// stop prevents new rescans from starting and waits for the worker to exit.
func (s *rescanScheduler) stop() {
	s.mu.Lock()
	s.closed = true
	s.pending = nil
	s.activeDirty = false
	s.mu.Unlock()

	select {
	case s.notify <- struct{}{}:
	default:
	}
	<-s.done
}

// asyncEventDispatcher moves per-path filtering off an OS event callback onto
// a single bounded worker goroutine. Enqueue never closes its queue channel,
// so concurrent callback teardown cannot panic.
type asyncEventDispatcher struct {
	ctx        context.Context
	queue      chan WatchEvent
	handle     func(WatchEvent)
	onOverflow func(WatchEvent)

	stopCh   chan struct{}
	stopOnce sync.Once
	done     chan struct{}
}

func newAsyncEventDispatcher(
	ctx context.Context,
	capacity int,
	handle func(WatchEvent),
	onOverflow func(WatchEvent),
) *asyncEventDispatcher {
	if ctx == nil {
		ctx = context.Background()
	}
	if capacity <= 0 {
		capacity = DefaultBufferSize
	}
	d := &asyncEventDispatcher{
		ctx:        ctx,
		queue:      make(chan WatchEvent, capacity),
		handle:     handle,
		onOverflow: onOverflow,
		stopCh:     make(chan struct{}),
		done:       make(chan struct{}),
	}
	go d.run()
	return d
}

// enqueue delivers ev to the worker. When the queue is full, an event that a
// rescan can recover is handed to onOverflow and enqueue returns false without
// blocking. A rescan reports only entries that still exist, so it cannot
// recover a removal or the old side of a rename; those events wait for queue
// space instead, so a deletion is never lost.
func (d *asyncEventDispatcher) enqueue(ev WatchEvent) bool {
	select {
	case <-d.stopCh:
		return false
	case <-d.ctx.Done():
		return false
	default:
	}
	select {
	case d.queue <- ev:
		return true
	case <-d.stopCh:
		return false
	case <-d.ctx.Done():
		return false
	default:
	}
	if slices.Contains(ev.Types, EventRemove) || slices.Contains(ev.Types, EventRename) {
		select {
		case d.queue <- ev:
			return true
		case <-d.stopCh:
			return false
		case <-d.ctx.Done():
			return false
		}
	}
	if d.onOverflow != nil {
		d.onOverflow(ev)
	}
	return false
}

func (d *asyncEventDispatcher) run() {
	defer close(d.done)
	for {
		select {
		case <-d.stopCh:
			return
		case <-d.ctx.Done():
			return
		case ev := <-d.queue:
			d.handle(ev)
		}
	}
}

// stop signals the worker to exit and waits until it has returned.
func (d *asyncEventDispatcher) stop() {
	d.stopOnce.Do(func() { close(d.stopCh) })
	<-d.done
}

func (w *watcher) watchedRootFor(path string) string {
	clean := filepath.Clean(path)
	if wp := w.findMostSpecificWatchPath(clean); wp != nil {
		return filepath.Clean(wp.Path)
	}
	return ""
}

// rescanDirForEvent chooses the directory to rescan when an event overflows
// the async dispatch queue, without climbing above the owning watched root.
func (w *watcher) rescanDirForEvent(ev WatchEvent) string {
	if ev.Path == "" {
		return ""
	}
	clean := filepath.Clean(ev.Path)
	if slices.Contains(ev.Flags, "IsDir") {
		return clean
	}
	if root := w.watchedRootFor(clean); root != "" && clean == root {
		return root
	}
	return filepath.Dir(clean)
}
