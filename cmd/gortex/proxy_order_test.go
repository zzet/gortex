package main

import (
	"fmt"
	"strconv"
	"testing"
	"time"
)

// Reads parked by a dropped connection are replayed to the same daemon
// instance in the order the host sent them.
func TestRelayReplaysParkedReadsInArrivalOrder(t *testing.T) {
	initial, daemonA := newTestProxyDaemon(t, testDaemonInstance)
	restarted, daemonB := newTestProxyDaemon(t, testDaemonInstance)
	queue := &testDialQueue{}
	relay := startTestRelay(t, initial, queue.dial, testProxyTimings())

	const reads = 8
	for i := 1; i <= reads; i++ {
		relay.send(t, `{"jsonrpc":"2.0","id":`+strconv.Itoa(i)+`,"method":"tools/call","params":{"name":"read","arguments":{"operation":"source"}}}`)
		if got := daemonA.next(t); !testFrameHasID(got, strconv.Itoa(i)) {
			t.Fatalf("read %d was not forwarded: %s", i, got)
		}
	}
	queue.push(restarted)
	daemonA.stop()

	for i := 1; i <= reads; i++ {
		if got := daemonB.next(t); !testFrameHasID(got, strconv.Itoa(i)) {
			t.Fatalf("replayed frame %d = %s, want read %d", i, got, i)
		}
	}
}

// The stderr line for dropped host frames is rate-limited per kind, and the
// kind is the method the host chose. The relay remembers a bounded number of
// kinds; past the bound, new kinds share one.
func TestRelayDropLogKindsAreBounded(t *testing.T) {
	state := &proxyRelayState{
		stderr:     &lockedBuffer{},
		timings:    testProxyTimings(),
		dropLogged: make(map[string]time.Time),
	}
	for i := 0; i < 4*proxyDropLogKindsMax; i++ {
		state.logDropped(fmt.Sprintf("notifications/custom_%d", i))
	}
	if got := len(state.dropLogged); got > proxyDropLogKindsMax+1 {
		t.Fatalf("remembered kinds = %d, want at most %d", got, proxyDropLogKindsMax+1)
	}
	if _, ok := state.dropLogged["other"]; !ok {
		t.Fatal("kinds past the bound were not logged as other")
	}
}
