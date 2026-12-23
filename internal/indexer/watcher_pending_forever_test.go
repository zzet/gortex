//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

// Characterization tests for the watcher states change.detect can read for
// ever (#1066 Part A). Recovery after one success is already pinned per lane by
// TestMutationRetrySurvivesCallerCancellation (point),
// TestMutationAdmissionTimeoutRetriesAndKeepsTicketPending (admission-deferred)
// and TestStormMutationRetryMergesNewerState (storm). These tests pin the other
// half: while the failures continue, every lane keeps the generation pending
// and keeps raising its retry attempt with no cap, so the path stays in
// TierPaths as pending and detect labels it pending for as long as the
// failures last. Bounded retry (#1071) changes that and flips these tests.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// foreverAttempts is how many consecutive failures each lane must survive
// without turning terminal; well past any plausible attempt cap.
const foreverAttempts = 25

// maxAttemptRecorder is a mutationRetryDelayFn that records the highest retry
// attempt it was asked about and closes reached once that attempt hits want.
type maxAttemptRecorder struct {
	max     atomic.Int32
	reached chan struct{}
	once    sync.Once
	want    int32
	delay   time.Duration
}

func newMaxAttemptRecorder(want int, delay time.Duration) *maxAttemptRecorder {
	return &maxAttemptRecorder{reached: make(chan struct{}), want: int32(want), delay: delay}
}

func (r *maxAttemptRecorder) delayFor(attempt int) time.Duration {
	for {
		prior := r.max.Load()
		if int32(attempt) <= prior || r.max.CompareAndSwap(prior, int32(attempt)) {
			break
		}
	}
	if int32(attempt) >= r.want {
		r.once.Do(func() { close(r.reached) })
	}
	return r.delay
}

func (r *maxAttemptRecorder) await(t *testing.T, lane string) {
	t.Helper()
	select {
	case <-r.reached:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s lane reached retry attempt %d, want %d", lane, r.max.Load(), r.want)
	}
}

// requirePendingForever asserts the generation is still pending: not
// completed, not failed, no relations stamp, and listed by TierPaths.
func requirePendingForever(t *testing.T, w *Watcher, ticket *MutationTicket, lane string) {
	t.Helper()
	select {
	case result := <-ticket.Done:
		t.Fatalf("%s lane turned terminal under continuing failures: %+v", lane, result)
	default:
	}
	state := w.TierState(ticket.Path)
	if state.Failed || !state.RelationsAt.IsZero() || state.Generation != ticket.Generation {
		t.Fatalf("%s lane tier state = %+v, want pending generation %d", lane, state, ticket.Generation)
	}
	if _, listed := w.TierPaths()[ticket.Path]; !listed {
		t.Fatalf("%s lane path missing from TierPaths: detect would not label it", lane)
	}
}

func TestDetectPendingForeverPointLane(t *testing.T) {
	w := newMutationRetryTestWatcher(t)
	recorder := newMaxAttemptRecorder(foreverAttempts, time.Millisecond)
	w.mutationRetryDelayFn = recorder.delayFor
	var patches atomic.Int32
	w.pointMutationPatch = func(string, ChangeKind, uint64) error {
		patches.Add(1)
		return fmt.Errorf("writer gate: %w", context.DeadlineExceeded)
	}

	ticket := w.scheduleFileMutation("forever-point.go", ChangeModified)
	recorder.await(t, "point")
	requirePendingForever(t, w, ticket, "point")
	if patches.Load() < foreverAttempts {
		t.Fatalf("point lane patched %d times for retry attempt %d", patches.Load(), recorder.max.Load())
	}
	t.Logf("point lane: %d patches, retry attempt %d, still pending", patches.Load(), recorder.max.Load())
}

func TestDetectPendingForeverAdmissionLane(t *testing.T) {
	w := newMutationRetryTestWatcher(t)
	installBlockedMutationAdmission(w) // every slot stays held
	recorder := newMaxAttemptRecorder(foreverAttempts, time.Millisecond)
	w.mutationAdmissionWaitFn = func() time.Duration { return time.Millisecond }
	w.mutationRetryDelayFn = recorder.delayFor
	var patches atomic.Int32
	w.pointMutationPatch = func(string, ChangeKind, uint64) error {
		patches.Add(1)
		return nil
	}

	ticket := w.scheduleFileMutation("forever-admission.go", ChangeModified)
	recorder.await(t, "admission")
	requirePendingForever(t, w, ticket, "admission")
	if patches.Load() != 0 {
		t.Fatalf("admission lane patched %d times without a slot", patches.Load())
	}
	t.Logf("admission lane: retry attempt %d without a slot, still pending", recorder.max.Load())
}

func TestDetectPendingForeverStormLane(t *testing.T) {
	w := newMutationRetryTestWatcher(t)
	const path = "forever-storm.go"
	done := make(chan MutationResult, 1)
	w.mu.Lock()
	w.pendingGeneration[path] = 1
	w.mutationWaiters = map[string]map[uint64]mutationWaiter{path: {1: {done: done}}}
	w.mu.Unlock()
	w.stormMu.Lock()
	w.stormBatch[path] = ChangeModified
	w.stormGenerations[path] = 1
	w.stormMu.Unlock()

	// The storm retry timer is parked for an hour and each drain is driven by
	// hand, so the attempt count is exact.
	recorder := newMaxAttemptRecorder(foreverAttempts, time.Hour)
	w.mutationRetryDelayFn = recorder.delayFor
	var drains atomic.Int32
	w.batchReindex = func([]string) (*IndexResult, error) {
		drains.Add(1)
		return nil, fmt.Errorf("busy: %w", context.DeadlineExceeded)
	}

	for range foreverAttempts {
		w.drainStorm()
		w.stormMu.Lock()
		w.stopStormTimerLocked(&w.stormQueue)
		w.stormMu.Unlock()
	}
	recorder.await(t, "storm")
	select {
	case result := <-done:
		t.Fatalf("storm lane turned terminal under continuing failures: %+v", result)
	default:
	}
	w.stormMu.Lock()
	attempt, queued := w.stormRetryAttempt, w.stormGenerations[path]
	w.stormMu.Unlock()
	if attempt != foreverAttempts || queued != 1 || drains.Load() != foreverAttempts {
		t.Fatalf("storm lane attempt=%d queued generation=%d drains=%d, want %d/1/%d",
			attempt, queued, drains.Load(), foreverAttempts, foreverAttempts)
	}
	t.Logf("storm lane: %d drains, retry attempt %d, generation still queued", drains.Load(), attempt)
}

// The watcher keys retained failures by the exact path a patch used. A
// single-path reindex spelled differently (case on a case-insensitive volume,
// or the other spelling of a symlinked temp dir) captures no repair, so the
// failed tier — which canonical detect reads on a watched repository — stays
// until a later successful patch of the original spelling.
func TestCaptureTierRepairSkipsDifferentlySpelledPath(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Foo.go")
	if err := os.WriteFile(path, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := &Watcher{failedPaths: map[string]MutationTierState{path: {Generation: 3, Failed: true}}}
	if w.CaptureTierRepair(path) == nil {
		t.Fatal("the failure's own spelling captured no repair; the fixture is wrong")
	}
	if repair := w.CaptureTierRepair(filepath.Join(root, "foo.go")); repair != nil {
		t.Fatal("a case variant captured a repair")
	}
	_, statErr := os.Stat(filepath.Join(root, "foo.go"))
	t.Logf("case-insensitive volume=%t; case variant repaired=false", statErr == nil)

	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if resolved == root {
		t.Log("the temp dir has no second spelling on this host; symlink case not exercised")
		return
	}
	w = &Watcher{failedPaths: map[string]MutationTierState{filepath.Join(resolved, "Foo.go"): {Generation: 4, Failed: true}}}
	if repair := w.CaptureTierRepair(path); repair != nil {
		t.Fatal("the unresolved spelling captured a repair")
	}
}
