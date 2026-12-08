package mcp

import (
	"context"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
)

// replaceStater is an indexer, or the multi-repository indexer, that marks
// the gap between a re-index's eviction and its re-add
// (indexer.StructuralReplaceState).
type replaceStater interface {
	StructuralReplaceState() (uint64, <-chan struct{})
}

// reindexSnapshot is each replaceStater's sequence, observed while none of
// them was inside such a gap.
type reindexSnapshot map[replaceStater]uint64

// unchanged reports whether no file re-index began or ended since the
// snapshot, so reads taken in between saw no file with its rows evicted.
func (snapshot reindexSnapshot) unchanged() bool {
	for idx, seq := range snapshot {
		if now, _ := idx.StructuralReplaceState(); now != seq {
			return false
		}
	}
	return true
}

// safeDeleteReindexWaitHook runs when a delete waits on an in-flight file
// re-index. Tests use it to end the re-index at that point.
var safeDeleteReindexWaitHook func()

// quietReindexSnapshot waits, until deadline, for no indexer to hold files
// between their eviction and their re-add, and returns the sequences it then
// saw. A re-index of a caller file empties that file for the gap, so a
// reference count read there would wrongly allow a delete. Every indexer is
// watched, and the multi-repository indexer for whole-repository re-indexes:
// in a multi-repository daemon the caller may live in another repository. A
// nil snapshot with a nil error means the deadline passed first.
func (s *Server) quietReindexSnapshot(ctx context.Context, deadline time.Time) (reindexSnapshot, error) {
	var indexers []replaceStater
	if s.multiIndexer != nil {
		indexers = append(indexers, s.multiIndexer)
		for _, prefix := range s.multiIndexer.RepoPrefixes() {
			if idx := s.multiIndexer.GetIndexer(prefix); idx != nil {
				indexers = append(indexers, idx)
			}
		}
	}
	if s.indexer != nil {
		indexers = append(indexers, s.indexer)
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		snapshot := make(reindexSnapshot, len(indexers))
		var busy <-chan struct{}
		for _, idx := range indexers {
			seq, idle := idx.StructuralReplaceState()
			snapshot[idx] = seq
			if busy == nil {
				busy = idle
			}
		}
		if busy == nil {
			return snapshot, nil
		}
		if hook := safeDeleteReindexWaitHook; hook != nil {
			hook()
		}
		select {
		case <-busy:
		case <-timer.C:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func reindexInFlightRefusal() *mcp.CallToolResult {
	return metadataTransientResult(ErrCodeFileViewPending,
		"a file is being re-indexed; references cannot be counted until it is re-added", "reindex_in_flight")
}

// unresolvedReferenceKind marks a reference that is an unresolved call site
// naming the symbol.
const unresolvedReferenceKind = "unresolved"

// unresolvedNameReferences returns the referencing edges parked on an
// unresolved placeholder for node's name, in any tracked repository, except
// those from a symbol in skip. Zero resolved incoming edges is not proof of
// no use while such edges exist: a re-index that changes a symbol's contract
// restubs its callers onto these placeholders and binds them again only when
// the forward and incoming resolution runs, which a watcher batch defers to a
// later catch-up; a caller re-added without reusable resolutions waits there
// too. Dead-code analysis reads the same placeholders for the same reason.
func (s *Server) unresolvedNameReferences(g graph.Reader, node *graph.Node, skip map[string]bool) []safeDeleteReference {
	if node == nil {
		return nil
	}
	ids := graph.UnresolvedNameCandidateIDs(node)
	if s.multiIndexer != nil {
		for _, prefix := range s.multiIndexer.RepoPrefixes() {
			ids = append(ids, graph.UnresolvedNameCandidateIDsForName(node.Name, prefix)...)
		}
	}
	var out []safeDeleteReference
	seenID := make(map[string]bool, len(ids))
	seenRef := make(map[safeDeleteReference]bool)
	for _, id := range ids {
		if seenID[id] {
			continue
		}
		seenID[id] = true
		for _, e := range g.GetInEdges(id) {
			if e == nil || !isReferencingEdgeKind(e.Kind) || e.From == node.ID || skip[e.From] {
				continue
			}
			row := safeDeleteReference{FromID: e.From, Kind: unresolvedReferenceKind, Line: e.Line, FilePath: e.FilePath}
			if from := g.GetNode(e.From); from != nil {
				row.FromName = from.Name
				if row.FilePath == "" {
					row.FilePath = from.FilePath
				}
			}
			if !seenRef[row] {
				seenRef[row] = true
				out = append(out, row)
			}
		}
	}
	return out
}

// cascadeDeleteSet is the target and every cascade member: an unresolved call
// from a symbol the cascade deletes does not keep another member alive.
func cascadeDeleteSet(target string, closure []cascadeClosureEntry) map[string]bool {
	set := make(map[string]bool, len(closure)+1)
	set[target] = true
	for _, entry := range closure {
		set[entry.ID] = true
	}
	return set
}
