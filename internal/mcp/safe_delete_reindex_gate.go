package mcp

import (
	"context"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/indexer"
)

// reindexSnapshot is each indexer's structural-replace sequence, observed
// while none of them had a file between its eviction and its re-add
// (indexer.StructuralReplaceState).
type reindexSnapshot map[*indexer.Indexer]uint64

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

// quietReindexSnapshot waits, until deadline, for no indexer to hold a file
// between its eviction and its re-add, and returns the sequences it then saw.
// A re-index of a caller file empties that file for the gap, so a reference
// count read there would wrongly allow a delete. Every indexer is watched: in
// a multi-repository daemon the caller may live in another repository. A nil
// snapshot with a nil error means the deadline passed first.
func (s *Server) quietReindexSnapshot(ctx context.Context, deadline time.Time) (reindexSnapshot, error) {
	var indexers []*indexer.Indexer
	if s.multiIndexer != nil {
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
