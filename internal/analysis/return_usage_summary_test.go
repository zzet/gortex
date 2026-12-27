package analysis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// buildReturnUsageGraph wires a target function with three classified
// call sites and one the extractor left unstamped.
func buildReturnUsageGraph(t *testing.T) (*graph.Graph, string) {
	t.Helper()
	g := graph.New()
	targetID := "pkg/t.go::Target"
	g.AddNode(&graph.Node{
		ID: targetID, Kind: graph.KindFunction, Name: "Target",
		FilePath: "pkg/t.go", StartLine: 1,
		Meta: map[string]any{"signature": "func() error"},
	})
	for i, usage := range []string{
		graph.ReturnUsageDiscarded,
		graph.ReturnUsageDiscarded,
		graph.ReturnUsageAssigned,
		"", // unclassified site
	} {
		callerID := "pkg/c.go::caller" + string(rune('A'+i))
		g.AddNode(&graph.Node{
			ID: callerID, Kind: graph.KindFunction, Name: "caller",
			FilePath: "pkg/c.go", StartLine: 10 * (i + 1),
		})
		e := &graph.Edge{
			From: callerID, To: targetID, Kind: graph.EdgeCalls,
			FilePath: "pkg/c.go", Line: 10*(i+1) + 1,
		}
		if usage != "" {
			e.Meta = map[string]any{graph.MetaReturnUsage: usage}
		}
		g.AddEdge(e)
	}
	return g, targetID
}

func TestVerifyChanges_RustReturnConsumers(t *testing.T) {
	const pairs = "impl Iterator<Item = (u8, u16)> { [(1, 2)].into_iter() }"
	const pair = "(u8, u16) { (1, 2) }"
	const triples = "impl Iterator<Item = (u8, u16, bool)>"
	const wider = "impl Iterator<Item = (u32, u16)>"
	for _, tc := range []struct {
		name, before, after, body, mismatch string
		incomplete                          bool
	}{
		{"tuple", pair, "(u8, u16, bool)", "let (x, _) = crate::values();", "return tuple arity changed from 2 to 3", false},
		{"blank tuple", pair, "u8", "let (_, _) = crate::values();", "2-element tuple pattern", false},
		{"typed tuple", pair, "(u8, u32)", "let (x, y): (u8, u16) = crate::values();", "explicit annotation", false},
		{"untyped tuple", pair, "(u8, u32)", "let (x, y) = crate::values();", "", true},
		{"tuple rest", pair, "(u8, u16, bool)", "let (x, ..) = crate::values();", "", true},
		{"same tuple", pair, "(u8, /* slot */ u16)", "let (x, y) = crate::values();", "", false},
		{"discarded", pair, "u8", "let _ = crate::values();", "", false},
		{"plain binding", pair, "u8", "let p = crate::values();", "", true},
		{"for", pairs, triples, "for (x, y) in crate::values() {}", "iterator item consumed by for tuple arity changed from 2 to 3", false},
		{"closure", pairs, triples, "let _ = crate::values().map(|(x, y)| x);", "consumed by map tuple arity changed", false},
		{"next", pairs, triples, "if let Some((x, y)) = crate::values().next() {}", "consumed by next tuple arity changed", false},
		{"collect", pairs, wider, "let _ = crate::values().collect::<Vec<(u8, u16)>>();", "explicit annotation", false},
		{"inferred collect", pairs, wider, "let _ = crate::values().collect::<Vec<_>>();", "", true},
		{"unknown callback", pairs, wider, "let _ = crate::values().map(std::hint::black_box);", "", true},
		{"unknown consumer", pairs, triples, "std::hint::black_box(crate::values());", "", true},
		{"borrowed closure", "Vec<(u8, u16)> { vec![(1, 2)] }", "Vec<(u8, u16, bool)>", "let _ = crate::values().iter().map(|(x, y)| x);", "consumed by iter tuple arity changed", false},
		{"into iterator", pairs, triples, "for (x, y) in crate::values().into_iter() {}", "consumed by into_iter tuple arity changed", false},
		{"lost iterator", pairs, "Vec<(u8, u16)>", "let _ = crate::values().map(|(x, y)| x);", "requires an Iterator return", false},
		{"still iterable", pairs, "Vec<(u8, u16)>", "for (x, y) in crate::values() {}", "", false},
		{"count", pairs, triples, "let _ = crate::values().count();", "", false},
		{"same item", pairs, "impl Iterator<Item=(u8,u16)> + Send", "let _ = crate::values().map(|(x, y)| x);", "", false},
		{"same signature", pairs, "impl Iterator<Item=(u8, /* slot */ u16)>", "std::hint::black_box(crate::values());", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const prefix = "fn values() -> "
			g := rustTraitGraph(t, map[string]string{
				"lib.rs": prefix + tc.before + "\nfn run() {\n    " + tc.body + "\n}",
			})
			r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: "lib.rs::values", NewSignature: prefix + tc.after}})
			require.Equal(t, 1, r.CheckedCallers)
			require.Equal(t, !tc.incomplete && tc.mismatch == "", r.Clean, "%+v", r)
			if tc.incomplete {
				require.Len(t, r.Errors, 1)
				require.Contains(t, r.Errors[0], "Rust return verification incomplete")
				require.Contains(t, r.Errors[0], "lib.rs::run:3")
			} else {
				require.Empty(t, r.Errors)
			}
			if tc.mismatch == "" {
				require.Empty(t, r.Violations)
				return
			}
			require.Len(t, r.Violations, 1)
			v := r.Violations[0]
			require.Equal(t, "caller_mismatch", v.Kind)
			require.Equal(t, "lib.rs::run", v.SymbolID)
			require.Equal(t, 3, v.Line)
			require.Contains(t, v.Description, tc.mismatch)
		})
	}
}

func TestVerifyChanges_RustReturnMissingEvidence(t *testing.T) {
	g, id := indexedRustCallee(t, "fn values() -> impl Iterator<Item = (u8, u16)> { [(1, 2)].into_iter() }", "values")
	r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: "fn values() -> impl Iterator<Item = u8>"}})
	require.False(t, r.Clean)
	require.Empty(t, r.Violations)
	require.Len(t, r.Errors, 1)
	require.Contains(t, r.Errors[0], "unclassified consumer type unresolved")
}

func TestVerifyChanges_ReturnUsageSummary(t *testing.T) {
	g, targetID := buildReturnUsageGraph(t)
	engine := query.NewEngine(g)

	result := VerifyChanges(g, engine, []SignatureChange{
		{SymbolID: targetID, NewSignature: "func() (int, error)"},
	})

	require.Len(t, result.ReturnUsage, 1)
	ru := result.ReturnUsage[0]
	assert.Equal(t, targetID, ru.SymbolID)
	assert.Equal(t, 4, ru.CallSites)
	assert.Equal(t, 2, ru.Counts[graph.ReturnUsageDiscarded])
	assert.Equal(t, 1, ru.Counts[graph.ReturnUsageAssigned])
	assert.Equal(t, 1, ru.Unclassified)
}

// Speculative dispatch edges are hidden by default on every read
// surface (find_usages and the rest), so the return-usage distribution
// must not count them either — otherwise verify_change disagrees with
// the call sites a user actually sees.
func TestVerifyChanges_ReturnUsageSkipsSpeculative(t *testing.T) {
	g := graph.New()
	targetID := "pkg/t.go::Target"
	g.AddNode(&graph.Node{
		ID: targetID, Kind: graph.KindFunction, Name: "Target",
		FilePath: "pkg/t.go", StartLine: 1,
		Meta: map[string]any{"signature": "func() error"},
	})
	// One concrete (visible) assigned call site.
	g.AddNode(&graph.Node{
		ID: "pkg/c.go::real", Kind: graph.KindFunction, Name: "real", FilePath: "pkg/c.go", StartLine: 10,
	})
	g.AddEdge(&graph.Edge{
		From: "pkg/c.go::real", To: targetID, Kind: graph.EdgeCalls,
		FilePath: "pkg/c.go", Line: 11,
		Meta: map[string]any{graph.MetaReturnUsage: graph.ReturnUsageAssigned},
	})
	// One speculative dispatch call site — hidden from read surfaces by
	// default, so it must not appear in the distribution.
	g.AddNode(&graph.Node{
		ID: "pkg/c.go::spec", Kind: graph.KindFunction, Name: "spec", FilePath: "pkg/c.go", StartLine: 20,
	})
	g.AddEdge(&graph.Edge{
		From: "pkg/c.go::spec", To: targetID, Kind: graph.EdgeCalls,
		FilePath: "pkg/c.go", Line: 21, Origin: graph.OriginSpeculative,
		Meta: map[string]any{
			graph.MetaReturnUsage: graph.ReturnUsageDiscarded,
			graph.MetaSpeculative: true,
		},
	})
	// Federated Go edges can retain their origin but lose the Meta flag.
	g.AddNode(&graph.Node{ID: "pkg/c.go::remote", Kind: graph.KindFunction, Language: "go"})
	g.AddEdge(&graph.Edge{
		From: "pkg/c.go::remote", To: targetID, Kind: graph.EdgeCalls,
		FilePath: "pkg/c.go", Line: 31, Origin: graph.OriginSpeculative,
	})
	engine := query.NewEngine(g)

	result := VerifyChanges(g, engine, []SignatureChange{
		{SymbolID: targetID, NewSignature: "func() (int, error)"},
	})

	require.Len(t, result.ReturnUsage, 1)
	ru := result.ReturnUsage[0]
	assert.Equal(t, 1, ru.CallSites, "speculative call site must not be counted")
	assert.Equal(t, 1, ru.Counts[graph.ReturnUsageAssigned])
	assert.Zero(t, ru.Counts[graph.ReturnUsageDiscarded], "speculative discarded site must be excluded")
	assert.Zero(t, ru.Unclassified)
}

// A non-callable symbol must not produce a distribution: return-usage
// only means something for function/method return values.
func TestVerifyChanges_ReturnUsageSkipsNonFunctions(t *testing.T) {
	g := graph.New()
	typeID := "pkg/t.go::Config"
	g.AddNode(&graph.Node{
		ID: typeID, Kind: graph.KindType, Name: "Config", FilePath: "pkg/t.go",
	})
	g.AddNode(&graph.Node{
		ID: "pkg/c.go::user", Kind: graph.KindFunction, Name: "user", FilePath: "pkg/c.go",
	})
	g.AddEdge(&graph.Edge{
		From: "pkg/c.go::user", To: typeID, Kind: graph.EdgeReferences,
		FilePath: "pkg/c.go", Line: 4,
	})
	engine := query.NewEngine(g)

	result := VerifyChanges(g, engine, []SignatureChange{
		{SymbolID: typeID, NewSignature: "struct{}"},
	})
	assert.Empty(t, result.ReturnUsage)
}

// A function nobody calls reports no distribution rather than an empty
// one — there is nothing to break.
func TestVerifyChanges_ReturnUsageSkipsUncalled(t *testing.T) {
	g := graph.New()
	fnID := "pkg/t.go::Lonely"
	g.AddNode(&graph.Node{
		ID: fnID, Kind: graph.KindFunction, Name: "Lonely", FilePath: "pkg/t.go",
		Meta: map[string]any{"signature": "func()"},
	})
	engine := query.NewEngine(g)

	result := VerifyChanges(g, engine, []SignatureChange{
		{SymbolID: fnID, NewSignature: "func() error"},
	})
	assert.Empty(t, result.ReturnUsage)
}
