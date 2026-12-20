package indexer

import (
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func attemptWindowFixture(t *testing.T) (*PublicationPhaseRecorder, *PublicationPhaseRecord, *PublicationStamps, time.Time) {
	t.Helper()
	origin := time.Now()
	recorder := NewPublicationPhaseRecorder(1, 1)
	record := recorder.Begin("", "original", PublicationSourceMCPEdit, origin)
	require.True(t, record.bindCanonicalTicket(7, origin.Add(time.Millisecond)))
	stamps := record.newCanonicalPatchStamps()
	stamps.markAt(PublicationCycleStarted, origin.Add(3*time.Millisecond))
	stamps.markAt(PublicationPatchExecutionStarted, origin.Add(4*time.Millisecond))
	stamps.markAt(PublicationPatchExecutionFinished, origin.Add(5*time.Millisecond))
	record.Absorb(stamps)
	t.Cleanup(func() { runtime.KeepAlive(recorder) })
	return recorder, record, stamps, origin
}
