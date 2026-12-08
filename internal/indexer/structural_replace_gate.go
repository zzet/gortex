package indexer

import (
	"sync"
	"sync/atomic"
)

// structuralReplaceGate marks the window in which a re-index has evicted rows
// and not yet re-added them: one file (indexFile,
// commitStructuralIncrementalBatch), a delete-then-add rename in one batch,
// or a whole repository (the shadow drain, MultiIndexer.indexRepoRaw). The
// eviction and the re-add are separate store writes, so a reader in between
// sees those files with no nodes and no edges: a caller file in that state
// contributes no references. References that are re-added but not yet
// re-resolved sit on unresolved placeholders instead, which readers can see. Windows never wait on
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
	return idx.structuralReplace.state()
}

// StructuralReplaceState is the same state for whole-repository re-indexes
// run through the MultiIndexer, which rebuild on an Indexer that is not
// installed until they finish.
func (mi *MultiIndexer) StructuralReplaceState() (uint64, <-chan struct{}) {
	if mi == nil {
		return 0, nil
	}
	return mi.structuralReplace.state()
}

func (g *structuralReplaceGate) state() (uint64, <-chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.seq, g.idle
}

var structuralReplaceHook atomic.Pointer[func(writer string, graphPaths []string)]

// SetStructuralReplaceHookForTest installs a hook that runs at fixed points of
// a re-index and returns a function that restores the previous hook. Writers
// "indexFile" and "structuralBatch" run it after a file eviction and before
// the re-add, "repository" after a whole-repository eviction, and
// "structuralBatchAdded" after the batch re-add and before resolution. Tests
// use it to hold a re-index at that point.
func SetStructuralReplaceHookForTest(hook func(writer string, graphPaths []string)) (restore func()) {
	previous := structuralReplaceHook.Swap(&hook)
	return func() { structuralReplaceHook.Store(previous) }
}

func inStructuralReplaceWindow(writer string, graphPaths []string) {
	if hook := structuralReplaceHook.Load(); hook != nil {
		(*hook)(writer, graphPaths)
	}
}
