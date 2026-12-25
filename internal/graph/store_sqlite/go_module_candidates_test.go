package store_sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// externalCallFixture has enough calls that a walk finds them by target and few
// references, next to edges a walk leaves out.
func externalCallFixture(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	var edges []*graph.Edge
	add := func(kind graph.EdgeKind, to string, count int) {
		for range count {
			edges = append(edges, &graph.Edge{From: "a/main.go::Caller", To: to, Kind: kind, FilePath: "a/main.go", Line: len(edges)})
		}
	}
	require.NoError(t, s.AtGeneration(3).AddBatchChecked(nil, []*graph.Edge{{From: "z.go::Z", To: "dep::elsewhere::Fn", Kind: graph.EdgeCalls, FilePath: "z.go"}}))
	for i := range 40 {
		add(graph.EdgeCalls, fmt.Sprintf("dep::example.org/library::Fn%d", i%30), 20)
		add(graph.EdgeCalls, "b/lib.go::Hello", 100)
	}
	add(graph.EdgeCalls, "stdlib::fmt::Println", 1100)
	add(graph.EdgeReferences, "dep::example.org/library::Fn3", 520)
	add(graph.EdgeReferences, "b/lib.go::Hello", 10)
	require.NoError(t, s.AddBatchChecked(nil, edges))
	return s
}

// Every page is bounded, and both ways to find the edges find the same ones.
func TestExternalCallCandidatePages(t *testing.T) {
	s := externalCallFixture(t)
	want := map[graph.EdgeKind][]graph.EdgeIdentity{}
	for _, edge := range s.ExternalCallCandidateEdges() {
		want[edge.Kind] = append(want[edge.Kind], graph.EdgeIdentityFor(edge))
	}
	require.Len(t, want[graph.EdgeCalls], 40*20+1100)
	require.Len(t, want[graph.EdgeReferences], 520)
	last := externalCallPosition{target: 1 << 40, edge: 1 << 40}
	for kind, want := range want {
		for _, byTarget := range []bool{false, true} {
			var got []graph.EdgeIdentity
			for after, more := (externalCallPosition{}), true; more; {
				page, at, left, err := s.externalCallCandidatePage(kind, byTarget, after, last)
				require.NoError(t, err)
				require.LessOrEqual(t, len(page), externalCallPageRows)
				require.Equal(t, left, len(page) == externalCallPageRows)
				for _, edge := range page {
					got = append(got, graph.EdgeIdentityFor(edge))
				}
				after, more = at, left
			}
			require.Len(t, got, len(want))
			require.ElementsMatch(t, want, got)
			if !byTarget {
				require.Equal(t, want, got, "in row order")
			}
		}
	}

	// A page starts where the last one ended, with a seek on either side.
	for byTarget, steps := range map[bool][]string{
		true:  {"SEARCH target USING INDEX symbol_ids_external (key>? AND key<?)", "SEARCH e USING INDEX edges_by_to (view_gen=? AND to_key=? AND kind=? AND rowid>? AND rowid<?)"},
		false: {"SEARCH e USING INDEX edges_by_kind (view_gen=? AND kind=? AND rowid>? AND rowid<?)", "SEARCH target USING INTEGER PRIMARY KEY (rowid=?)"},
	} {
		plan := strings.Join(explainQueryPlanArgs(t, s, externalCallPageSQL(byTarget), int64(0), "calls", int64(0), int64(0), int64(0), int64(0)), "\n")
		for _, step := range steps {
			require.Contains(t, plan, step)
		}
		require.NotContains(t, plan, "TEMP B-TREE")
	}
}

// A callback may write. The walk does not see what it added.
func TestExternalCallCandidateWalkNextToWrites(t *testing.T) {
	s := externalCallFixture(t)
	require.True(t, s.manyEdgesOfKinds([]any{s.viewGen, string(graph.EdgeCalls)}))
	require.False(t, s.manyEdgesOfKinds([]any{s.viewGen, string(graph.EdgeReferences)}))
	want := len(s.ExternalCallCandidateEdges())
	seen := make(map[int]bool)
	for edge := range s.ExternalCallCandidateEdgesSeq() {
		require.False(t, seen[edge.Line], "reindexed edges must not re-enter the scan")
		seen[edge.Line] = true
		require.NotContains(t, edge.To, "example.org/new")
		require.NotEqual(t, "b/lib.go::Hello", edge.To)
		if len(seen)%50 != 1 {
			continue
		}
		oldTo := edge.To
		edge.To = fmt.Sprintf("dep::example.org/new::Hello%d", edge.Line)
		s.ReindexEdge(edge, oldTo) // cursor must close before callbacks mutate
		for _, kind := range []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences} {
			s.AddEdge(&graph.Edge{From: edge.From, To: "dep::example.org/library::Fn3", Kind: kind, FilePath: edge.FilePath, Line: 90000 + edge.Line})
		}
	}
	assert.Len(t, seen, want)
	visits := 0
	for range s.ExternalCallCandidateEdgesSeq() {
		visits++
		break
	}
	assert.Equal(t, 1, visits)
}

func TestGoModuleReindexApplied(t *testing.T) {
	store, batch := openBusyReindexFixture(t, filepath.Join(t.TempDir(), "graph.sqlite"))
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	store.busyRetryTimeout = time.Millisecond
	store.writeMu.Lock()
	applied := store.ReindexEdgesApplied(batch)
	store.writeMu.Unlock()
	require.False(t, applied)
	require.True(t, store.ReindexEdgesApplied(batch))
	requireReindexedTarget(t, store, "repo/target.go::Target")
}

func TestReindexUnresolvedEdgeTargetsApplied(t *testing.T) {
	store, batch := openBusyReindexFixture(t, filepath.Join(t.TempDir(), "graph.sqlite"))
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	restore := store.SetBusyRetryTimeoutForTest(time.Millisecond)
	defer restore()
	targetBatch := []graph.UnresolvedEdgeTargetReindex{{
		Old: graph.EdgeIdentity{
			From:     batch[0].Edge.From,
			To:       batch[0].OldTo,
			Kind:     batch[0].Edge.Kind,
			FilePath: batch[0].Edge.FilePath,
			Line:     batch[0].Edge.Line,
		},
		NewTo: batch[0].Edge.To,
	}}
	release, err := store.HoldWriteGate(t.Context())
	require.NoError(t, err)
	applied := store.ReindexUnresolvedEdgeTargetsApplied(targetBatch)
	release()
	require.False(t, applied)
	require.True(t, store.ReindexUnresolvedEdgeTargetsApplied(targetBatch))
	requireReindexedTarget(t, store, "repo/target.go::Target")
}
