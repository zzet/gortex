//go:build windows

package fswatcher

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"
)

const queueTestTimeout = 20 * time.Second

// blockingFilter holds the first path it is asked about until release.
type blockingFilter struct {
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
}

func newBlockingFilter() *blockingFilter {
	return &blockingFilter{entered: make(chan struct{}), gate: make(chan struct{})}
}

func (f *blockingFilter) ShouldInclude(string) bool {
	f.once.Do(func() {
		close(f.entered)
		<-f.gate
	})
	return true
}

// startWatcher runs a watcher on the given options until the test ends. The
// returned function cancels it and waits for Watch to return.
func startWatcher(t *testing.T, options ...WatcherOpt) (*watcher, func()) {
	t.Helper()
	ready := make(chan struct{})
	backend, err := New(append(options, WithCooldown(0), WithReadyChannel(ready))...)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- backend.Watch(ctx) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("watcher stopped at startup: %v", err)
	case <-time.After(queueTestTimeout):
		t.Fatal("watcher did not start")
	}
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(queueTestTimeout):
			t.Error("watcher did not stop")
		}
	})
	t.Cleanup(stop)
	return backend.(*watcher), stop
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(queueTestTimeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitEntered(t *testing.T, filter *blockingFilter) {
	t.Helper()
	select {
	case <-filter.entered:
	case <-time.After(queueTestTimeout):
		t.Fatal("the filter was never called")
	}
}

// queueHolds reports whether a queued read names the file.
func queueHolds(w *watcher, name string) bool {
	var want []byte
	for _, unit := range utf16.Encode([]rune(name)) {
		want = binary.LittleEndian.AppendUint16(want, unit)
	}
	w.streamMu.Lock()
	queue := w.streams["queue"].(*readQueue)
	w.streamMu.Unlock()
	queue.mu.Lock()
	defer queue.mu.Unlock()
	return slices.ContainsFunc(queue.reads, func(read completedRead) bool {
		return bytes.Contains(read.data, want)
	})
}

// While a filter is busy, the watcher must keep reading. Windows keeps only one
// buffer of changes between two reads, and these files fill several.
func TestWindowsReadsContinueWhileFilterIsBusy(t *testing.T) {
	root := t.TempDir()
	filter := newBlockingFilter()
	release := sync.OnceFunc(func() { close(filter.gate) })
	w, _ := startWatcher(t, WithPath(root, WithPathFilter(filter)))
	t.Cleanup(release) // runs before the watcher is stopped

	writeScanFile(t, filepath.Join(root, "first.go"))
	waitEntered(t, filter)

	// A batch stays below the read buffer, so nothing is lost as long as the
	// watcher reads it before the next one starts.
	const batches, perBatch = 10, 50
	want := make(map[string]bool, batches*perBatch)
	for batch := range batches {
		name := ""
		for i := range perBatch {
			name = fmt.Sprintf("%s-%02d-%02d.go", strings.Repeat("n", 100), batch, i)
			want[name] = true
			writeScanFile(t, filepath.Join(root, name))
		}
		waitFor(t, "the read after a batch", func() bool { return queueHolds(w, name) })
	}
	removed := fmt.Sprintf("%s-%02d-%02d.go", strings.Repeat("n", 100), 0, 0)
	if err := os.Remove(filepath.Join(root, removed)); err != nil {
		t.Fatal(err)
	}
	release()

	sawRemove := false
	timeout := time.After(queueTestTimeout)
	for len(want) > 0 || !sawRemove {
		select {
		case event := <-w.Events():
			if slices.Contains(event.Types, EventOverflow) {
				t.Fatal("changes were lost while the filter was busy")
			}
			name := filepath.Base(event.Path)
			delete(want, name)
			if name == removed && slices.Contains(event.Types, EventRemove) {
				sawRemove = true
			}
		case <-timeout:
			t.Fatalf("%d files had no event, removal seen: %v", len(want), sawRemove)
		}
	}
}

// Changes that wait for the filter belong to a watch that may be dropped in the
// meantime. They must not be delivered afterwards.
func TestWindowsDropPathDiscardsQueuedReads(t *testing.T) {
	kept, dropped := t.TempDir(), t.TempDir()
	filter := newBlockingFilter()
	release := sync.OnceFunc(func() { close(filter.gate) })
	w, _ := startWatcher(t, WithPath(kept, WithPathFilter(filter)), WithPath(dropped))
	t.Cleanup(release)

	writeScanFile(t, filepath.Join(kept, "first.go"))
	waitEntered(t, filter)
	writeScanFile(t, filepath.Join(dropped, "stale.go"))
	waitFor(t, "the read of the dropped path", func() bool { return queueHolds(w, "stale.go") })
	if err := w.DropPath(dropped); err != nil {
		t.Fatal(err)
	}
	writeScanFile(t, filepath.Join(kept, "last.go"))
	release()

	timeout := time.After(queueTestTimeout)
	for {
		select {
		case event := <-w.Events():
			switch filepath.Base(event.Path) {
			case "stale.go":
				t.Fatal("a dropped path still delivered an event")
			case "last.go":
				return
			}
		case <-timeout:
			t.Fatal("no event for the kept path")
		}
	}
}

func TestWindowsStopDoesNotFilterQueuedReads(t *testing.T) {
	root := t.TempDir()
	filter := newBlockingFilter()
	w, stop := startWatcher(t, WithPath(root, WithPathFilter(filter)))

	writeScanFile(t, filepath.Join(root, "first.go"))
	waitEntered(t, filter)
	writeScanFile(t, filepath.Join(root, "queued.go"))
	waitFor(t, "the second read", func() bool { return queueHolds(w, "queued.go") })

	ctx := w.scanCtx
	go func() {
		<-ctx.Done()
		close(filter.gate)
	}()
	stop()
	for event := range w.Events() {
		if filepath.Base(event.Path) == "queued.go" {
			t.Fatal("a queued read was filtered after the watcher was stopped")
		}
	}
}

func TestReadQueueReportsOneLossAfterTheQueueDrained(t *testing.T) {
	a, b := &watchedPath{path: "a"}, &watchedPath{path: "b"}
	read := func(wp *watchedPath, id byte) completedRead {
		return completedRead{wp: wp, data: []byte{id}}
	}
	q := newReadQueue(2 * (queuedReadOverhead + 1))
	q.push(read(a, 1))
	q.push(read(a, 2))
	q.push(read(a, 3)) // full: lost
	q.push(read(b, 4))
	q.push(read(a, 5))

	next := func() string {
		t.Helper()
		got, ok := q.next()
		if !ok {
			t.Fatal("queue closed early")
		}
		return fmt.Sprintf("%s%v", got.wp.path, got.data)
	}
	got := []string{next()}
	// There is room again, but the queue has not drained yet. The pending loss
	// covers this read too.
	q.push(read(a, 6))
	got = append(got, next(), next(), next())
	q.push(read(a, 7))
	got = append(got, next())
	if want := []string{"a[1]", "a[2]", "a[]", "b[]", "a[7]"}; !slices.Equal(got, want) {
		t.Fatalf("reads = %v, want %v", got, want)
	}
	if q.bytes != 0 {
		t.Fatalf("an empty queue still accounts for %d bytes", q.bytes)
	}
}

func TestReadQueueForgetFreesTheSpaceOfAWatch(t *testing.T) {
	a, b := &watchedPath{path: "a"}, &watchedPath{path: "b"}
	q := newReadQueue(2 * queuedReadOverhead)
	q.push(completedRead{wp: a})
	q.push(completedRead{wp: b})
	q.push(completedRead{wp: a}) // full: lost
	q.forget(a)
	if len(q.reads) != 1 || q.reads[0].wp != b || len(q.lost) != 0 || q.bytes != queuedReadOverhead {
		t.Fatalf("after forget: reads = %v, lost = %v, bytes = %d", q.reads, q.lost, q.bytes)
	}
}

func TestReadQueueCloseWakesAWaitingReader(t *testing.T) {
	q := newReadQueue(maxQueuedReadBytes)
	done := make(chan bool, 1)
	go func() {
		_, ok := q.next()
		done <- ok
	}()
	q.close()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("next returned a read from a closed queue")
		}
	case <-time.After(queueTestTimeout):
		t.Fatal("next did not return after close")
	}
	q.push(completedRead{wp: &watchedPath{}})
	if len(q.reads) != 0 {
		t.Fatal("a closed queue accepted a read")
	}
}
