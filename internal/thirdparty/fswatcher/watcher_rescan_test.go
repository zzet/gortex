package fswatcher

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRescanSchedulerCoalescesDuplicateAndDescendantDrops(t *testing.T) {
	root := filepath.Clean(t.TempDir())
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondDone := make(chan struct{})

	var (
		mu          sync.Mutex
		scans       []string
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		callNum     atomic.Int32
	)

	s := newRescanScheduler(context.Background(), func(path string) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		mu.Lock()
		scans = append(scans, path)
		mu.Unlock()

		n := callNum.Add(1)
		if n == 1 {
			close(firstStarted)
			<-releaseFirst
		} else if n == 2 {
			close(secondDone)
		}
	}, func(string) string { return root })
	defer s.stop()

	s.enqueue(root)
	<-firstStarted

	// Flood duplicate root drops and descendant drops while the first scan runs.
	for range 20 {
		s.enqueue(root)
		s.enqueue(filepath.Join(root, "sub"))
		s.enqueue(filepath.Join(root, "sub", "deep"))
	}
	close(releaseFirst)
	<-secondDone
	s.stop()

	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent rescans = %d, want 1", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(scans, []string{root, root}) {
		t.Fatalf("scans = %v, want [%s %s]", scans, root, root)
	}
}

func TestRescanSchedulerSubsumesQueuedDescendantsUnderAncestor(t *testing.T) {
	base := filepath.Clean(t.TempDir())
	gate := filepath.Join(base, "gate")
	root := filepath.Join(base, "repo")

	gateStarted := make(chan struct{})
	releaseGate := make(chan struct{})
	repoDone := make(chan struct{})

	var (
		mu    sync.Mutex
		scans []string
	)
	s := newRescanScheduler(context.Background(), func(path string) {
		mu.Lock()
		scans = append(scans, path)
		mu.Unlock()
		if path == gate {
			close(gateStarted)
			<-releaseGate
			return
		}
		if path == root {
			close(repoDone)
		}
	}, func(string) string { return root })
	defer s.stop()

	s.enqueue(gate)
	<-gateStarted

	// Queue descendants, then their ancestor, then another descendant.
	s.enqueue(filepath.Join(root, "a"))
	s.enqueue(filepath.Join(root, "b", "c"))
	s.enqueue(root)
	s.enqueue(filepath.Join(root, "d"))
	close(releaseGate)
	<-repoDone
	s.stop()

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(scans, []string{gate, root}) {
		t.Fatalf("scans = %v, want [%s %s]", scans, gate, root)
	}
}

func TestRescanSchedulerCollapsesSiblingBurstToSharedParent(t *testing.T) {
	base := filepath.Clean(t.TempDir())
	gate := filepath.Join(base, "gate")
	root := filepath.Join(base, "repo")
	objects := filepath.Join(root, "nested", ".git", "objects")

	gateStarted := make(chan struct{})
	releaseGate := make(chan struct{})
	objectsDone := make(chan struct{})

	var (
		mu    sync.Mutex
		scans []string
	)
	s := newRescanScheduler(context.Background(), func(path string) {
		mu.Lock()
		scans = append(scans, path)
		mu.Unlock()
		if path == gate {
			close(gateStarted)
			<-releaseGate
			return
		}
		if path == objects {
			close(objectsDone)
		}
	}, func(p string) string {
		if p == root || isSubpath(root, p) {
			return root
		}
		return ""
	})
	defer s.stop()

	s.enqueue(gate)
	<-gateStarted

	// Exceed maxPendingRescans across sibling fanout dirs inside .git/objects.
	for i := range maxPendingRescans + 16 {
		s.enqueue(filepath.Join(objects, fmt.Sprintf("%02x", i)))
	}
	close(releaseGate)
	<-objectsDone
	s.stop()

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(scans, []string{gate, objects}) {
		t.Fatalf("sibling burst scans = %v, want [%s %s]", scans, gate, objects)
	}
}

func TestRescanSchedulerCollapsesUnrelatedDeepBurstToWatchedRoot(t *testing.T) {
	base := filepath.Clean(t.TempDir())
	gate := filepath.Join(base, "gate")
	root := filepath.Join(base, "repo")

	gateStarted := make(chan struct{})
	releaseGate := make(chan struct{})
	rootDone := make(chan struct{})

	var (
		mu    sync.Mutex
		scans []string
	)
	s := newRescanScheduler(context.Background(), func(path string) {
		mu.Lock()
		scans = append(scans, path)
		mu.Unlock()
		if path == gate {
			close(gateStarted)
			<-releaseGate
			return
		}
		if path == root {
			close(rootDone)
		}
	}, func(p string) string {
		if p == root || isSubpath(root, p) {
			return root
		}
		return ""
	})
	defer s.stop()

	s.enqueue(gate)
	<-gateStarted

	// Exceed maxPendingRescans across distinct nested subtrees whose immediate
	// parents are still distinct.
	for i := range maxPendingRescans + 16 {
		s.enqueue(filepath.Join(root, fmt.Sprintf("dir%03d", i), "sub", "leaf"))
	}
	close(releaseGate)
	<-rootDone
	s.stop()

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(scans, []string{gate, root}) {
		t.Fatalf("unrelated burst scans = %v, want [%s %s]", scans, gate, root)
	}
}

func TestRescanSchedulerStopIgnoresLaterEnqueues(t *testing.T) {
	root := filepath.Clean(t.TempDir())
	var called atomic.Int32
	s := newRescanScheduler(context.Background(), func(string) {
		called.Add(1)
	}, nil)
	s.stop()
	s.enqueue(root)
	if got := called.Load(); got != 0 {
		t.Fatalf("rescan ran after stop: %d", got)
	}
}

func TestAsyncEventDispatcherNonBlockingAndOverflowDegradesToRescan(t *testing.T) {
	root := filepath.Clean(t.TempDir())
	w := newManualScanWatcher(t, WithPath(root))

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	allHandled := make(chan struct{})

	var (
		mu         sync.Mutex
		handled    []string
		overflowed []string
	)

	d := newAsyncEventDispatcher(context.Background(), 2, func(ev WatchEvent) {
		mu.Lock()
		handled = append(handled, ev.Path)
		count := len(handled)
		mu.Unlock()
		if count == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		if count == 3 {
			close(allHandled)
		}
	}, func(ev WatchEvent) {
		mu.Lock()
		overflowed = append(overflowed, w.rescanDirForEvent(ev))
		mu.Unlock()
	})
	defer d.stop()

	fileA := filepath.Join(root, "a.go")
	fileB := filepath.Join(root, "b.go")
	fileC := filepath.Join(root, "c.go")
	overflowFile := filepath.Join(root, "nested", ".git", "objects", "ab", "1234")
	overflowDir := filepath.Join(root, "nested", "dir")

	// First event enters the worker and blocks inside handle.
	if !d.enqueue(WatchEvent{Path: fileA, Types: []EventType{EventMod}}) {
		t.Fatal("first enqueue unexpectedly rejected")
	}
	<-firstStarted

	// Fill the 2-slot buffer while worker is blocked.
	if !d.enqueue(WatchEvent{Path: fileB, Types: []EventType{EventMod}}) {
		t.Fatal("second enqueue unexpectedly rejected")
	}
	if !d.enqueue(WatchEvent{Path: fileC, Types: []EventType{EventMod}}) {
		t.Fatal("third enqueue unexpectedly rejected")
	}

	// Further events must not block; they degrade to overflow rescan targets.
	if d.enqueue(WatchEvent{Path: overflowFile, Types: []EventType{EventMod}}) {
		t.Fatal("overflow file event unexpectedly accepted")
	}
	if d.enqueue(WatchEvent{Path: overflowDir, Flags: []string{"IsDir"}, Types: []EventType{EventMod}}) {
		t.Fatal("overflow dir event unexpectedly accepted")
	}
	if d.enqueue(WatchEvent{Path: root, Types: []EventType{EventMod}}) {
		t.Fatal("overflow root event unexpectedly accepted")
	}

	close(releaseFirst)
	<-allHandled
	d.stop()

	// Post-stop enqueue must return false without panicking.
	if d.enqueue(WatchEvent{Path: fileA, Types: []EventType{EventMod}}) {
		t.Fatal("enqueue after stop unexpectedly accepted")
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(handled, []string{fileA, fileB, fileC}) {
		t.Fatalf("handled = %v, want [%s %s %s]", handled, fileA, fileB, fileC)
	}
	wantOverflow := []string{filepath.Dir(overflowFile), overflowDir, root}
	if !slices.Equal(overflowed, wantOverflow) {
		t.Fatalf("overflow rescan dirs = %v, want %v", overflowed, wantOverflow)
	}
}

func TestRescanSchedulerDoesNotLiftPathsOutsideWatchedRoots(t *testing.T) {
	base := filepath.Clean(t.TempDir())
	gate := filepath.Join(base, "gate")
	outside := filepath.Join(base, "outside")
	sentinel := filepath.Join(base, "sentinel")

	gateStarted := make(chan struct{})
	releaseGate := make(chan struct{})
	sentinelDone := make(chan struct{})

	var (
		mu    sync.Mutex
		scans []string
	)
	s := newRescanScheduler(context.Background(), func(path string) {
		mu.Lock()
		scans = append(scans, path)
		mu.Unlock()
		switch path {
		case gate:
			close(gateStarted)
			<-releaseGate
		case sentinel:
			close(sentinelDone)
		}
	}, func(string) string { return "" })
	defer s.stop()

	s.enqueue(gate)
	<-gateStarted

	// No watched root bounds these paths, so collapsing must not climb them
	// toward the filesystem root.
	enqueued := make(map[string]bool)
	for i := range maxPendingRescans + 16 {
		p := filepath.Join(outside, fmt.Sprintf("d%03d", i), "leaf")
		enqueued[p] = true
		s.enqueue(p)
	}
	s.enqueue(sentinel)
	close(releaseGate)
	<-sentinelDone
	s.stop()

	mu.Lock()
	defer mu.Unlock()
	for _, p := range scans {
		if p != gate && p != sentinel && !enqueued[p] {
			t.Fatalf("rescan climbed to %s, above every reported path; scans = %v", p, scans)
		}
	}
}

func TestAsyncEventDispatcherOverflowNeverDegradesRemovalOrRename(t *testing.T) {
	root := filepath.Clean(t.TempDir())
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	allHandled := make(chan struct{})

	var (
		mu         sync.Mutex
		handled    []string
		overflowed []string
	)
	d := newAsyncEventDispatcher(context.Background(), 1, func(ev WatchEvent) {
		mu.Lock()
		handled = append(handled, ev.Path)
		n := len(handled)
		mu.Unlock()
		switch n {
		case 1:
			close(firstStarted)
			<-releaseFirst
		case 4:
			close(allHandled)
		}
	}, func(ev WatchEvent) {
		mu.Lock()
		overflowed = append(overflowed, ev.Path)
		mu.Unlock()
	})
	defer d.stop()
	defer release() // runs before d.stop, so a failed assertion cannot hang

	busy := filepath.Join(root, "busy.go")
	filler := filepath.Join(root, "filler.go")
	removed := filepath.Join(root, "removed.go")
	renamed := filepath.Join(root, "renamed.go")

	d.enqueue(WatchEvent{Path: busy, Types: []EventType{EventMod}})
	<-firstStarted
	if !d.enqueue(WatchEvent{Path: filler, Types: []EventType{EventMod}}) {
		t.Fatal("filler enqueue unexpectedly rejected")
	}

	// The queue is full. A rescan only reports entries that still exist, so
	// it cannot recover a removal or the old side of a rename: those events
	// must wait for queue space instead of degrading to a rescan.
	accepted := make(chan bool, 2)
	go func() {
		accepted <- d.enqueue(WatchEvent{Path: removed, Types: []EventType{EventRemove}})
		accepted <- d.enqueue(WatchEvent{Path: renamed, Types: []EventType{EventRename}})
	}()
	select {
	case ok := <-accepted:
		t.Fatalf("removal enqueue returned %v while the queue was full; want it to wait for space", ok)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	for range 2 {
		if !<-accepted {
			t.Fatal("removal or rename event was not delivered")
		}
	}
	<-allHandled
	d.stop()

	mu.Lock()
	defer mu.Unlock()
	if want := []string{busy, filler, removed, renamed}; !slices.Equal(handled, want) {
		t.Fatalf("handled = %v, want %v", handled, want)
	}
	if len(overflowed) != 0 {
		t.Fatalf("removal or rename degraded to rescan: %v", overflowed)
	}
}
