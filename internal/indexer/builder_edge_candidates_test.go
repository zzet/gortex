//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// Reference the old filtered-copy predicate, including its treatment of an
// empty metadata map, independently of the lookup strategy.
func referenceProviderEdge(a, b *graph.Edge) bool {
	normalize := func(e graph.Edge) graph.Edge {
		e.Origin, e.Confidence, e.ConfidenceLabel, e.Tier = "", 0, "", ""
		meta := e.Meta
		e.Meta = nil
		for k, v := range meta {
			if k == "semantic_source" || k == "confirmed_from_origin" {
				continue
			}
			if e.Meta == nil {
				e.Meta = make(map[string]any)
			}
			e.Meta[k] = v
		}
		return e
	}
	return reflect.DeepEqual(normalize(*a), normalize(*b))
}

func TestBuilderProviderMetadataEquivalence(t *testing.T) {
	metas := []map[string]any{
		nil, {}, {"hint": nil}, {"other": nil},
		{"semantic_source": "old"}, {"confirmed_from_origin": "ast"},
		{"via": []any{"a", map[string]any{"semantic_source": "nested"}}},
		{"via": []any{"a", map[string]any{"semantic_source": "other"}}},
	}
	for _, a := range metas {
		for _, b := range metas {
			carried := &graph.Edge{From: "f", To: "g", Meta: a}
			base := &graph.Edge{From: "f", To: "g", Meta: map[string]any{}}
			for k, v := range b {
				base.Meta[k] = v
			}
			semantic.ConfirmEdge(base, "go-types")
			require.Equal(t, referenceProviderEdge(carried, base), builderEdgeEquivalentBelow(carried, base, nil, nil), "carried=%v base=%v", a, b)
			base.Provisional = true
			require.False(t, builderEdgeEquivalentBelow(carried, base, nil, nil))
		}
	}
	require.False(t, builderEdgeEquivalent(&graph.Edge{}, &graph.Edge{Meta: map[string]any{}}), "exact equality must distinguish nil and empty")
}

// All edges here belong to the same file and survive the change. Find the
// first untaken spelling by the original full scan, not by candidate key.
func referenceCarry(carried, base []*graph.Edge) (replaced, added []*graph.Edge) {
	taken := make([]bool, len(carried))
	for _, below := range base {
		for i, e := range carried {
			if taken[i] {
				continue
			}
			if !reflect.DeepEqual(*e, *below) {
				if !referenceProviderEdge(e, below) {
					continue
				}
				replaced = append(replaced, e)
				added = append(added, below)
			}
			taken[i] = true
			break
		}
	}
	return replaced, added
}

func TestBuilderCandidateOrderAndMultiplicity(t *testing.T) {
	const path = "repo/caller.go"
	use := &graph.Node{ID: path + "::run", FilePath: path, Language: "go"}
	nodes := []*graph.Node{use}
	for _, n := range []int{1, 64} {
		var carried, base []*graph.Edge
		for line := 1; line <= n; line++ {
			ast := &graph.Edge{From: use.ID, To: "repo/helper.go::Help", Kind: graph.EdgeCalls, FilePath: path, Line: line}
			confirmed := *ast
			semantic.ConfirmEdge(&confirmed, "go-types")
			// Carry must consume the earlier equivalent spelling before the
			// exact duplicate, and must not consume the same spelling twice.
			carried = append(carried, ast, &confirmed)
			duplicate := confirmed
			base = append(base, &confirmed, &duplicate)
		}
		rng := rand.New(rand.NewPCG(42, 17))
		for i := range 5 {
			if i > 0 {
				rng.Shuffle(len(carried), func(i, j int) { carried[i], carried[j] = carried[j], carried[i] })
				rng.Shuffle(len(base), func(i, j int) { base[i], base[j] = base[j], base[i] })
			}
			p := newBuilderPathPayload(nodes, carried, map[string]struct{}{path: {}})
			out := map[string][]*graph.Edge{use.ID: base}
			replaced, added, _ := p.semanticCarryOver(path, nodes, out, nil, nil)
			wantReplaced, wantAdded := referenceCarry(carried, base)
			require.True(t, slices.Equal(replaced, wantReplaced), "wrong carried edges: n=%d shuffle=%d", n, i)
			require.True(t, slices.Equal(added, wantAdded), "wrong provider edges: n=%d shuffle=%d", n, i)
			require.True(t, p.matchesBase(path, nodes, out, nil, nil))
			out[use.ID] = base[1:]
			require.False(t, p.matchesBase(path, nodes, out, nil, nil), "one too few duplicate candidates")
		}
	}
}

func TestBuilderExactPassPrecedesProviderAndImportSubstitution(t *testing.T) {
	const path = "repo/caller.go"
	use := &graph.Node{ID: path + "::run", FilePath: path}
	nodes := []*graph.Node{use}
	ast := &graph.Edge{From: use.ID, To: "repo/helper.go::Help", Kind: graph.EdgeCalls, FilePath: path, Line: 1}
	confirmed := *ast
	semantic.ConfirmEdge(&confirmed, "go-types")
	imp := &graph.Edge{From: use.ID, To: "repo/pkg/a.go", Kind: graph.EdgeImports, FilePath: path, Line: 2}
	other := *imp
	other.To = "repo/pkg/b.go"
	carried := []*graph.Edge{ast, &confirmed, imp}
	base := []*graph.Edge{&confirmed, ast, &other}
	for line := 3; line < 40; line++ {
		e := *ast
		e.Line = line
		carried = append(carried, &e)
		base = append(base, &e)
	}
	// Force repeated scans before the unmatched import reaches the last pass.
	slices.Reverse(base[3:])
	p := newBuilderPathPayload(nodes, carried, map[string]struct{}{path: {}})
	out := map[string][]*graph.Edge{use.ID: base}
	// Taking the provider-equivalent row for ast first leaves no candidate
	// for confirmed. Indexing the import pass by To misses b.go entirely.
	require.True(t, p.matchesBase(path, nodes, out, nil, nil))
	require.False(t, p.matchesBase(path, nodes, out, nil, map[string]struct{}{other.To: {}}))
	other.To = "repo/unrelated/b.go"
	require.False(t, p.matchesBase(path, nodes, out, nil, nil))
}

// Reverse the confirmed edges so a lucky ordering cannot hide rescans.
// Each call has a distinct target, as in a dense unchanged caller.
func denseProviderCalls(n int) (*builderPathPayload, []*graph.Node, map[string][]*graph.Edge) {
	const path = "repo/caller.go"
	nodes := []*graph.Node{{ID: path + "::Run", FilePath: path, Language: "go"}}
	carried, base := make([]*graph.Edge, n), make([]*graph.Edge, n)
	for i := range n {
		e := graph.Edge{From: nodes[0].ID, To: fmt.Sprintf("repo/helper.go::Helper%d", i), Kind: graph.EdgeCalls, FilePath: path, Line: i + 1}
		carried[i] = &e
		confirmed := e
		semantic.ConfirmEdge(&confirmed, "go-types")
		base[n-1-i] = &confirmed
	}
	return newBuilderPathPayload(nodes, carried, map[string]struct{}{path: {}}), nodes, map[string][]*graph.Edge{nodes[0].ID: base}
}

// Sparse files have a large haystack in both directions. matchesBase sees
// only a few carried edges; carry-over sees only a few provider edges below.
// First and last hits give the best and worst orderings for a direct scan.
func BenchmarkBuilderEdgeShapes(b *testing.B) {
	const n = 256
	const file = "repo/caller.go"
	nodes := []*graph.Node{{ID: file + "::Run", FilePath: file, Language: "go"}}
	for _, tc := range []struct {
		name                          string
		start, count                  int
		duplicate, exact, reverseMeta bool
	}{
		{name: "first1", count: 1},
		{name: "last1", start: n - 1, count: 1},
		{name: "first4", count: 4},
		{name: "last4", start: n - 4, count: 4},
		{name: "duplicateExact", count: n, duplicate: true, exact: true},
		{name: "duplicateProvider", count: n, duplicate: true},
		{name: "duplicateReverseMeta", count: n, duplicate: true, reverseMeta: true},
	} {
		var carried, base []*graph.Edge
		for i := range n {
			site := i
			if tc.duplicate {
				site = 0
			}
			e := graph.Edge{From: nodes[0].ID, To: fmt.Sprintf("repo/helper.go::Help%d", site), Kind: graph.EdgeCalls, FilePath: file, Line: site + 1}
			below := e
			if tc.reverseMeta {
				e.Meta = map[string]any{"slot": i}
				below.Meta = map[string]any{"slot": n - 1 - i}
			}
			if tc.exact {
				semantic.ConfirmEdge(&e, "go-types")
			}
			carried = append(carried, &e)
			if i >= tc.start && i < tc.start+tc.count {
				semantic.ConfirmEdge(&below, "go-types")
			}
			base = append(base, &below)
		}
		b.Run("matchesBase/"+tc.name, func(b *testing.B) {
			p := newBuilderPathPayload(nodes, carried[tc.start:tc.start+tc.count], map[string]struct{}{file: {}})
			out := map[string][]*graph.Edge{nodes[0].ID: base}
			if !tc.duplicate {
				out[nodes[0].ID] = carried // exact hits at the selected positions
			}
			b.ReportAllocs()
			for b.Loop() {
				// Extra non-provider rows in a sparse base force retention.
				if p.matchesBase(file, nodes, out, nil, nil) != tc.duplicate {
					b.Fatal("wrong withdrawal")
				}
			}
		})
		b.Run("semanticCarryOver/"+tc.name, func(b *testing.B) {
			p := newBuilderPathPayload(nodes, carried, map[string]struct{}{file: {}})
			out := map[string][]*graph.Edge{nodes[0].ID: base}
			want := tc.count
			if tc.exact {
				want = 0
			}
			b.ReportAllocs()
			for b.Loop() {
				r, a, _ := p.semanticCarryOver(file, nodes, out, nil, nil)
				if len(r) != want || len(a) != want {
					b.Fatal("wrong replacement count")
				}
			}
		})
	}
}

func BenchmarkBuilderProviderEdges(b *testing.B) {
	for _, n := range []int{8, 128, 256} {
		b.Run(fmt.Sprintf("matchesBase/%d", n), func(b *testing.B) {
			p, nodes, out := denseProviderCalls(n)
			b.ReportAllocs()
			for b.Loop() {
				if !p.matchesBase(nodes[0].FilePath, nodes, out, nil, nil) {
					b.Fatal("matching provider edges must be served from below")
				}
			}
		})
		b.Run(fmt.Sprintf("semanticCarryOver/%d", n), func(b *testing.B) {
			p, nodes, out := denseProviderCalls(n)
			b.ReportAllocs()
			for b.Loop() {
				replaced, added, _ := p.semanticCarryOver(nodes[0].FilePath, nodes, out, nil, nil)
				if len(replaced) != n || len(added) != n {
					b.Fatal("incomplete semantic carry-over")
				}
			}
		})
	}
}
