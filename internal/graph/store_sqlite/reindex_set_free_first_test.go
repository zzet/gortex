package store_sqlite

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

const (
	freeFirstFrom   = "repo/caller.go::Caller"
	freeFirstTarget = "repo/target.go::Target"
	freeFirstFile   = "repo/caller.go"
)

func freeFirstEdge(line int, origin string) *graph.Edge {
	return &graph.Edge{
		From: freeFirstFrom, To: freeFirstTarget, Kind: graph.EdgeCalls,
		FilePath: freeFirstFile, Line: line, Origin: origin,
	}
}

// freeFirstLineShift is the identity refresh an edit above a call site hands
// over: the same call moves from oldLine to newLine with a new payload.
func freeFirstLineShift(oldLine, newLine int, origin string) graph.EdgeReindex {
	return graph.EdgeReindex{
		Edge:            freeFirstEdge(newLine, origin),
		OldTo:           freeFirstTarget,
		RefreshIdentity: true,
		OldFilePath:     freeFirstFile,
		OldLine:         oldLine,
	}
}

// freeFirstOriginsByLine maps each stored Caller -> Target line to its origin.
func freeFirstOriginsByLine(t *testing.T, store *Store) map[int]string {
	t.Helper()
	out := make(map[int]string)
	for _, edge := range store.GetOutEdges(freeFirstFrom) {
		if edge.To == freeFirstTarget {
			out[edge.Line] = edge.Origin
		}
	}
	return out
}

// Two sibling calls shift down one line together: A 10 -> 11 lands on the
// identity B is leaving, B 11 -> 12 lands on a fresh one. Free-first must keep
// both, whichever entry comes first.
func TestReindexSetFreeFirstSiblingShift(t *testing.T) {
	for _, order := range []string{"lower_first", "upper_first"} {
		t.Run(order, func(t *testing.T) {
			store := openReindexReceiptTestStore(t)
			store.AddBatch(nil, []*graph.Edge{freeFirstEdge(10, "a-old"), freeFirstEdge(11, "b-old")})
			a := freeFirstLineShift(10, 11, "a-new")
			b := freeFirstLineShift(11, 12, "b-new")
			batch := []graph.EdgeReindex{a, b}
			if order == "upper_first" {
				batch = []graph.EdgeReindex{b, a}
			}

			stats, err := store.reindexEdgesSetOriented(batch)
			require.NoError(t, err)
			assert.Equal(t, 2, stats.deletedRows, "lines 10 and 11 leave their stored payloads")
			assert.Equal(t, 2, stats.insertedRows, "lines 11 and 12 take the moved payloads")
			assert.Equal(t, map[int]string{11: "a-new", 12: "b-new"}, freeFirstOriginsByLine(t, store))
		})
	}
}

// Two distinct stored rows move onto one fresh identity. The first mover wins
// in input order, exactly one row is inserted, and the receipt records only
// the winner: the loser's alias (not part of the identity) must not appear.
func TestReindexSetConvergingIdentitiesCollapse(t *testing.T) {
	target := graph.UnresolvedMarker + "Converge"
	importEdge := func(line int, origin, alias string) *graph.Edge {
		return &graph.Edge{
			From: freeFirstFrom, To: target, Kind: graph.EdgeImports,
			FilePath: freeFirstFile, Line: line, Origin: origin, Alias: alias,
		}
	}
	move := func(oldLine int, origin, alias string) graph.EdgeReindex {
		return graph.EdgeReindex{
			Edge:            importEdge(30, origin, alias),
			OldTo:           target,
			RefreshIdentity: true,
			OldFilePath:     freeFirstFile,
			OldLine:         oldLine,
		}
	}
	x := move(10, "x-new", "XAlias")
	y := move(20, "y-new", "YAlias")

	for _, tc := range []struct {
		name                       string
		batch                      []graph.EdgeReindex
		winner, winnerAlias, loser string
	}{
		{name: "x_first", batch: []graph.EdgeReindex{x, y}, winner: "x-new", winnerAlias: "XAlias", loser: "YAlias"},
		{name: "y_first", batch: []graph.EdgeReindex{y, x}, winner: "y-new", winnerAlias: "YAlias", loser: "XAlias"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openReindexReceiptTestStore(t)
			store.AddBatch(nil, []*graph.Edge{importEdge(10, "x-old", ""), importEdge(20, "y-old", "")})

			token := store.BeginMutationReceipt()
			stats, err := store.reindexEdgesSetOriented(tc.batch)
			require.NoError(t, err)
			receipt := store.EndMutationReceipt(token)

			assert.Equal(t, 2, stats.deletedRows, "both stored sources leave")
			assert.Equal(t, 1, stats.insertedRows, "the converging identity is written once")
			persisted := store.GetOutEdges(freeFirstFrom)
			require.Len(t, persisted, 1)
			assert.Equal(t, 30, persisted[0].Line)
			assert.Equal(t, tc.winner, persisted[0].Origin, "the first mover wins the fresh identity")

			assert.True(t, receipt.Complete)
			assert.True(t, receipt.ResolutionRelevant)
			assert.Equal(t, []string{freeFirstFile}, receipt.ChangedFiles)
			assert.ElementsMatch(t, []string{graph.UnresolvedName(target), tc.winnerAlias}, receipt.ImportCandidates)
			assert.NotContains(t, receipt.ImportCandidates, tc.loser, "a losing candidate creates no receipt work")
		})
	}
}

// A sibling shift whose entries sit at batch indices 4,999 and 5,000 used to be
// split across two transactions. With the lower call first, the first
// transaction saw the upper call's stored row as a stationary destination and
// dropped the lower call. Chunks now end only at safe cuts.
func TestReindexSetFreeFirstAcrossChunkBoundary(t *testing.T) {
	for _, order := range []string{"lower_first", "upper_first"} {
		t.Run(order, func(t *testing.T) {
			store := openReindexReceiptTestStore(t)
			const fillers = reindexChunkSize - 1
			seed := make([]*graph.Edge, 0, fillers+2)
			batch := make([]graph.EdgeReindex, 0, fillers+2)
			for i := 0; i < fillers; i++ {
				from := fmt.Sprintf("repo/filler-%04d.go::Caller", i)
				oldTo := fmt.Sprintf("%sFiller%04d", graph.UnresolvedMarker, i)
				seed = append(seed, &graph.Edge{
					From: from, To: oldTo, Kind: graph.EdgeCalls, FilePath: "repo/filler.go", Line: i + 1,
				})
				batch = append(batch, graph.EdgeReindex{OldTo: oldTo, Edge: &graph.Edge{
					From: from, To: fmt.Sprintf("repo/target-%04d.go::Target", i),
					Kind: graph.EdgeCalls, FilePath: "repo/filler.go", Line: i + 1,
				}})
			}
			seed = append(seed, freeFirstEdge(10, "a-old"), freeFirstEdge(11, "b-old"))
			store.AddBatch(nil, seed)

			a := freeFirstLineShift(10, 11, "a-new")
			b := freeFirstLineShift(11, 12, "b-new")
			if order == "lower_first" {
				batch = append(batch, a, b)
			} else {
				batch = append(batch, b, a)
			}
			require.Len(t, batch, reindexChunkSize+1, "the chain must sit at entries 4,999 and 5,000")

			_, err := store.reindexEdgesSetOriented(batch)
			require.NoError(t, err)
			assert.Equal(t, map[int]string{11: "a-new", 12: "b-new"}, freeFirstOriginsByLine(t, store),
				"a chain across entry 5,000 must keep both edges")
			assert.Equal(t, fillers+2, store.EdgeCount())
		})
	}
}

func TestReindexChunkEndsCutsOnlyAtSafeIndices(t *testing.T) {
	shift := func(oldLine, newLine int) graph.EdgeReindex {
		return freeFirstLineShift(oldLine, newLine, "x")
	}
	unique := func(n int) []graph.EdgeReindex {
		out := make([]graph.EdgeReindex, n)
		for i := range out {
			out[i] = shift(1000+10*i, 1000+10*i+1)
		}
		return out
	}

	assert.Empty(t, reindexChunkEnds(nil, 4, 8))
	assert.Equal(t, []int{3}, reindexChunkEnds(unique(3), 4, 8), "a short batch is one chunk")
	assert.Equal(t, []int{4}, reindexChunkEnds(unique(4), 4, 8))
	assert.Equal(t, []int{4, 8, 10}, reindexChunkEnds(unique(10), 4, 8), "unrelated entries cut at the chunk size")

	withNil := unique(10)
	withNil[3] = graph.EdgeReindex{}
	withNil[4] = graph.EdgeReindex{}
	assert.Equal(t, []int{4, 8, 10}, reindexChunkEnds(withNil, 4, 8), "nil entries carry no identity")

	straddle := unique(10)
	straddle[3] = shift(100, 101)
	straddle[4] = shift(101, 102)
	assert.Equal(t, []int{5, 9, 10}, reindexChunkEnds(straddle, 4, 8),
		"a chain across the size boundary moves the cut past its last entry")

	// One stored identity every entry leaves: no safe cut exists, so the
	// maximum size cuts it.
	spanning := make([]graph.EdgeReindex, 20)
	for i := range spanning {
		spanning[i] = shift(500, 600+i)
	}
	assert.Equal(t, []int{8, 16, 20}, reindexChunkEnds(spanning, 4, 8))
}
