package store_sqlite

import (
	"testing"
	"time"
)

func TestCheckpointReaderSelectionSkipsInactiveIntervals(t *testing.T) {
	gate := newSQLiteReadGate()
	checkpoint := time.Unix(60, 0)
	now := checkpoint.Add(time.Second)
	track := func(label string, offset time.Duration, entered bool) *gatedConn {
		conn := &gatedConn{gate: gate, epoch: 1}
		conn.since.Store(checkpoint.Add(offset).UnixNano())
		conn.label.Store(label)
		gate.track(conn)
		conn.entered.Store(entered)
		return conn
	}

	retiring := track("retiring", -20*time.Second, true)
	// Pause the release at the transition before untrack removes membership.
	if !retiring.entered.CompareAndSwap(true, false) {
		t.Fatal("fixture did not reach retirement")
	}
	entering := track("entering", -15*time.Second, false)
	oldest := track("oldest live", -10*time.Second, true)
	younger := track("younger live", -time.Second, true)
	track("admitted after checkpoint start", time.Millisecond, true)

	want := activeReader{Epoch: 1, Age: 11 * time.Second, Label: "oldest live"}
	if got, found := gate.oldestReaderAtCheckpointStart(checkpoint, now); !found || got != want {
		t.Errorf("inactive tracked interval displaced the oldest live reader: got %+v found=%v, want %+v", got, found, want)
	}

	gate.untrack(retiring)
	gate.untrack(entering)
	gate.untrack(oldest)
	if got, found := gate.oldestReaderAtCheckpointStart(checkpoint, now); !found || got.Label != "younger live" {
		t.Fatalf("next eligible live reader: got %+v found=%v", got, found)
	}
	gate.untrack(younger)
	if got, found := gate.oldestReaderAtCheckpointStart(checkpoint, now); found {
		t.Fatalf("a post-start reader was attributed to the checkpoint: %+v", got)
	}
}
