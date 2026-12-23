package hooks

import (
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These tests race the session-state writers the way parallel hook processes
// do. Each must keep every update; without the session-state lock a load,
// modify and save drops the updates of whoever saved in between. To see them
// fail first, make updateSessionState skip lockStateFile and run
// `go test -race -count=20 -run 'TestSessionStateWriters' ./internal/hooks/`:
// at least one run loses entries, double-fires the notice, or miscounts the
// streak.

// runConcurrently starts every fn at once and waits for all of them.
func runConcurrently(fns ...func()) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, fn := range fns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			fn()
		}()
	}
	close(start)
	wg.Wait()
}

// A refused graph edit arms a checkout's read-only fallback while other agents
// in the session record their write targets. Neither may drop the other's.
func TestSessionStateWriters_MutationFallbackKeepsConcurrentWriteTargets(t *testing.T) {
	withSessionDir(t)
	withSessionStateLockWait(t, 30*time.Second)
	const workers = 8
	at := time.Now()
	var (
		fns       []func()
		wantPaths []string
		wantRoots []string
	)
	for i := range workers {
		files := []string{"w" + strconv.Itoa(i) + "a.go", "w" + strconv.Itoa(i) + "b.go"}
		wantPaths = append(wantPaths, files...)
		fns = append(fns, func() {
			for _, f := range files {
				recordSessionWriteTargets(HookInput{SessionID: "s", ToolName: "Edit",
					ToolInput: map[string]any{"file_path": f}})
			}
		})
		roots := []string{mutationRootFixture(t), mutationRootFixture(t)}
		wantRoots = append(wantRoots, roots...)
		fns = append(fns, func() {
			for _, root := range roots {
				observeMutationFallback(mutationPostFixture(root, "s", true, legacyStaleRefusal), at)
			}
		})
	}
	runConcurrently(fns...)

	st := loadSessionState("s")
	slices.Sort(wantPaths)
	slices.Sort(st.WrittenPaths)
	if !slices.Equal(st.WrittenPaths, wantPaths) {
		t.Errorf("WrittenPaths = %v, want %v", st.WrittenPaths, wantPaths)
	}
	for _, root := range wantRoots {
		if !mutationFallbackLive(st, root, at) {
			t.Errorf("refusal for %s was lost; MutationRefusals = %v", root, st.MutationRefusals)
		}
	}
}

// Concurrent hooks that find the daemon down must emit the notice once, and
// must not drop a write target recorded at the same time.
func TestSessionStateWriters_DaemonDownNoticeFiresOnce(t *testing.T) {
	withSessionDir(t)
	withSessionStateLockWait(t, 30*time.Second)
	const calls = 16
	var notices atomic.Int32
	var fns []func()
	for i := range calls {
		fns = append(fns, func() {
			if daemonDownNoticeOnce("s") != "" {
				notices.Add(1)
			}
			markGraphConsulted("s")
			recordSessionWriteTargets(HookInput{SessionID: "s", ToolName: "Edit",
				ToolInput: map[string]any{"file_path": "f" + strconv.Itoa(i) + ".go"}})
		})
	}
	runConcurrently(fns...)

	if got := notices.Load(); got != 1 {
		t.Errorf("notice emitted %d times, want once", got)
	}
	st := loadSessionState("s")
	if !st.DaemonDownNotified || !st.GraphConsulted || len(st.WrittenPaths) != calls {
		t.Errorf("state lost updates: notified %v, consulted %v, %d of %d paths",
			st.DaemonDownNotified, st.GraphConsulted, len(st.WrittenPaths), calls)
	}
}

// Concurrent fallback calls each count toward the nudge streak, so a burst of
// k*nudgeThreshold calls nudges exactly k times and leaves the streak at zero.
func TestSessionStateWriters_NudgeStreakCountsConcurrentCalls(t *testing.T) {
	withSessionDir(t)
	withSessionStateLockWait(t, 30*time.Second)
	const bursts = 4
	var nudges atomic.Int32
	fns := make([]func(), bursts*nudgeThreshold)
	for i := range fns {
		fns[i] = func() {
			if extendNonSymbolicStreak("s") {
				nudges.Add(1)
			}
		}
	}
	runConcurrently(fns...)

	if got := nudges.Load(); got != bursts {
		t.Errorf("nudged %d times, want %d", got, bursts)
	}
	if got := loadSessionState("s").NonSymbolicStreak; got != 0 {
		t.Errorf("NonSymbolicStreak = %d, want 0", got)
	}
}
