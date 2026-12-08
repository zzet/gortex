package indexer

import (
	"sync"
	"sync/atomic"
)

// structuralReplaceGate marks the window in which a file re-index has evicted
// the file's rows and not yet re-added them. The eviction and the AddBatch
// are separate store transactions (indexFile, commitStructuralIncrementalBatch),
// so a reader in between sees the file with no nodes and no edges: a caller
// file in that state contributes no references. Windows never wait on
// readers; a reader that must not act on such a read observes
// StructuralReplaceState before and after it.
type structuralReplaceGate struct {
	mu       sync.Mutex
	seq      uint64
	inFlight int
	idle     chan struct{} // closed when inFlight returns to zero; nil while idle
}

// begin opens a window and returns its idempotent end.
func (g *structuralReplaceGate) begin() func() {
	g.mu.Lock()
	g.seq++
	if g.inFlight == 0 {
		g.idle = make(chan struct{})
	}
	g.inFlight++
	g.mu.Unlock()
	var once sync.Once
	return func() { once.Do(g.end) }
}

func (g *structuralReplaceGate) end() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seq++
	g.inFlight--
	if g.inFlight == 0 {
		close(g.idle)
		g.idle = nil
	}
}

// StructuralReplaceState returns the indexer's replace sequence and, while a
// file is between its eviction and its re-add, a channel that is closed once
// no file is. A nil channel means no replacement is in flight. The sequence
// changes at every begin and end, so a reader that saw a nil channel and later
// sees the same sequence read nothing inside a window in between.
func (idx *Indexer) StructuralReplaceState() (uint64, <-chan struct{}) {
	if idx == nil {
		return 0, nil
	}
	g := &idx.structuralReplace
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.seq, g.idle
}

var structuralReplaceHook atomic.Pointer[func(writer string, graphPaths []string)]

// SetStructuralReplaceHookForTest installs a hook that runs inside every
// replacement window, after the eviction and before the re-add, and returns a
// function that restores the previous hook. Tests use it to hold a window open.
func SetStructuralReplaceHookForTest(hook func(writer string, graphPaths []string)) (restore func()) {
	previous := structuralReplaceHook.Swap(&hook)
	return func() { structuralReplaceHook.Store(previous) }
}

func inStructuralReplaceWindow(writer string, graphPaths []string) {
	if hook := structuralReplaceHook.Load(); hook != nil {
		(*hook)(writer, graphPaths)
	}
}
