package indexer

import (
	"sort"
	"sync"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// structuralReplaceGate marks the window in which an incremental re-index has
// files half replaced: from the restub that parks their incoming references
// (parked_references.go), through the eviction of their rows, to the AddBatch
// that re-adds them (indexFile, commitStructuralIncrementalBatch), or a whole
// delete-then-add rename batch. A structural batch on a SQLite store does all
// three in one transaction and its files stay whole; elsewhere the steps are
// separate store writes, so a reader inside the window can see a caller file
// with no rows, or a parked reference not yet recorded. References still parked after the window are
// in the parked-reference ledger. Windows never wait on
// readers; a reader that must not act on such a read observes
// StructuralReplaceState before and after it.
type structuralReplaceGate struct {
	mu       sync.Mutex
	seq      uint64
	inFlight int
	idle     chan struct{} // closed when inFlight returns to zero; nil while idle
	// Per file: the graph paths of the open windows (a window opened with no
	// paths covers every file), a channel closed and replaced at every begin
	// and end, and the last replaceEventRing begins and ends, one per seq.
	open         map[string]int
	openAll      int
	changed      chan struct{}
	events       [replaceEventRing]replaceEvent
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

// replaceEventRing bounds the begins and ends a reader can look back over.
// A reader whose read spans more of them is answered conservatively.
const replaceEventRing = 1024

type replaceEvent struct {
	paths []string
	all   bool
}

// begin opens a window over graphPaths (every file when none is given) and
// returns its idempotent end.
func (g *structuralReplaceGate) begin(graphPaths ...string) func() {
	paths := append([]string(nil), graphPaths...)
	g.mu.Lock()
	if g.inFlight == 0 {
		g.idle = make(chan struct{})
	}
	g.inFlight++
	if len(paths) == 0 {
		g.openAll++
	} else {
		if g.open == nil {
			g.open = make(map[string]int)
		}
		for _, path := range paths {
			g.open[path]++
		}
	}
	g.recordLocked(paths)
	g.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { g.end(paths) }) }
}

func (g *structuralReplaceGate) end(paths []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inFlight--
	if g.inFlight == 0 {
		close(g.idle)
		g.idle = nil
	}
	if len(paths) == 0 {
		g.openAll--
	} else {
		for _, path := range paths {
			if g.open[path]--; g.open[path] <= 0 {
				delete(g.open, path)
			}
		}
	}
	g.recordLocked(paths)
}

// recordLocked advances the sequence by one begin or end of a window over
// paths, and wakes the readers waiting on a window.
func (g *structuralReplaceGate) recordLocked(paths []string) {
	g.seq++
	g.events[(g.seq-1)%replaceEventRing] = replaceEvent{paths: paths, all: len(paths) == 0}
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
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

// StructuralReplaceOpenFor is StructuralReplaceState for the files a read
// depends on: the sequence, whether a window is open over any of graphPaths
// (a window over every file counts), and a channel closed at the next begin
// or end of any window, after which the reader asks again.
func (idx *Indexer) StructuralReplaceOpenFor(graphPaths []string) (uint64, bool, <-chan struct{}) {
	if idx == nil {
		return 0, false, nil
	}
	return idx.structuralReplace.openFor(graphPaths)
}

func (g *structuralReplaceGate) openFor(paths []string) (uint64, bool, <-chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	open := g.openAll > 0
	for _, path := range paths {
		if open {
			break
		}
		open = g.open[path] > 0
	}
	if !open {
		return g.seq, false, nil
	}
	if g.changed == nil {
		g.changed = make(chan struct{})
	}
	return g.seq, true, g.changed
}

// StructuralReplaceTouchedSince reports whether a window over any of
// graphPaths (or over every file) began or ended after seq, a sequence from
// StructuralReplaceOpenFor. When the record no longer reaches back to seq it
// answers true.
func (idx *Indexer) StructuralReplaceTouchedSince(seq uint64, graphPaths []string) bool {
	if idx == nil {
		return false
	}
	return idx.structuralReplace.touchedSince(seq, graphPaths)
}

func (g *structuralReplaceGate) touchedSince(seq uint64, paths []string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.seq == seq {
		return false
	}
	if seq > g.seq || g.seq-seq > replaceEventRing {
		return true
	}
	want := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		want[path] = struct{}{}
	}
	for at := seq + 1; at <= g.seq; at++ {
		event := g.events[(at-1)%replaceEventRing]
		if event.all {
			return true
		}
		for _, path := range event.paths {
			if _, hit := want[path]; hit {
				return true
			}
		}
	}
	return false
}

// outgoingEndpointFiles is the files of the nodes that edges out of a
// replaced file point at. The eviction deletes those edges with their source
// nodes, so inside the window a reader of an endpoint (a callee of the
// replaced file) sees its callers change: the window covers the endpoint's
// file too. nodesByID resolves endpoint ids whose file the id does not spell.
func outgoingEndpointFiles(out map[string][]*graph.Edge, nodesByID map[string]*graph.Node) []string {
	seen := make(map[string]struct{})
	var files []string
	for _, edges := range out {
		for _, edge := range edges {
			if edge == nil {
				continue
			}
			file := graph.IDFile(edge.To)
			if node := nodesByID[edge.To]; node != nil && node.FilePath != "" {
				file = node.FilePath
			}
			if file == "" {
				continue
			}
			if _, dup := seen[file]; !dup {
				seen[file] = struct{}{}
				files = append(files, file)
			}
		}
	}
	return files
}

// outgoingEndpointFilesOf loads the outgoing edges of the nodes in graphPaths
// and returns their endpoint files, for window sites that hold no prior view.
// site names the caller in ReplaceWindowFileLookupTotal.
func outgoingEndpointFilesOf(g graph.Store, site string, graphPaths []string) []string {
	var ids []string
	for _, path := range graphPaths {
		for _, node := range g.GetFileNodes(path) {
			if node != nil && node.ID != "" {
				ids = append(ids, node.ID)
			}
		}
	}
	return outgoingEndpointFilesOfIDs(g, site, ids)
}

// outgoingEndpointFilesOfIDs is outgoingEndpointFilesOf for node ids a window
// site already holds.
func outgoingEndpointFilesOfIDs(g graph.Store, site string, ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	viewmetrics.Count(viewmetrics.ReplaceWindowFileLookupTotal, site)
	return outgoingEndpointFiles(g.GetOutEdgesByNodeIDs(ids), nil)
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
// the re-add, or before the transaction that does both; "repository" runs it
// after a whole-repository eviction, and "structuralBatchAdded" after the batch
// re-add and before resolution. Tests use it to hold a re-index at that point.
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
