package indexer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func scalarPatchFixture(t *testing.T) (*PublicationPhaseRecord, *PublicationStamps, time.Time) {
	t.Helper()
	origin := time.Now()
	r := NewPublicationPhaseRecorder(1, 1).Begin("", "scalar", PublicationSourceMCPEdit, origin)
	require.True(t, r.bindCanonicalTicket(1, origin.Add(time.Millisecond)))
	s := &PublicationStamps{patchLaps: &canonicalPatchLaps{}}
	s.markAt(PublicationPatchExecutionStarted, origin.Add(2*time.Millisecond))
	return r, s, origin
}

func scalarSpan(s *PublicationStamps, lap canonicalPatchLap, origin time.Time, from, through time.Duration) {
	span := s.beginPatchLapAt(lap, origin.Add(from))
	span.endAt(origin.Add(through))
}
