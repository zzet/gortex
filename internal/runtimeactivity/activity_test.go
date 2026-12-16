package runtimeactivity

import (
	"sync"
	"testing"
	"time"
)

func TestTrackerRunIfQuietRejectsActiveAndRecentWork(t *testing.T) {
	tracker := NewTracker()
	tracker.Begin("watcher")
	if ran, retry := tracker.RunIfQuiet(0, func() { t.Fatal("ran while active") }); ran || retry != 0 {
		t.Fatalf("active RunIfQuiet = (%v, %v), want (false, 0)", ran, retry)
	}
	tracker.End("watcher")

	const quiet = 20 * time.Millisecond
	if ran, retry := tracker.RunIfQuiet(quiet, nil); ran || retry <= 0 || retry > quiet {
		t.Fatalf("recent RunIfQuiet = (%v, %v), want bounded retry", ran, retry)
	}
	time.Sleep(quiet + 5*time.Millisecond)
	called := false
	if ran, retry := tracker.RunIfQuiet(quiet, func() { called = true }); !ran || retry != 0 || !called {
		t.Fatalf("quiet RunIfQuiet = (%v, %v, called=%v), want (true, 0, true)", ran, retry, called)
	}
}

func TestTrackerExclusiveMaintenanceBlocksNewWork(t *testing.T) {
	tracker := NewTracker()
	entered := make(chan struct{})
	release := make(chan struct{})
	maintenanceDone := make(chan struct{})
	go func() {
		defer close(maintenanceDone)
		ran, _ := tracker.RunIfQuiet(0, func() {
			close(entered)
			<-release
		})
		if !ran {
			t.Error("maintenance did not run")
		}
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not enter")
	}

	workStarted := make(chan struct{})
	go func() {
		tracker.Begin("mcp")
		close(workStarted)
		tracker.End("mcp")
	}()
	select {
	case <-workStarted:
		t.Fatal("work started during exclusive maintenance")
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	select {
	case <-maintenanceDone:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not finish")
	}
	select {
	case <-workStarted:
	case <-time.After(time.Second):
		t.Fatal("work remained blocked after maintenance")
	}
}

func TestTrackerConcurrentKindsBalance(t *testing.T) {
	tracker := NewTracker()
	const workers = 32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func() {
			defer wg.Done()
			kind := "watcher"
			if i%2 == 0 {
				kind = "mcp"
			}
			tracker.Begin(kind)
			time.Sleep(time.Millisecond)
			tracker.End(kind)
		}()
	}
	wg.Wait()
	snapshot := tracker.Snapshot()
	if snapshot.Active != 0 || len(snapshot.ByKind) != 0 {
		t.Fatalf("unbalanced snapshot: %+v", snapshot)
	}
	if snapshot.Epoch != workers*2 {
		t.Fatalf("epoch = %d, want %d", snapshot.Epoch, workers*2)
	}
}

func TestTrackerKindEpochCountsTransitionsOfItsKind(t *testing.T) {
	tracker := NewTracker()
	tracker.Begin("mcp")
	tracker.End("mcp")
	tracker.Begin("watcher")
	if got := tracker.KindEpoch("mcp"); got != 2 {
		t.Fatalf("mcp epoch after a call that came and went = %d, want 2", got)
	}
	if got := tracker.KindEpoch("watcher"); got != 1 {
		t.Fatalf("watcher epoch = %d, want 1", got)
	}
	tracker.End("watcher")
	tracker.Begin("")
	if got := tracker.KindEpoch(""); got != 1 || tracker.KindEpoch("unspecified") != 1 {
		t.Fatalf("unnamed kind epoch = %d, want 1 under its normalized name", got)
	}
	var zero Tracker
	if got := zero.KindEpoch("mcp"); got != 0 {
		t.Fatalf("zero-value tracker epoch = %d, want 0", got)
	}
	zero.Begin("mcp")
	if got := zero.KindEpoch("mcp"); got != 1 {
		t.Fatalf("zero-value tracker epoch after Begin = %d, want 1", got)
	}
}

// The interactive pressure decision: busy past two live dispatch grants or
// while any edit receipt is pending; its sequence moves on every transition;
// an exclusion leaves a consumer's own waiting callers out; and the rise
// channel closes at the next rise, or is already closed while busy.
func TestTrackerInteractivePressure(t *testing.T) {
	tracker := NewTracker()
	expect := func(label string, want bool, wantSeq uint64) {
		t.Helper()
		busy, seq := tracker.InteractivePressure()
		if busy != want || seq != wantSeq {
			t.Fatalf("%s: pressure = (%v, %d), want (%v, %d)", label, busy, seq, want, wantSeq)
		}
	}
	expect("idle", false, 0)
	rise := tracker.InteractivePressureRise()
	tracker.BeginDispatch()
	tracker.BeginDispatch()
	expect("two grants", false, 0)
	select {
	case <-rise:
		t.Fatal("the rise channel closed without a rise")
	default:
	}
	tracker.BeginDispatch()
	expect("three grants", true, 1)
	select {
	case <-rise:
	default:
		t.Fatal("the rise channel did not close at the rise")
	}
	select {
	case <-tracker.InteractivePressureRise():
	default:
		t.Fatal("the rise channel of a busy tracker is not closed")
	}
	if busy, seq := tracker.InteractivePressureExcluding(1); busy || seq != 1 {
		t.Fatalf("excluding one waiting caller = (%v, %d), want (false, 1)", busy, seq)
	}
	tracker.EndDispatch()
	expect("back to two grants", false, 2)

	tracker.BeginEditReceipt()
	expect("a pending edit receipt", true, 3)
	if busy, _ := tracker.InteractivePressureExcluding(2); !busy {
		t.Fatal("an exclusion of grants hid a pending edit receipt")
	}
	tracker.BeginEditReceipt()
	tracker.EndEditReceipt()
	expect("one receipt still pending", true, 3)
	tracker.EndEditReceipt()
	expect("every receipt settled", false, 4)

	tracker.EndDispatch()
	tracker.EndDispatch()
	tracker.EndDispatch() // an unbalanced end cannot drive the count negative
	tracker.BeginDispatch()
	tracker.BeginDispatch()
	expect("an underflow repaired to zero", false, 4)
}
