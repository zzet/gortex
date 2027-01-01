package resolver

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// A little progress must not rewrite a large unasked suffix. The first
// checkpoint has two full pages and a partial head. Advance into the head,
// then recover the next key and compare live and superseded snapshots.
func TestLSPCheckpointAdvanceReusesWholeTailPages(t *testing.T) {
	ctx := t.Context()
	g := graph.New()
	s, err := newDeferredLSPSpool()
	require.NoError(t, err)
	defer s.close()
	work := make([]deferredLSPEdge, 2*lspCheckpointPageRows+9)
	for i := range work {
		name := fmt.Sprintf("name%d", i)
		edge := &graph.Edge{From: "a.ts::use", FilePath: "a.ts", Line: i + 1, Kind: graph.EdgeCalls, To: "b.ts::" + name, Confidence: 0.6, ConfidenceLabel: "medium", Meta: map[string]any{"receiver": name, "count": i}}
		g.AddEdge(edge)
		work[i] = deferredLSPEdge{edge: edge, target: name}
	}
	require.NoError(t, s.append(work))
	before, omitted, err := s.checkpoint(ctx, nil)
	require.NoError(t, err)
	require.Zero(t, omitted)
	const done = 6
	for _, q := range work[:done] {
		require.NoError(t, s.deleteKeys([]deferredLSPWorkKey{deferredLSPWorkKeyFor(q)}))
	}
	first := deferredLSPWorkKeyFor(work[done])
	after, omitted, err := s.checkpoint(ctx, &first)
	require.NoError(t, err)
	require.Zero(t, omitted)
	require.Equal(t, before[1:3], after[1:3], "unchanged payload pages must not cause SQLite writes")
	restored, err := newDeferredLSPSpool()
	require.NoError(t, err)
	defer restored.close()
	next, err := restoreLSPPages(ctx, restored, after)
	require.NoError(t, err)
	require.Equal(t, &first, next)
	// Replacing metadata at the same identity invalidates the question.
	work[done+1].edge.Meta["receiver"] = "different"
	records, _, err := restored.iterator(next).next(len(work))
	require.NoError(t, err)
	live, stale := lspEdgesFromRecords(g, records, nil)
	require.Equal(t, []deferredLSPWorkKey{deferredLSPWorkKeyFor(work[done+1])}, stale)
	require.Len(t, live, len(work)-done-1)
	require.Equal(t, first, deferredLSPWorkKeyFor(live[0]))
	require.Equal(t, deferredLSPWorkKeyFor(work[len(work)-1]), deferredLSPWorkKeyFor(live[len(live)-1]))
}
