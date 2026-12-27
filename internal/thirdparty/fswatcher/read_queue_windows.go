//go:build windows

package fswatcher

import (
	"slices"
	"sync"
	"unsafe"
)

const (
	// maxQueuedReadBytes bounds the completed reads that wait for filtering.
	// It holds at least one read of the largest configurable buffer.
	maxQueuedReadBytes = 4 * MaxReadBufferSize

	// queuedReadOverhead is charged for every queued read on top of its data,
	// so that reads without data count toward the bound too.
	queuedReadOverhead = 64
)

// completedRead is one finished ReadDirectoryChangesW call. Empty data means
// that Windows lost changes and could not say which.
type completedRead struct {
	wp   *watchedPath
	data []byte
}

// readQueue passes completed reads, in order, from the completion loop to the
// goroutine that filters them. push never blocks: filtering can be slower than
// the changes arrive, and Windows loses changes while no read is outstanding.
//
// When the queue is full, new reads are discarded and their watches recorded in
// lost. Discarding goes on until the queue has drained, and only then does next
// report one loss per watch. The recovery scan a loss triggers therefore starts
// after every discarded change, and a long burst causes one scan per drained
// queue, not one per discarded read.
type readQueue struct {
	limit int

	mu     sync.Mutex
	reads  []completedRead
	bytes  int
	lost   []*watchedPath
	closed bool

	notify chan struct{}
}

func newReadQueue(limit int) *readQueue {
	return &readQueue{limit: limit, notify: make(chan struct{}, 1)}
}

// push queues a completed read. The queue owns read.data afterwards.
func (q *readQueue) push(read completedRead) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	cost := len(read.data) + queuedReadOverhead
	if len(q.lost) > 0 || q.bytes+cost > q.limit {
		if !slices.Contains(q.lost, read.wp) {
			q.lost = append(q.lost, read.wp)
		}
	} else {
		q.reads = append(q.reads, read)
		q.bytes += cost
	}
	q.signal()
}

// next waits for the next read. It returns false once the queue is closed.
func (q *readQueue) next() (completedRead, bool) {
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return completedRead{}, false
		}
		if len(q.reads) > 0 {
			read := q.reads[0]
			q.reads[0] = completedRead{}
			q.reads = q.reads[1:]
			q.bytes -= len(read.data) + queuedReadOverhead
			q.mu.Unlock()
			return read, true
		}
		if len(q.lost) > 0 {
			wp := q.lost[0]
			q.lost = slices.Delete(q.lost, 0, 1)
			q.mu.Unlock()
			return completedRead{wp: wp}, true
		}
		q.mu.Unlock()
		<-q.notify
	}
}

// forget discards what is queued for a watch that is being removed.
func (q *readQueue) forget(wp *watchedPath) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reads = slices.DeleteFunc(q.reads, func(read completedRead) bool {
		if read.wp != wp {
			return false
		}
		q.bytes -= len(read.data) + queuedReadOverhead
		return true
	})
	q.lost = slices.DeleteFunc(q.lost, func(lost *watchedPath) bool { return lost == wp })
}

// close discards the queued reads and makes next return false.
func (q *readQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.reads, q.lost, q.bytes = nil, nil, 0
	q.signal()
}

func (q *readQueue) signal() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// copyAligned copies a read out of its watch's buffer. FILE_NOTIFY_INFORMATION
// records must stay 4-byte aligned, which a plain byte slice does not guarantee.
func copyAligned(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	words := make([]uint64, (len(data)+7)/8)
	out := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), len(data))
	copy(out, data)
	return out
}
