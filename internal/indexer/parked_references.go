package indexer

import (
	"reflect"
	"runtime"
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

// ParkedReference is one reference a re-index parked on an unresolved
// placeholder that still waits there.
type ParkedReference struct {
	FromID      string
	Kind        graph.EdgeKind
	FilePath    string
	Line        int
	Placeholder string
}

type rebindLedger struct {
	mu       sync.Mutex
	byTarget  map[string][]ParkedReference
	size      int
	compactAt int // 0 means parkedLedgerCompactAt
}

// parkedLedgerCompactAt bounds a ledger whose entries are never read: past it,
// recording drops every entry the graph has moved past, and the next
// compaction waits until the ledger has doubled.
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
	v, loaded := parkedLedgers.LoadOrStore(key, &rebindLedger{byTarget: make(map[string][]ParkedReference)})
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
			defer ledger.mu.Unlock()
		}
		ledger.byTarget[r.OldTo] = append(ledger.byTarget[r.OldTo], ParkedReference{
			FromID: e.From, Kind: e.Kind, FilePath: e.FilePath, Line: e.Line, Placeholder: e.To,
		})
		ledger.size++
	}
	if ledger != nil && ledger.size > max(ledger.compactAt, parkedLedgerCompactAt) {
		ledger.size = 0
		for target, refs := range ledger.byTarget {
			kept := stillParked(g, refs)
			if len(kept) == 0 {
				delete(ledger.byTarget, target)
				continue
			}
			ledger.byTarget[target] = kept
			ledger.size += len(kept)
		}
		ledger.compactAt = 2 * ledger.size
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
	defer ledger.mu.Unlock()
	refs := ledger.byTarget[target]
	if len(refs) == 0 {
		return nil
	}
	kept := stillParked(g, refs)
	ledger.size -= len(refs) - len(kept)
	if len(kept) == 0 {
		delete(ledger.byTarget, target)
		return nil
	}
	ledger.byTarget[target] = kept
	return append([]ParkedReference(nil), kept...)
}

// stillParked keeps the references whose edge g still holds on the same
// placeholder, once each.
func stillParked(g graph.Reader, refs []ParkedReference) []ParkedReference {
	var kept []ParkedReference
	seen := make(map[ParkedReference]bool, len(refs))
	byFrom := make(map[string][]*graph.Edge)
	for _, ref := range refs {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		out, ok := byFrom[ref.FromID]
		if !ok {
			out = g.GetOutEdges(ref.FromID)
			byFrom[ref.FromID] = out
		}
		for _, e := range out {
			if e != nil && e.To == ref.Placeholder && e.Kind == ref.Kind && e.Line == ref.Line {
				kept = append(kept, ref)
				break
			}
		}
	}
	return kept
}

// applyParkingReindexes writes a restub batch and records what it parked,
// inside a structural-replace window.
func (idx *Indexer) applyParkingReindexes(batch []graph.EdgeReindex) []string {
	end := idx.structuralReplace.begin()
	defer end()
	dropped := graph.ApplyEdgeReindexes(idx.graph, batch)
	recordParkedReferences(idx.graph, batch)
	return dropped
}
