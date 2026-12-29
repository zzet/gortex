package indexer

import (
	"path"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"weak"

	"github.com/zzet/gortex/internal/graph"
)

// A re-index that changes a symbol, renames a JS binding, or replaces a Go
// module provider first parks the references bound to the old rows on an
// unresolved placeholder: `unresolved::Name`, `unresolved::*.name`, a JS
// local binding, or `unresolved::extern::<module>::Name`. The incoming
// resolution binds them again later, in the same batch or, for a watcher
// batch, in a deferred catch-up. Until then the symbol has no resolved
// incoming edge from those callers, and a reader cannot tell from the
// placeholder alone which symbol the reference was bound to.
//
// The ledger records, per store and per previous target ID, each reference a
// restub parked. It is read lazily: an entry counts only while the graph still
// holds that edge on that placeholder, and an entry the graph has moved past
// (rebound, re-stubbed again, or removed) is dropped when read. So it needs no
// clearing at batch end, and an aborted batch cannot leave a stale entry that
// blocks anything.
//
// The ledger is in memory. A restub also records the previous target on the
// edge (graph.StashRestubProvenance, or graph.RecordParkedPrevTo for a JS/TS
// exact call), which survives a restart until resolution processes the edge;
// PersistedParkedReferences reads that.

// ParkedReference is one reference a re-index parked on an unresolved
// placeholder that still waits there.
type ParkedReference struct {
	FromID      string
	Kind        graph.EdgeKind
	FilePath    string
	Line        int
	Placeholder string
}

// parkedEntry is a recorded reference and the ledger sequence it was recorded
// at. A pruning pass removes only entries it checked, by sequence, so an entry
// recorded again while the pass ran outside the lock survives it.
type parkedEntry struct {
	ref ParkedReference
	seq uint64
}

type rebindLedger struct {
	mu         sync.Mutex
	byTarget   map[string][]parkedEntry
	seq        uint64
	size       int
	compactAt  int // 0 means parkedLedgerCompactAt
	compacting bool
}

// parkedLedgerCompactAt bounds a ledger whose entries are never read: past it,
// a background pass drops every entry the graph has moved past, and the next
// pass waits until the ledger has doubled.
const parkedLedgerCompactAt = 1 << 16

// parkedLedgers maps a store to its ledger. A store is keyed weakly, so a
// ledger lives as long as its store and no longer.
var parkedLedgers sync.Map // weak.Pointer[byte] -> *rebindLedger

func ledgerKey(g graph.Store) (weak.Pointer[byte], *byte, bool) {
	if g == nil {
		return weak.Pointer[byte]{}, nil, false
	}
	v := reflect.ValueOf(g)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return weak.Pointer[byte]{}, nil, false
	}
	p := (*byte)(v.UnsafePointer())
	return weak.Make(p), p, true
}

func ledgerFor(g graph.Store, create bool) *rebindLedger {
	key, p, ok := ledgerKey(g)
	if !ok {
		return nil
	}
	if v, ok := parkedLedgers.Load(key); ok {
		return v.(*rebindLedger)
	}
	if !create {
		return nil
	}
	v, loaded := parkedLedgers.LoadOrStore(key, &rebindLedger{byTarget: make(map[string][]parkedEntry)})
	if !loaded {
		runtime.AddCleanup(p, func(key weak.Pointer[byte]) { parkedLedgers.Delete(key) }, key)
	}
	return v.(*rebindLedger)
}

// recordParkedReferences records the entries of an applied reindex batch that
// moved a bound edge onto an unresolved placeholder. Call it after the batch
// is written, inside a structural-replace window, so a reader that saw no
// window either sees the entry or a graph without the parked edge.
func recordParkedReferences(g graph.Store, batch []graph.EdgeReindex) {
	var ledger *rebindLedger
	for _, r := range batch {
		e := r.Edge
		if e == nil || r.OldTo == "" || graph.IsUnresolvedTarget(r.OldTo) || !graph.IsUnresolvedTarget(e.To) {
			continue
		}
		if ledger == nil {
			if ledger = ledgerFor(g, true); ledger == nil {
				return
			}
			ledger.mu.Lock()
		}
		ledger.seq++
		ledger.byTarget[r.OldTo] = append(ledger.byTarget[r.OldTo], parkedEntry{
			ref: ParkedReference{FromID: e.From, Kind: e.Kind, FilePath: e.FilePath, Line: e.Line, Placeholder: e.To},
			seq: ledger.seq,
		})
		ledger.size++
	}
	if ledger == nil {
		return
	}
	var snapshot map[string][]parkedEntry
	if !ledger.compacting && ledger.size > max(ledger.compactAt, parkedLedgerCompactAt) {
		ledger.compacting = true
		snapshot = make(map[string][]parkedEntry, len(ledger.byTarget))
		for target, entries := range ledger.byTarget {
			snapshot[target] = append([]parkedEntry(nil), entries...)
		}
	}
	ledger.mu.Unlock()
	if snapshot != nil {
		// The edge reads run off the lock and off the writer that recorded.
		go ledger.compact(g, snapshot)
	}
}

func (ledger *rebindLedger) compact(g graph.Reader, snapshot map[string][]parkedEntry) {
	gone := make(map[string]map[uint64]bool, len(snapshot))
	for target, entries := range snapshot {
		if dead := movedPast(g, entries); len(dead) > 0 {
			gone[target] = dead
		}
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	ledger.compacting = false
	ledger.prune(gone)
	ledger.compactAt = 2 * ledger.size
}

// prune removes the entries gone names, by sequence. Caller holds mu.
func (ledger *rebindLedger) prune(gone map[string]map[uint64]bool) {
	for target, dead := range gone {
		entries := ledger.byTarget[target]
		var kept []parkedEntry
		for _, entry := range entries {
			if !dead[entry.seq] {
				kept = append(kept, entry)
			}
		}
		ledger.size -= len(entries) - len(kept)
		if len(kept) == 0 {
			delete(ledger.byTarget, target)
		} else {
			ledger.byTarget[target] = kept
		}
	}
}

// ParkedReferences returns the references a re-index parked off target that
// still wait on their placeholder in g, and forgets the rest.
func ParkedReferences(g graph.Store, target string) []ParkedReference {
	ledger := ledgerFor(g, false)
	if ledger == nil {
		return nil
	}
	ledger.mu.Lock()
	entries := append([]parkedEntry(nil), ledger.byTarget[target]...)
	ledger.mu.Unlock()
	if len(entries) == 0 {
		return nil
	}
	dead := movedPast(g, entries)
	if len(dead) > 0 {
		ledger.mu.Lock()
		ledger.prune(map[string]map[uint64]bool{target: dead})
		ledger.mu.Unlock()
	}
	var out []ParkedReference
	seen := make(map[ParkedReference]bool, len(entries))
	for _, entry := range entries {
		if !dead[entry.seq] && !seen[entry.ref] {
			seen[entry.ref] = true
			out = append(out, entry.ref)
		}
	}
	return out
}

// movedPast returns the sequences of the entries whose edge g no longer holds
// on the placeholder. The line is not compared: a caller re-indexed while its
// reference waits can move the call without rebinding it.
func movedPast(g graph.Reader, entries []parkedEntry) map[uint64]bool {
	dead := make(map[uint64]bool)
	byFrom := make(map[string][]*graph.Edge)
	for _, entry := range entries {
		ref := entry.ref
		out, ok := byFrom[ref.FromID]
		if !ok {
			out = g.GetOutEdges(ref.FromID)
			byFrom[ref.FromID] = out
		}
		parked := false
		for _, e := range out {
			if e != nil && e.To == ref.Placeholder && e.Kind == ref.Kind {
				parked = true
				break
			}
		}
		if !parked {
			dead[entry.seq] = true
		}
	}
	return dead
}

// PersistedParkedReferences returns the references a restub parked off
// target that resolution has not processed yet, read from the previous target
// the parked edge records (graph.RestubPrevTo). Unlike the ledger it survives
// a restart. It reads target's own placeholders: its unresolved-name forms
// and, for a Go function or type with a known module path, its Go module
// placeholder. A JS/TS reference parks on its caller's spelling instead, so
// for a JS/TS target it also reads the references that bind through target's
// module, on a store that indexes them.
func PersistedParkedReferences(g graph.Store, target *graph.Node, goModule string) []ParkedReference {
	return PersistedParkedReferencesOf(g, []*graph.Node{target}, func(string) string { return goModule })
}

// PersistedParkedReferencesOf is PersistedParkedReferences for several
// targets. It reads each placeholder once: every method of one name in a
// repository shares the same ones.
func PersistedParkedReferencesOf(g graph.Store, targets []*graph.Node, goModule func(repoPrefix string) string) []ParkedReference {
	if g == nil {
		return nil
	}
	var ids []string
	wanted := make(map[string]bool, len(targets))
	placeholders := make(map[string]bool)
	modules := make(map[string]string)
	for _, target := range targets {
		if target == nil {
			continue
		}
		wanted[target.ID] = true
		candidates := graph.UnresolvedNameCandidateIDs(target)
		module, known := modules[target.RepoPrefix]
		if !known {
			module = goModule(target.RepoPrefix)
			modules[target.RepoPrefix] = module
		}
		if spec := goModuleSpec(target, module); spec != "" {
			candidates = append(candidates, graph.UnresolvedMarker+"extern::"+spec)
		}
		for _, id := range candidates {
			if !placeholders[id] {
				placeholders[id] = true
				ids = append(ids, id)
			}
		}
	}
	var out []ParkedReference
	seen := make(map[ParkedReference]bool)
	add := func(e *graph.Edge, placeholder string) {
		if e == nil || !wanted[graph.RestubPrevTo(e)] {
			return
		}
		ref := ParkedReference{FromID: e.From, Kind: e.Kind, FilePath: e.FilePath, Line: e.Line, Placeholder: placeholder}
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	if len(ids) > 0 {
		for placeholder, incoming := range g.GetInEdgesByNodeIDs(ids) {
			for _, e := range incoming {
				add(e, placeholder)
			}
		}
	}
	for _, target := range targets {
		for _, e := range jsModuleUnresolvedBindings(g, target) {
			add(e, e.To)
		}
	}
	return out
}

// jsModuleUnresolvedBindings returns the unresolved edges that bind through
// the JS/TS module holding target, or through a module that forwards it, as
// the store's reverse module index keys them (graph.JSBindingModuleMeta). It
// returns nil for a store without that index: reading it there would
// enumerate the call graph, and such a store does not outlive the process
// that holds its ledger.
func jsModuleUnresolvedBindings(g graph.Store, target *graph.Node) []*graph.Edge {
	indexed, ok := g.(interface{ JSModuleDependents(string) []*graph.Edge })
	if !ok || target == nil || !closureJSTSPath(target.FilePath) {
		return nil
	}
	var queue []string
	visited := make(map[string]bool)
	addFile := func(file string) {
		if !closureJSTSPath(file) {
			return
		}
		stems := []string{graph.JSModuleStem(file)}
		if path.Base(stems[0]) == "index" {
			stems = append(stems, path.Dir(stems[0]))
		}
		for _, stem := range stems {
			if !visited[stem] {
				visited[stem] = true
				queue = append(queue, stem)
			}
		}
	}
	addFile(target.FilePath)
	var out []*graph.Edge
	for len(queue) > 0 {
		stem := queue[0]
		queue = queue[1:]
		for _, e := range indexed.JSModuleDependents(stem) {
			if e == nil {
				continue
			}
			if e.Kind == graph.EdgeReExports || e.Meta[graph.JSForwardsImportMeta] == true {
				addFile(e.FilePath)
			}
			if graph.IsUnresolvedTarget(e.To) {
				out = append(out, e)
			}
		}
	}
	return out
}

// goModuleSpec is the go_import spec a cross-repository call to n carries, as
// the Go module restub parks it.
func goModuleSpec(n *graph.Node, module string) string {
	if module == "" || n.Language != "go" || n.Name == "" ||
		(n.Kind != graph.KindFunction && n.Kind != graph.KindType && n.Kind != graph.KindInterface) {
		return ""
	}
	dir := path.Dir(n.FilePath)
	if dir != n.RepoPrefix && !strings.HasPrefix(dir, n.RepoPrefix+"/") {
		return ""
	}
	return module + strings.TrimPrefix(dir, n.RepoPrefix) + "::" + n.Name
}

// ForgetParkedReferencesForTest drops g's ledger, as a restart does.
func ForgetParkedReferencesForTest(g graph.Store) {
	if key, _, ok := ledgerKey(g); ok {
		parkedLedgers.Delete(key)
	}
}

// GoModulePath returns the Go module path of a tracked repository, or "".
func (mi *MultiIndexer) GoModulePath(repoPrefix string) string {
	if mi == nil {
		return ""
	}
	return mi.trackedGoModules()[repoPrefix]
}

// parkingReindexFiles is the graph paths a restub batch changes: each edge's
// recording file and the files of the endpoints it moves between. With none
// known the window covers every file.
func parkingReindexFiles(batch []graph.EdgeReindex) []string {
	seen := make(map[string]struct{}, 2*len(batch))
	var files []string
	add := func(path string) {
		if path == "" {
			return
		}
		if _, dup := seen[path]; !dup {
			seen[path] = struct{}{}
			files = append(files, path)
		}
	}
	for _, change := range batch {
		if change.Edge == nil {
			return nil
		}
		add(change.Edge.FilePath)
		add(graph.IDFile(change.Edge.From))
		add(graph.IDFile(change.Edge.To))
		add(graph.IDFile(change.OldFrom))
		add(graph.IDFile(change.OldTo))
	}
	return files
}

// applyParkingReindexes writes a restub batch and records what it parked,
// inside a structural-replace window.
func (idx *Indexer) applyParkingReindexes(batch []graph.EdgeReindex) []string {
	end := idx.structuralReplace.begin(parkingReindexFiles(batch)...)
	defer end()
	dropped := graph.ApplyEdgeReindexes(idx.graph, batch)
	recordParkedReferences(idx.graph, batch)
	return dropped
}
