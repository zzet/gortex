package store_sqlite

import (
	"context"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

var (
	errWALReclaimEditBurst       = errors.New("store_sqlite: wal reclaim deferred: edit burst")
	errWALReclaimInteractiveRead = errors.New("store_sqlite: wal reclaim deferred: interactive read")

	// Last resort alone can resume after a continuously held marker, or
	// after repeated deferrals even when different sessions trade markers.
	walInteractiveReadStandDownMax           = 30 * time.Second
	walReclaimInteractiveOverrideAfter int32 = 3
)

type walInteractiveReads struct {
	mu            sync.Mutex // orders activation/release with writer and read-gate admission
	active        atomic.Int32
	since         atomic.Int64 // first announcement in the current episode
	standDownLog  atomic.Bool
	lastResortDef atomic.Int32
}

// AnnounceInteractiveRead marks only an in-flight edit acknowledgement or the
// same session's edited-file read-back. The caller releases it when that call
// ends, including cancellation. It does not retain an idle session marker.
func (s *Store) AnnounceInteractiveRead() func() {
	if s.coreless() {
		return func() {}
	}
	state := &s.walReclaim.interactive
	state.mu.Lock()
	if state.active.Load() == 0 {
		state.since.Store(time.Now().UnixNano())
		state.standDownLog.Store(false)
	}
	state.active.Add(1)
	state.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			state.mu.Lock()
			if state.active.Add(-1) == 0 {
				state.since.Store(0)
			}
			state.mu.Unlock()
		})
	}
}

func (s *Store) interactiveReadYieldActiveFor(lastResort, override bool) bool {
	state := &s.walReclaim.interactive
	if state.active.Load() == 0 || (lastResort && override) {
		return false
	}
	if lastResort {
		if since := state.since.Load(); since != 0 {
			if age := time.Since(time.Unix(0, since)); age > walInteractiveReadStandDownMax {
				if state.standDownLog.CompareAndSwap(false, true) {
					log.Printf("store_sqlite: WARN interactive read markers held for %s (count=%d); last-resort WAL reclaim resumes despite them",
						age.Round(time.Second), state.active.Load())
				}
				return false
			}
		}
	}
	return true
}

func (s *Store) interactiveReadYieldActive(res *walReclaimResult) bool {
	return s.interactiveReadYieldActiveFor(res.lastResort || res.writerTurn, res.interactiveOverride)
}

func (s *Store) editBurstActive() bool {
	return s.buildLaneBusy() || s.editIntentActive() || s.writeDemandCause() != nil
}

func (r *walReclaimResult) burstException() bool {
	return r.bulkCompletion || r.hardCap || r.lastResort
}

// Writer demand keeps its first-cause precedence. Interactive reads win
// independently of edit demand, except for a last resort past stand-down.
func (s *Store) reclaimYieldCause(ctx context.Context, r *walReclaimResult) error {
	if r.closedGateSeed {
		return nil
	}
	if !r.burstException() {
		if demand := s.reclaimDemandCause(r); demand != nil {
			noteWALReclaimDemand(ctx, demand)
			r.deferredEditBurst = true
			r.reason = "writer_waiting"
			return demand
		}
	}
	if s.interactiveReadYieldActive(r) {
		r.deferredInteractiveRead = true
		r.reason = "interactive_read"
		return errWALReclaimInteractiveRead
	}
	return nil
}

// Long completion and every read-gate closure wait for an edit gap. A short
// open-gate reset may still proceed during a build when no writer needs it.
func (s *Store) reclaimCompletionCause(ctx context.Context, r *walReclaimResult) error {
	if r.closedGateSeed {
		return nil
	}
	if err := s.reclaimYieldCause(ctx, r); err != nil {
		return err
	}
	completionBurst := s.editBurstActive()
	if r.warmupShrink && s.warmupWALWaiters.Load() > 0 {
		// The producer holds no store lock while it waits for this shrink.
		// Exempt its build lane; competing writers and interactive reads still win.
		completionBurst = s.writeDemandCause() != nil
	}
	if !r.burstException() && completionBurst {
		r.deferredEditBurst = true
		r.reason = "edit_burst"
		return errWALReclaimEditBurst
	}
	return nil
}

// Waiting for the ordinary semaphore does not reserve reclaim admission.
// Recheck under the same mutex as marker activation before recording an actual
// reclaim hold; an interactive read arriving while it queued wins admission.
func (s *Store) lockWALReclaimWriter(ctx context.Context, r *walReclaimResult) error {
	if err := s.reclaimYieldCause(ctx, r); err != nil {
		return err
	}
	if err := s.writeMu.lockContext(ctx, false); err != nil {
		return err
	}
	state := &s.walReclaim.interactive
	state.mu.Lock()
	if err := s.reclaimYieldCause(ctx, r); err != nil {
		state.mu.Unlock()
		s.writeMu.Unlock()
		return err
	}
	// A pressure override may finish on the open-gate path if the lane
	// goes idle during the copy. Both paths charge the first admission.
	if r.leaseOverride && r.pressure && r.completionAt == 0 {
		r.completionAt = time.Now().UnixNano()
	}
	s.writeMu.beginReclaim(s.editBurstActive())
	check := s.editBurstActive
	s.writeMu.reclaimBurstCheck.Store(&check)
	if r.hardCap || r.lastResort {
		s.writeMu.reclaimHardExceptions.Add(1)
	} else if r.bulkCompletion {
		s.writeMu.reclaimBulkExceptions.Add(1)
	}
	state.mu.Unlock()
	return nil
}

// Shrink/configuration completion may outlive a short reset. Revalidate the
// edit-gap condition after queuing, before starting that work. Interactive
// admission itself remains ordered by lockWALReclaimWriter.
func (s *Store) lockWALReclaimCompletion(ctx context.Context, r *walReclaimResult) error {
	if err := s.reclaimCompletionCause(ctx, r); err != nil {
		return err
	}
	if err := s.lockWALReclaimWriter(ctx, r); err != nil {
		return err
	}
	if err := s.reclaimCompletionCause(ctx, r); err != nil {
		s.writeMu.Unlock()
		return err
	}
	return nil
}

func (s *Store) noteReclaimDeferral(r *walReclaimResult) {
	s.walReclaim.update(func(st *WALReclaimStats) {
		if r.deferredEditBurst {
			st.DeferredEditBurst++
		}
		if r.deferredInteractiveRead {
			st.DeferredInteractiveRead++
		}
	})
}
