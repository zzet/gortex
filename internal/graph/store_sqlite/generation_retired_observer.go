package store_sqlite

import "time"

// RetiredGeneration is one finished retirement: the payload is gone and the
// catalog row with it.
type RetiredGeneration struct {
	Generation ViewGeneration
	// Rows is what this process deleted for it, over every pass.
	Rows int64
	// Worked is the time spent in those passes, Elapsed the time since this
	// process first fenced the generation: the difference is waiting.
	Worked, Elapsed time.Duration
	// Resumed reports a retirement another process (or an evicted seal) had
	// begun, whose rows and time are not in the figures above.
	Resumed bool
}

// OnGenerationRetired installs the store's observer of finished retirements,
// whichever path ran them (nil removes it). It runs on the retiring goroutine
// after the catalog row is deleted, under that generation's retirement gate: it
// must not block or retire generations itself.
func (s *Store) OnGenerationRetired(observer func(RetiredGeneration)) {
	if s.coreless() {
		return
	}
	if observer == nil {
		s.generationRetired.Store(nil)
		return
	}
	s.generationRetired.Store(&observer)
}

func (s *Store) noteGenerationRetired(row ViewGeneration, state *payloadSweepState) {
	observer := s.generationRetired.Load()
	if observer == nil {
		return
	}
	retired := RetiredGeneration{Generation: row}
	state.mu.Lock()
	retired.Rows, retired.Worked, retired.Resumed = state.rows, state.worked, state.resumed
	if !state.fencedAt.IsZero() {
		retired.Elapsed = time.Since(state.fencedAt)
	}
	state.mu.Unlock()
	(*observer)(retired)
}

// notePass adds one pass's deleted rows and time to the generation's total.
func (p *payloadSweepState) notePass(rows int64, worked time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rows += rows
	p.worked += worked
}
