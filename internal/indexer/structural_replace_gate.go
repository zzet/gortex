package indexer

import (
	"sort"
	"sync"
	"sync/atomic"
)

// structuralReplaceGate marks the window in which an incremental re-index has
// files half replaced: from the restub that parks their incoming references
// (parked_references.go), through the eviction of their rows, to the AddBatch
// that re-adds them (indexFile, commitStructuralIncrementalBatch), or a whole
// delete-then-add rename batch. The steps are separate store writes, so a
// reader inside the window can see a caller file with no rows, or a parked
// reference not yet recorded. References still parked after the window are
// in the parked-reference ledger. Windows never wait on
// readers; a reader that must not act on such a read observes
// StructuralReplaceState before and after it.
type structuralReplaceGate struct {
	mu           sync.Mutex
	seq          uint64
	inFlight     int
	idle         chan struct{} // closed when inFlight returns to zero; nil while idle
	fileInFlight map[string]int
	fileSeq      map[string]uint64
}

// FileReplaceEpoch reports a single graph path's incremental replacement state.
// Readers sample it before and after reading nodes/metadata to detect an
// in-flight or intervening replacement of that specific file without failing
// unchanged files in the same repository.
type FileReplaceEpoch struct {
	Seq      uint64
	InFlight bool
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
// window is open, a channel that is closed once none is. A nil channel means
// no window is open. The sequence
// changes at every begin and end, so a reader that saw a nil channel and later
// sees the same sequence read nothing inside a window in between.
func (idx *Indexer) StructuralReplaceState() (uint64, <-chan struct{}) {
	if idx == nil {
		return 0, nil
	}
	return idx.structuralReplace.state()
}

func (g *structuralReplaceGate) state() (uint64, <-chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.seq, g.idle
}

// beginFiles opens a per-file replacement window for each unique non-empty
// graph path and returns an idempotent cleanup that closes it.
func (g *structuralReplaceGate) beginFiles(paths []string) func() {
	if len(paths) == 0 {
		return func() {}
	}
	unique := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		unique = append(unique, p)
	}
	if len(unique) == 0 {
		return func() {}
	}
	g.mu.Lock()
	if g.fileInFlight == nil {
		g.fileInFlight = make(map[string]int, len(unique))
		g.fileSeq = make(map[string]uint64, len(unique))
	}
	for _, p := range unique {
		g.fileInFlight[p]++
		g.fileSeq[p]++
	}
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			for _, p := range unique {
				g.fileSeq[p]++
				if g.fileInFlight[p]--; g.fileInFlight[p] <= 0 {
					delete(g.fileInFlight, p)
				}
			}
		})
	}
}

func (g *structuralReplaceGate) fileEpoch(graphPath string) FileReplaceEpoch {
	if graphPath == "" {
		return FileReplaceEpoch{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return FileReplaceEpoch{
		Seq:      g.fileSeq[graphPath],
		InFlight: g.fileInFlight[graphPath] > 0,
	}
}

// FileReplaceEpoch returns the per-file incremental replacement epoch for
// graphPath. A nil indexer returns the zero epoch.
func (idx *Indexer) FileReplaceEpoch(graphPath string) FileReplaceEpoch {
	if idx == nil {
		return FileReplaceEpoch{}
	}
	return idx.structuralReplace.fileEpoch(graphPath)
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

// repositoryReindexGate marks whole-repository re-indexes: from the eviction
// of a repository's rows until its rebuild has re-added and resolved them,
// any of its files may be missing. It names the repositories in flight.
type repositoryReindexGate struct {
	mu    sync.Mutex
	seq   uint64
	repos map[string]int
}

func (g *repositoryReindexGate) begin(repo string) func() {
	g.mu.Lock()
	g.seq++
	if g.repos == nil {
		g.repos = make(map[string]int)
	}
	g.repos[repo]++
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.seq++
			if g.repos[repo]--; g.repos[repo] <= 0 {
				delete(g.repos, repo)
			}
		})
	}
}

func (g *repositoryReindexGate) state() (uint64, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	repos := make([]string, 0, len(g.repos))
	for repo := range g.repos {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	return g.seq, repos
}

// RepositoryReindexState returns the indexer's whole-repository re-index
// sequence and the repositories it is rebuilding now (the shadow drain).
func (idx *Indexer) RepositoryReindexState() (uint64, []string) {
	if idx == nil {
		return 0, nil
	}
	return idx.repositoryReindex.state()
}

// RepositoryReindexState is the same state for MultiIndexer.indexRepoRaw,
// which rebuilds on an Indexer that is not installed until it finishes.
func (mi *MultiIndexer) RepositoryReindexState() (uint64, []string) {
	if mi == nil {
		return 0, nil
	}
	return mi.repositoryReindex.state()
}
