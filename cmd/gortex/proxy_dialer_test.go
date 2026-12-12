package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/daemon"
)

// receiveTestDialResult returns the next restored client the dialer hands
// over, failing after two seconds.
func receiveTestDialResult(t *testing.T, d *proxyDialer) proxyDialResult {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case result := <-d.results:
			if result.client != nil {
				return result
			}
		case <-deadline:
			t.Fatal("the dialer handed over no client")
		}
	}
}

// The handover of a restored client is synchronous. The relay may read a
// result late, after the host changed its protocol state, and then queues
// the same snapshot twice: once for the state change and once when it closes
// the stale client. The dialer must not dial while its client is pending,
// must dial once for the queued snapshot after the relay closes the stale
// client, and must stay idle once the relay installs a client. So the next
// request after a later loss is the third dial, not the fourth.
func TestProxyDialerWaitsForHandoverVerdict(t *testing.T) {
	const clients = 4
	pool := make(chan *daemon.Client, clients)
	for i := 0; i < clients; i++ {
		client, _ := newTestProxyDaemon(t, "daemon-a")
		pool <- client
	}
	var dials atomic.Int32
	var verdictSent atomic.Bool
	var dialedWhilePending atomic.Bool
	dial := func(daemon.Handshake) (*daemon.Client, error) {
		if dials.Add(1) == 2 && !verdictSent.Load() {
			dialedWhilePending.Store(true)
		}
		return <-pool, nil
	}
	d := newProxyDialer(testProxyHandshake(), dial, testProxyTimings())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go d.run(ctx)

	d.want <- proxyRestoreSnapshot{stateGen: 1}
	stale := receiveTestDialResult(t, d)
	if stale.stateGen != 1 {
		t.Fatalf("first result is for state %d, want 1", stale.stateGen)
	}

	// The host changed its protocol state before the relay read the result:
	// the relay queues the new snapshot.
	d.want <- proxyRestoreSnapshot{stateGen: 2}
	// The relay reads the stale result, closes it, queues the same snapshot
	// again and tells the dialer to dial again.
	_ = stale.client.Close()
	select {
	case <-d.want:
	default:
	}
	d.want <- proxyRestoreSnapshot{stateGen: 2}
	verdictSent.Store(true)
	d.dialAgain()

	current := receiveTestDialResult(t, d)
	if current.stateGen != 2 {
		t.Fatalf("second result is for state %d, want 2", current.stateGen)
	}
	if dialedWhilePending.Load() {
		t.Fatal("the dialer dialed again before the relay decided about its pending client")
	}
	d.stopDialing()

	// A later loss asks for a new connection.
	d.want <- proxyRestoreSnapshot{stateGen: 3}
	next := receiveTestDialResult(t, d)
	if next.stateGen != 3 {
		t.Fatalf("result after the loss is for state %d, want 3: the dialer dialed for a snapshot it was already given", next.stateGen)
	}
	if got := dials.Load(); got != 3 {
		t.Fatalf("dials = %d, want 3: one per snapshot the relay still wanted", got)
	}
	d.stopDialing()
}
