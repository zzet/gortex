package indexer

import "time"

// A lost event signal asks for a walk of the whole tree. Under heavy churn, a
// package install for example, signals keep arriving for as long as it lasts,
// and nearly every walk finds nothing. The first signal is answered at once,
// later walks keep a distance that doubles while they find nothing. The
// longest pause is also the longest extra wait for a change whose event was
// lost.
const (
	reconcilePauseMin = time.Second
	reconcilePauseMax = 4 * time.Second
)

// reconcilePace spaces the full-tree walks of one watcher. The zero value lets
// the next walk start at once. Guarded by Watcher.reconcileMu.
type reconcilePace struct {
	pause   time.Duration
	walked  time.Time
	urgent  bool
	hurried chan struct{} // open while a walk waits, closed by hurry
}

// signalled starts the pauses over when a signal comes after a quiet spell. It
// goes by the signal, not by the walk: a walk always starts a little after its
// pause ends.
func (p *reconcilePace) signalled(now time.Time) {
	if now.Sub(p.walked) > reconcilePauseMax {
		p.pause = 0
	}
}

// delay is how long the next walk still has to wait.
func (p *reconcilePace) delay(now time.Time) time.Duration {
	if p.urgent {
		return 0
	}
	return max(0, p.pause-now.Sub(p.walked))
}

// finished records the end of a walk and sets the pause after it.
func (p *reconcilePace) finished(now time.Time, foundChange bool) {
	if foundChange {
		p.pause = 0
	}
	p.pause = min(max(2*p.pause, reconcilePauseMin), reconcilePauseMax)
	p.walked = now
}

// hurry lets the next walk start without a pause, also one that already waits.
func (p *reconcilePace) hurry() {
	p.urgent = true
	if p.hurried != nil {
		close(p.hurried)
		p.hurried = nil
	}
}

// awaitReconcileTurn waits for the pause between full-tree walks and claims the
// signals the coming walk answers. A stop ends the pause but not the walk: the
// stopped walk records what it leaves unread for the next watcher. The pause
// needs the stopCtx that NewWatcher sets, a bare Watcher literal has none.
func (w *Watcher) awaitReconcileTurn() (generation uint64, fn func()) {
	w.reconcileMu.Lock()
	defer w.reconcileMu.Unlock()
	if delay := w.reconcilePace.delay(time.Now()); delay > 0 {
		hurried := make(chan struct{})
		w.reconcilePace.hurried = hurried
		w.reconcileMu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-hurried:
		case <-w.stopCtx.Done():
		}
		timer.Stop()
		w.reconcileMu.Lock()
		w.reconcilePace.hurried = nil
	}
	w.reconcilePace.urgent = false
	return w.reconcileGeneration, w.reconcileFn
}
