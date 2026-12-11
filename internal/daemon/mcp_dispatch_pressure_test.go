package daemon

import (
	"testing"

	"github.com/zzet/gortex/internal/runtimeactivity"
)

// Ordinary dispatch grants feed the interactive pressure signal: two live
// grants leave it clear, a third sets it, a grant whose handler is still
// draining after its transport returned keeps it set until the physical
// completion, and protocol grants never count.
func TestDispatchGrantsDriveInteractivePressure(t *testing.T) {
	tracker := runtimeactivity.NewTracker()
	owner := &mcpDispatchCoordinator{pressure: tracker}
	pool := owner.pool(newMCPDispatchSlots(8))
	expect := func(label string, want bool) {
		t.Helper()
		if busy, _ := tracker.InteractivePressure(); busy != want {
			t.Fatalf("%s: interactive pressure = %v, want %v", label, busy, want)
		}
	}

	expect("idle", false)
	first := takeScheduled(t, pool, MCPDispatchFast, "a")
	takeScheduled(t, pool, MCPDispatchFast, "b")
	expect("two ordinary grants", false)

	protocol, err := pool.acquireProtocol(t.Context())
	if err != nil {
		t.Fatalf("protocol grant: %v", err)
	}
	expect("a protocol grant shares capacity without adding pressure", false)
	protocol.complete()

	third := takeScheduled(t, pool, MCPDispatchFast, "c")
	expect("three ordinary grants", true)
	_, seq := tracker.InteractivePressure()

	release := retainedDispatchCompletion(t, third)
	third.complete() // the transport returned; the handler still drains
	expect("a draining grant still counts", true)
	release()
	expect("the physical completion returned the grant", false)
	release() // a duplicate release returns nothing more
	first.complete()
	first.complete()
	expect("duplicate completions", false)
	if _, after := tracker.InteractivePressure(); after != seq+1 {
		t.Fatalf("pressure transitions = %d, want %d", after, seq+1)
	}
}
