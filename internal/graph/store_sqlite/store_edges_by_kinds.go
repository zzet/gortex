package store_sqlite

import (
	"cmp"
	"context"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.EdgesByNodeIDsKindsReader = (*Store)(nil)

// GetOutEdgesByNodeIDsKinds is GetOutEdgesByNodeIDs restricted to kinds in
// SQL, so a hub node's unrelated rows are skipped on the index entry and never
// materialised (no text columns, no meta decode). Rows keep the full payload —
// callers may persist a returned edge — and come back ascending by line, then
// kind, then insertion: within one kind exactly GetOutEdges' (line, id) order.
// Across kinds on one line the order is kind name ascending (extends before
// implements, whatever the insertion order). The unfiltered batch read has no
// ORDER BY, so its order follows the query plan even within a single kind;
// ordinary planner statistics can make it differ from this line order.
// Callers must select the intended source site rather than the first target
// match. A first-match loop spanning two kinds (tstypes applySuper) also sees
// this fixed order instead (TestOutEdgesByNodeIDsKindsCrossKindTieBreak).
func (s *Store) GetOutEdgesByNodeIDsKinds(ids []string, kinds []graph.EdgeKind) map[string][]*graph.Edge {
	if len(kinds) == 0 {
		return s.GetOutEdgesByNodeIDs(ids)
	}
	return s.edgesByNodeIDsKinds(ids, kinds, true, "")
}

// GetInEdgesByNodeIDsKinds is the incoming twin, in GetInEdges' declared
// order: grouped by kind, then insertion.
func (s *Store) GetInEdgesByNodeIDsKinds(ids []string, kinds []graph.EdgeKind) map[string][]*graph.Edge {
	if len(kinds) == 0 {
		return s.GetInEdgesByNodeIDs(ids)
	}
	return s.edgesByNodeIDsKinds(ids, kinds, false, "")
}

// GetCallCandidatesByTargetIDs implements graph.CallCandidateReader.
// Test the stored bytes before decoding a common stub's many unrelated calls.
func (s *Store) GetCallCandidatesByTargetIDs(ids []string, metaKey string) map[string][]*graph.Edge {
	return s.edgesByNodeIDsKinds(ids, []graph.EdgeKind{graph.EdgeCalls}, false, metaKey)
}

// edgesByNodeIDsKindsQuery is the chunk statement. Both lists seek the endpoint's
// adjacency index (view_gen, endpoint, kind), so a row of an unrequested kind is
// never visited, and the index serves the ORDER BY without a sorter (plan locked in
// plan_lock_test.go).
func edgesByNodeIDsKindsQuery(outgoing bool, idCount, kindCount int) string {
	end, kinds := edgesOfKinds(outgoing, kindCount)
	return edgesOfSQL(lookupEdgeCols, end, idCount) + kinds
}

func edgesOfKinds(outgoing bool, kindCount int) (edgeEnd, string) {
	end := edgesOfTarget
	if outgoing {
		end = edgesOfSourceByKind
	}
	return end, ` AND kind IN (` + inPlaceholders(kindCount) + `) ORDER BY wanted.text, kind, id`
}

func (s *Store) edgesByNodeIDsKinds(ids []string, kinds []graph.EdgeKind, outgoing bool, metaKey string) map[string][]*graph.Edge {
	uniq := dedupeNonEmpty(ids)
	if len(uniq) == 0 {
		return nil
	}
	kindArgs := make([]any, 0, len(kinds))
	seenKinds := make(map[graph.EdgeKind]struct{}, len(kinds))
	for _, kind := range kinds {
		if _, dup := seenKinds[kind]; dup {
			continue
		}
		seenKinds[kind] = struct{}{}
		kindArgs = append(kindArgs, string(kind))
	}
	out := make(map[string][]*graph.Edge, len(uniq))
	end, ofKinds := edgesOfKinds(outgoing, len(kindArgs))
	args := []any{s.viewGen}
	if metaKey != "" {
		ofKinds = ` AND instr(CAST(meta AS BLOB), ?) > 0` + ofKinds
		args = append(args, []byte(metaKey))
	}
	args = append(args, kindArgs...)
	for i := 0; i < len(uniq); i += lookupChunkSize {
		chunk := uniq[i:minInt(i+lookupChunkSize, len(uniq))]
		read := s.newEdgeReader()
		rows, err := queryEdgesOf(context.Background(), s.db, read, lookupEdgeCols, end, chunk, ofKinds, args...)
		if err != nil {
			panicOnFatal(err)
			return out
		}
		edges, err := read.all(rows)
		panicOnFatal(err)
		for _, e := range edges {
			key := e.To
			if outgoing {
				key = e.From
			}
			out[key] = append(out[key], e)
		}
	}
	if outgoing {
		// By line, then kind, then id: the rows come by kind and id. GetOutEdges
		// has no kind in its order.
		for _, edges := range out {
			slices.SortStableFunc(edges, func(a, b *graph.Edge) int { return cmp.Compare(a.Line, b.Line) })
		}
	}
	return out
}
