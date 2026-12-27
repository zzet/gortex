package store_sqlite

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func readGraphExport(t *testing.T, s *Store, repos []string) ([]string, []string) {
	t.Helper()
	var nodes, edges []string
	require.NoError(t, s.ReadScopedGraphExport(t.Context(), repos,
		func(n *graph.Node) bool { nodes = append(nodes, n.ID); return true },
		func(e *graph.Edge) bool { edges = append(edges, e.From+">"+e.To); return true }))
	slices.Sort(nodes)
	slices.Sort(edges)
	return nodes, edges
}

func TestReadScopedGraphExportKeepsBothEndpointsInScope(t *testing.T) {
	s := openScopedProjectionTestStore(t)
	for _, n := range []*graph.Node{
		{ID: "a::f", Kind: graph.KindFunction, RepoPrefix: "a"},
		{ID: "a::g", Kind: graph.KindFunction, RepoPrefix: "a"},
		{ID: "b::h", Kind: graph.KindFunction, RepoPrefix: "b"},
		{ID: "c::k", Kind: graph.KindFunction, RepoPrefix: "c"},
	} {
		s.AddNode(n)
	}
	for _, e := range []*graph.Edge{
		{From: "a::f", To: "a::g", Kind: graph.EdgeCalls},
		{From: "a::f", To: "b::h", Kind: graph.EdgeCalls},
		{From: "b::h", To: "c::k", Kind: graph.EdgeCalls},
	} {
		s.AddEdge(e)
	}

	nodes, edges := readGraphExport(t, s, []string{"a"})
	require.Equal(t, []string{"a::f", "a::g"}, nodes)
	require.Equal(t, []string{"a::f>a::g"}, edges)

	nodes, edges = readGraphExport(t, s, []string{"a", "b"})
	require.Equal(t, []string{"a::f", "a::g", "b::h"}, nodes)
	require.Equal(t, []string{"a::f>a::g", "a::f>b::h"}, edges)

	nodes, edges = readGraphExport(t, s, nil)
	require.Empty(t, nodes)
	require.Empty(t, edges)
}

func TestReadScopedGraphExportStopsWhenAVisitorDeclines(t *testing.T) {
	s := openScopedProjectionTestStore(t)
	s.AddNode(&graph.Node{ID: "a::f", Kind: graph.KindFunction, RepoPrefix: "a"})
	s.AddNode(&graph.Node{ID: "a::g", Kind: graph.KindFunction, RepoPrefix: "a"})
	s.AddEdge(&graph.Edge{From: "a::f", To: "a::g", Kind: graph.EdgeCalls})
	var nodes, edges int
	require.NoError(t, s.ReadScopedGraphExport(t.Context(), []string{"a"},
		func(*graph.Node) bool { nodes++; return false },
		func(*graph.Edge) bool { edges++; return true }))
	require.Equal(t, 1, nodes)
	require.Zero(t, edges, "a declined node side must not read edges")
}

// Structurally invalid rows written before the write-side filter existed are
// dropped from the export exactly as the other edge reads drop them, so a
// scoped dump never returns an edge the unscoped dump hides.
func TestReadScopedGraphExportDropsStructurallyInvalidEdges(t *testing.T) {
	s := openScopedProjectionTestStore(t)
	const target = "a::f#param:p"
	s.AddNode(&graph.Node{ID: "a::T", Kind: graph.KindType, RepoPrefix: "a"})
	s.AddNode(&graph.Node{ID: target, Kind: graph.KindVariable, RepoPrefix: "a"})
	writeTextEdges(t, s.writerDB)
	for i, kind := range []graph.EdgeKind{graph.EdgeImplements, graph.EdgeCalls} {
		_, err := s.writerDB.Exec(`INSERT INTO edges_text(view_gen, from_id, to_id, kind, file_path, line) VALUES (?, ?, ?, ?, ?, ?)`,
			s.viewGen, "a::T", target, string(kind), "a/t.go", i+1)
		require.NoError(t, err)
	}
	for _, e := range s.AllEdges() {
		require.False(t, graph.StructuralEdgeTargetInvalid(e.Kind, e.To), "fixture: the unscoped read kept %s>%s (%s)", e.From, e.To, e.Kind)
	}

	var kinds []graph.EdgeKind
	require.NoError(t, s.ReadScopedGraphExport(t.Context(), []string{"a"},
		func(*graph.Node) bool { return true },
		func(e *graph.Edge) bool { kinds = append(kinds, e.Kind); return true }))
	require.Equal(t, []graph.EdgeKind{graph.EdgeCalls}, kinds)
}

// The repository list is one bound JSON value, so a project scope larger than
// SQLite's parameter limits needs no special case.
func TestReadScopedGraphExportTakesManyRepositories(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "many.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	repos := make([]string, 0, 600)
	for i := range 600 {
		repo := fmt.Sprintf("r%03d", i)
		repos = append(repos, repo)
		s.AddNode(&graph.Node{ID: repo + "::f", Kind: graph.KindFunction, RepoPrefix: repo})
	}
	nodes, _ := readGraphExport(t, s, repos)
	require.Len(t, nodes, 600)
}

// Both sides drive from the requested repositories: neither scans the nodes
// or edges table, and the edge side probes from_id rather than (from, to)
// pairs.
func TestReadScopedGraphExportPlan(t *testing.T) {
	s := openScopedProjectionTestStore(t)
	nodePlan := scopedProjectionPlan(t, s, graphExportNodesSQL, `["a"]`, 0)
	edgePlan := scopedProjectionPlan(t, s, graphExportEdgesSQL, `["a"]`, 0)
	for name, plan := range map[string]string{"nodes": nodePlan, "edges": edgePlan} {
		for _, line := range strings.Split(plan, "\n") {
			trimmed := strings.TrimSpace(line)
			if (strings.HasPrefix(trimmed, "SCAN n ") || trimmed == "SCAN n" || strings.HasPrefix(trimmed, "SCAN e")) && !strings.Contains(trimmed, "USING") {
				t.Fatalf("%s side scans a graph table:\n%s", name, plan)
			}
		}
	}
	require.Contains(t, edgePlan, "from_key=?", "edges must be probed by from_key:\n%s", edgePlan)
	require.NotContains(t, edgePlan, "to_key=?", "to_key must stay a filter:\n%s", edgePlan)
}
