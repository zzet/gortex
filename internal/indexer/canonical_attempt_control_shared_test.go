package indexer

import (
	"testing"
	"time"
)

// Actual observed endpoints drive the same accumulator as production. No
// expected control duration is obtained by subtracting known laps from a wall.
func completeControlledAttempt(t *testing.T) (*PublicationStamps, time.Time, canonicalPatchEvidence) {
	t.Helper()
	origin := time.Now()
	s := &PublicationStamps{patchLaps: &canonicalPatchLaps{origin: origin, ticket: 1, enqueued: origin}}
	at := func(n int) time.Time { return origin.Add(time.Duration(n) * time.Millisecond) }
	s.markAt(PublicationCycleStarted, at(1))
	s.startAttemptControl(at(1))
	cohort := s.beginCanonicalAdmissionAt(canonicalCohortAdmission, at(2))
	cohort.endAt(at(3))
	batch := s.beginCanonicalAdmissionAt(canonicalBatchAdmission, at(4))
	batch.endAt(at(5))
	s.recordCanonicalLaneWaitAt(false, at(6))
	s.recordCanonicalLaneWaitAt(true, at(7))
	s.switchAttemptControlAt(patchInspection, at(8))
	s.markAt(PublicationPatchExecutionStarted, at(10))
	s.switchAttemptControlAt(patchExecutorControl, at(10))
	for kind := patchGateWait; kind <= patchDerived; kind++ {
		start := 12 + 2*int(kind)
		lap := s.beginPatchLapAt(kind, at(start))
		lap.endAt(at(start + 1))
		if kind == patchDerived {
			s.markAt(PublicationPatchDerivedStarted, at(start))
			s.markAt(PublicationPatchDerivedFinished, at(start+1))
		}
	}
	analysis := s.beginPatchLapAt(patchBookkeeping, at(26))
	analysis.endAt(at(27))
	s.markAt(PublicationPatchExecutionFinished, at(28))
	s.switchAttemptControlAt(patchAttemptFinalize, at(28))
	s.mu.Lock()
	early := s.patchLaps.freeze(origin)
	s.patchLaps.finishAttemptControlLocked(at(31))
	s.mu.Unlock()
	return s, origin, early
}
