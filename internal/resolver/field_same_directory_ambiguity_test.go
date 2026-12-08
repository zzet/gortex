package resolver

import (
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// sameDirectoryFieldGraph has two Go types in src with a field Lane each, a
// field Pair on two Go types after one with no language, a
// Go field Only beside a rival in another directory, the same Lane shape in
// TypeScript, and a Go method named Lane.
func sameDirectoryFieldGraph() *graph.Graph {
	field := func(id, name, file, lang, receiver string) *graph.Node {
		return &graph.Node{ID: id, Name: name, Kind: graph.KindField, FilePath: file, Language: lang,
			Meta: map[string]any{"receiver": receiver}}
	}
	g := graph.New()
	g.AddBatch([]*graph.Node{
		field("src/gen.go::Gen.Pair", "Pair", "src/gen.go", "", "Gen"),
		field("src/evidence.go::Evidence.Pair", "Pair", "src/evidence.go", "go", "Evidence"),
		field("src/config.go::Config.Pair", "Pair", "src/config.go", "go", "Config"),
		{ID: "src/use.go::caller", Name: "caller", Kind: graph.KindFunction, FilePath: "src/use.go", Language: "go"},
		{ID: "src/use.go::Config.method", Name: "method", Kind: graph.KindMethod, FilePath: "src/use.go", Language: "go",
			Meta: map[string]any{"receiver": "Config"}},
		{ID: "src/use.ts::caller", Name: "caller", Kind: graph.KindFunction, FilePath: "src/use.ts", Language: "typescript"},
		field("src/evidence.go::Evidence.Lane", "Lane", "src/evidence.go", "go", "Evidence"),
		field("src/config.go::Config.Lane", "Lane", "src/config.go", "go", "Config"),
		field("src/config.go::Config.Only", "Only", "src/config.go", "go", "Config"),
		field("other/x.go::X.Only", "Only", "other/x.go", "go", "X"),
		field("src/evidence.ts::Evidence.Lane", "Lane", "src/evidence.ts", "typescript", "Evidence"),
		field("src/config.ts::Config.Lane", "Lane", "src/config.ts", "typescript", "Config"),
		{ID: "src/thing.go::Thing.Lane", Name: "Lane", Kind: graph.KindMethod, FilePath: "src/thing.go", Language: "go",
			Meta: map[string]any{"receiver": "Thing"}},
	}, nil)
	return g
}

// A Go field read or write whose receiver type is unknown, from a caller with
// no receiver of its own, reaches the same-directory fallback. With one field
// of that name there it binds as before; with two it stays unresolved, and it
// does not fall through to the same-named method. Exact-receiver,
// caller-receiver and other-language bindings are unchanged.
func TestSameDirectoryFieldFallbackRefusesAnAmbiguousGoOwner(t *testing.T) {
	for _, tc := range []struct {
		name, from, to, file, receiver string
		kind                           graph.EdgeKind
		want                           []string // allowed targets; one entry pins it
		confidence                     float64
		resolved, unresolved           int
	}{
		{name: "ambiguous read stays unresolved", from: "src/use.go::caller", to: "unresolved::*.Lane", file: "src/use.go",
			kind: graph.EdgeReads, want: []string{"unresolved::*.Lane"}, unresolved: 1},
		{name: "ambiguous write stays unresolved", from: "src/use.go::caller", to: "unresolved::*.Lane", file: "src/use.go",
			kind: graph.EdgeWrites, want: []string{"unresolved::*.Lane"}, unresolved: 1},
		{name: "a field with no language does not hide a Go pair", from: "src/use.go::caller", to: "unresolved::*.Pair", file: "src/use.go",
			kind: graph.EdgeReads, want: []string{"unresolved::*.Pair"}, unresolved: 1},
		{name: "unique same-directory field", from: "src/use.go::caller", to: "unresolved::*.Only", file: "src/use.go",
			kind: graph.EdgeReads, want: []string{"src/config.go::Config.Only"}, confidence: 0.6, resolved: 1},
		{name: "exact receiver", from: "src/use.go::caller", to: "unresolved::*.Lane", file: "src/use.go", receiver: "Config",
			kind: graph.EdgeReads, want: []string{"src/config.go::Config.Lane"}, confidence: 0.95, resolved: 1},
		{name: "caller receiver", from: "src/use.go::Config.method", to: "unresolved::*.Lane", file: "src/use.go",
			kind: graph.EdgeReads, want: []string{"src/config.go::Config.Lane"}, confidence: 0.85, resolved: 1},
		{name: "other language keeps the first same-directory field", from: "src/use.ts::caller", to: "unresolved::*.Lane", file: "src/use.ts",
			kind: graph.EdgeReads, want: []string{"src/evidence.ts::Evidence.Lane", "src/config.ts::Config.Lane"}, confidence: 0.6, resolved: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := sameDirectoryFieldGraph()
			edge := &graph.Edge{From: tc.from, To: tc.to, Kind: tc.kind, FilePath: tc.file, Line: 3}
			if tc.receiver != "" {
				edge.Meta = map[string]any{"receiver_type": tc.receiver}
			}
			g.AddEdge(edge)
			stats := &ResolveStats{}
			New(g).resolveEdge(edge, stats)
			if !slices.Contains(tc.want, edge.To) {
				t.Fatalf("target %q, want one of %v", edge.To, tc.want)
			}
			if edge.Kind != tc.kind {
				t.Fatalf("kind %s, want %s: the edge fell through to method resolution", edge.Kind, tc.kind)
			}
			if tc.resolved == 1 && edge.Confidence != tc.confidence {
				t.Fatalf("confidence %v, want %v", edge.Confidence, tc.confidence)
			}
			if stats.Resolved != tc.resolved || stats.Unresolved != tc.unresolved {
				t.Fatalf("resolved=%d unresolved=%d, want %d and %d", stats.Resolved, stats.Unresolved, tc.resolved, tc.unresolved)
			}
		})
	}
}

// With two same-directory Go fields but a known receiver type, the fallback
// defers to method resolution, which binds the receiver's same-named method.
func TestSameDirectoryFieldFallbackDefersToMethodWhenReceiverKnown(t *testing.T) {
	g := sameDirectoryFieldGraph()
	edge := &graph.Edge{From: "src/use.go::caller", To: "unresolved::*.Lane", Kind: graph.EdgeReads,
		FilePath: "src/use.go", Line: 3, Meta: map[string]any{"receiver_type": "Thing"}}
	g.AddEdge(edge)
	New(g).resolveEdge(edge, &ResolveStats{})
	if edge.To != "src/thing.go::Thing.Lane" {
		t.Fatalf("target %q, want the receiver's method", edge.To)
	}
}
