package goanalysis

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const (
	useSitesCaller = "pkg/b/b.go::Caller"
	useSitesHello  = "pkg/a/a.go::Hello"
)

// useSitesFixture writes a module whose pkg/b Caller calls a.Hello once per
// line on lines 6 through 6+calls-1, and returns the nodes the graph needs.
func useSitesFixture(t *testing.T, root string, calls int) []*graph.Node {
	t.Helper()
	writeGoMod(t, root, "example.com/sites")
	writeFile(t, root, "pkg/a/a.go", "package a\n\nfunc Hello() int { return 1 }\n")
	var body strings.Builder
	body.WriteString("package b\n\nimport \"example.com/sites/pkg/a\"\n\nfunc Caller() int {\n")
	for range calls {
		body.WriteString("\t_ = a.Hello()\n")
	}
	body.WriteString("\treturn 0\n}\n")
	writeFile(t, root, "pkg/b/b.go", body.String())
	return []*graph.Node{
		{ID: useSitesHello, Kind: graph.KindFunction, Name: "Hello", FilePath: "pkg/a/a.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: useSitesCaller, Kind: graph.KindFunction, Name: "Caller", FilePath: "pkg/b/b.go", StartLine: 5, EndLine: 7 + calls, Language: "go"},
	}
}

// heuristicCall is an inferred call edge of Caller to Hello at line (0: a
// line-less heuristic row).
func heuristicCall(line int) *graph.Edge {
	edge := &graph.Edge{
		From: useSitesCaller, To: useSitesHello, Kind: graph.EdgeCalls,
		Confidence: 0.7, ConfidenceLabel: "INFERRED", Origin: graph.OriginASTInferred,
		Meta: map[string]any{"heuristic": "yes"}, // survives only a confirmation in place
	}
	if line > 0 {
		edge.FilePath, edge.Line = "pkg/b/b.go", line
	}
	return edge
}

// helloCalls returns Caller's call edges to Hello by line, failing on two
// edges at one line.
func helloCalls(t *testing.T, g graph.Store) map[int]*graph.Edge {
	t.Helper()
	out := map[int]*graph.Edge{}
	for _, edge := range g.GetOutEdges(useSitesCaller) {
		if edge.To != useSitesHello || edge.Kind != graph.EdgeCalls {
			continue
		}
		_, dup := out[edge.Line]
		require.False(t, dup, "two call edges at line %d", edge.Line)
		out[edge.Line] = edge
	}
	return out
}

func sortedLines[V any](edges map[int]V) []int {
	lines := make([]int, 0, len(edges))
	for line := range edges {
		lines = append(lines, line)
	}
	sort.Ints(lines)
	return lines
}

func lineRange(from, to int) []int {
	var lines []int
	for line := from; line <= to; line++ {
		lines = append(lines, line)
	}
	return lines
}

func requireGoTypesEdge(t *testing.T, edge *graph.Edge, line int) {
	t.Helper()
	require.NotNil(t, edge, "no call edge at line %d", line)
	assert.Equal(t, 1.0, edge.Confidence, "line %d", line)
	assert.Equal(t, graph.OriginLSPResolved, edge.Origin, "line %d", line)
}

func useSitesStores() map[string]func(*testing.T) graph.Store {
	return map[string]func(*testing.T) graph.Store{
		"memory": func(*testing.T) graph.Store { return graph.New() },
		"sqlite": func(t *testing.T) graph.Store {
			store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			return store
		},
	}
}

// Given a caller that calls Hello on three lines, when go-types enriches the
// repository, then every use line carries its own call edge: a heuristic edge
// at a use's line is confirmed in place, and a use line without one gets a new
// edge. A second pass over its own output changes nothing.
func TestGoUseApplyWritesOneEdgePerUseLine(t *testing.T) {
	for _, tc := range []struct {
		name      string
		heuristic []int
	}{
		{name: "confirms every heuristic call site", heuristic: []int{6, 7, 8}},
		{name: "adds an edge at every use line", heuristic: nil},
		{name: "confirms the one site it has and adds the rest", heuristic: []int{7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := resolvedTempDir(t)
			g := graph.New()
			var edges []*graph.Edge
			for _, line := range tc.heuristic {
				edges = append(edges, heuristicCall(line))
			}
			g.AddBatch(useSitesFixture(t, root, 3), edges)
			for pass := 1; pass <= 2; pass++ {
				_, err := newTestProvider(t).Enrich(g, root)
				require.NoError(t, err)
				calls := helloCalls(t, g)
				require.Equal(t, []int{6, 7, 8}, sortedLines(calls), "pass %d", pass)
				for _, line := range []int{6, 7, 8} {
					requireGoTypesEdge(t, calls[line], line)
				}
				for _, line := range tc.heuristic {
					assert.Equal(t, "yes", calls[line].Meta["heuristic"], "line %d: confirmed in place, not replaced", line)
				}
			}
		})
	}
}

// Given more uses of one pair in one package than one apply chunk holds and
// one line-less heuristic edge, when go-types enriches the repository, then
// the first use confirms the line-less edge and every other use line gets its
// own edge, on both graph backends.
func TestGoUseApplyKeepsEveryLineAcrossApplyChunks(t *testing.T) {
	const calls = 600 // more than the 512 uses of one apply chunk
	for name, open := range useSitesStores() {
		t.Run(name, func(t *testing.T) {
			root := resolvedTempDir(t)
			g := open(t)
			g.AddBatch(useSitesFixture(t, root, calls), []*graph.Edge{heuristicCall(0)})
			_, err := newTestProvider(t).Enrich(g, root)
			require.NoError(t, err)
			got := helloCalls(t, g)
			want := append([]int{0}, lineRange(7, 5+calls)...)
			require.Equal(t, want, sortedLines(got), fmt.Sprintf("%d call edges", len(got)))
			requireGoTypesEdge(t, got[0], 0)
			assert.Equal(t, "yes", got[0].Meta["heuristic"])
		})
	}
}

// Given two calls of fmt.Println, each with the resolver stub at its line,
// when go-types enriches the repository, then each use upgrades the stub at
// its own line to the external target.
func TestGoUseApplyUpgradesEveryExternalUseLine(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/stdlib")
	writeFile(t, root, "main.go", "package main\n\nimport \"fmt\"\n\nfunc Greet() {\n\tfmt.Println(\"a\")\n\tfmt.Println(\"b\")\n}\n")
	g := graph.New()
	stub := func(line int) *graph.Edge {
		return &graph.Edge{
			From: "main.go::Greet", To: "stdlib::fmt::Println", Kind: graph.EdgeCalls,
			FilePath: "main.go", Line: line, ConfidenceLabel: "INFERRED", Origin: graph.OriginTextMatched,
		}
	}
	g.AddBatch([]*graph.Node{
		{ID: "main.go::Greet", Kind: graph.KindFunction, Name: "Greet", FilePath: "main.go", StartLine: 5, EndLine: 8, Language: "go"},
	}, []*graph.Edge{stub(6), stub(7)})
	_, err := newTestProvider(t).Enrich(g, root)
	require.NoError(t, err)
	lines := map[int]bool{}
	for _, edge := range g.GetOutEdges("main.go::Greet") {
		require.NotEqual(t, "stdlib::fmt::Println", edge.To, "stub at line %d left behind", edge.Line)
		if edge.To == "ext::go:fmt::Println" && edge.Kind == graph.EdgeCalls {
			assert.Equal(t, 1.0, edge.Confidence, "line %d", edge.Line)
			lines[edge.Line] = true
		}
	}
	require.Equal(t, []int{6, 7}, sortedLines(lines))
}
