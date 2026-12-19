package indexer

import (
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func controlledBackgroundHandoff(t *testing.T) (*canonicalBackgroundOwner, *Watcher, *PublicationPhaseRecord, time.Time) {
	t.Helper()
	recorder := NewPublicationPhaseRecorder(2, 1)
	w := &Watcher{}
	t.Cleanup(func() { runtime.KeepAlive(recorder); runtime.KeepAlive(w) })
	origin := time.Now()
	record := recorder.Begin("", "controlled-background", PublicationSourceMCPEdit, origin)
	require.True(t, record.bindCanonicalTicket(10, origin))
	b := newCanonicalBackground(record, w, "sample.go", 10, origin)
	b.armStarted(w, "sample.go", 10, false, origin.Add(time.Nanosecond))
	b.armFinished(w, "sample.go", 10, false, origin.Add(2*time.Nanosecond))
	return b, w, record, origin
}
