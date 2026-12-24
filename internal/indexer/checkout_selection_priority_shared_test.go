package indexer

import (
	"testing"
	"time"
)

func awaitCheckoutSelectionQueues(t testing.TB, gate *ViewBuildGate, interactive, background int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		stats := gate.Stats()
		if stats.InteractiveQueued == interactive && stats.BackgroundQueued == background {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("queue did not reach interactive=%d background=%d: %+v", interactive, background, gate.Stats())
}
