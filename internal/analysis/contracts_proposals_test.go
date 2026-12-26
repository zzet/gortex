package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/resolver"
)

const proposalsSource = `
struct Book { title: u8 }
trait Handler { fn handle(&self); }
impl Book {
    fn decide(&self, n: u8) -> bool { n > 0 }
}
fn caller(b: Book) -> bool { b.decide(3) }
`

func proposalsGraph(t *testing.T) *graph.Graph {
	t.Helper()
	extracted, err := languages.NewRustExtractor().Extract("lib.rs", []byte(proposalsSource))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(extracted.Nodes, extracted.Edges)
	resolver.ResolveRustScopeCalls(g)
	require.NotNil(t, g.GetNode("lib.rs::Book.decide"))
	require.NotNil(t, g.GetNode("lib.rs::Book"))
	require.NotNil(t, g.GetNode("lib.rs::Handler"))
	// The indexed caller edge is resolver output; pin one real call
	// explicitly so the indexed item's count does not depend on dispatch
	// resolution for a typed receiver.
	found := false
	for _, e := range g.GetInEdges("lib.rs::Book.decide") {
		if e.Kind == graph.EdgeCalls && e.From == "lib.rs::caller" {
			found = true
		}
	}
	if !found {
		g.AddEdge(&graph.Edge{From: "lib.rs::caller", To: "lib.rs::Book.decide", Kind: graph.EdgeCalls})
	}
	return g
}

// A mixed batch keeps one item per input, in order, duplicates included:
// the indexed violation, two new async declarations and a new method are
// checked against real indexed evidence, while malformed, wrong-owner and
// otherwise unprovable proposals stay unverified instead of clean.
func TestVerifyChanges_RustProposedNewDeclarations(t *testing.T) {
	g := proposalsGraph(t)
	changes := []SignatureChange{
		{SymbolID: "lib.rs::Book.decide", NewSignature: "fn decide(&self, n: u8, extra: u8) -> bool"},
		{SymbolID: "lib.rs::fetch", NewSignature: "pub async fn fetch(id: u8) -> bool"},
		{SymbolID: "lib.rs::load_all", NewSignature: "async fn load_all() -> u8"},
		{SymbolID: "lib.rs::Book.describe", NewSignature: "fn describe(&self, loud: bool) -> u8"},
		{SymbolID: "lib.rs::Book.decide", NewSignature: "fn decide(&self, n: u8, extra: u8) -> bool"},
		{SymbolID: "lib.rs::broken", NewSignature: "pub async fn broken("},
		{SymbolID: "lib.rs::Missing.describe", NewSignature: "fn describe(&self) -> u8"},
		{SymbolID: "lib.rs::orphan", NewSignature: "fn orphan(&self)"},
		{SymbolID: "lib.rs::fetch2", NewSignature: "async fn fetch(id: u8) -> bool"},
		{SymbolID: "lib.rs::Handler.reset", NewSignature: "fn reset(&self)"},
		{SymbolID: "other.rs::ghost", NewSignature: "fn ghost()"},
		{SymbolID: "nonexistent::Missing", NewSignature: "func(x int)"},
	}
	r := VerifyChanges(g, query.NewEngine(g), changes)

	require.False(t, r.Clean)
	require.Len(t, r.Items, len(changes))
	for i, item := range r.Items {
		require.Equal(t, i, item.Index)
		require.Equal(t, changes[i].SymbolID, item.SymbolID)
	}
	statuses := make([]string, len(r.Items))
	for i, item := range r.Items {
		statuses[i] = item.Status
	}
	require.Equal(t, []string{
		VerifyStatusViolation, VerifyStatusChecked, VerifyStatusChecked, VerifyStatusChecked,
		VerifyStatusViolation, VerifyStatusUnverified, VerifyStatusUnverified, VerifyStatusUnverified,
		VerifyStatusUnverified, VerifyStatusUnverified, VerifyStatusUnverified, VerifyStatusNotFound,
	}, statuses)

	// The indexed caller's violation is not lost, and the duplicated input
	// checks its caller again without duplicating the global violation.
	require.Equal(t, 2, r.CheckedCallers)
	require.Len(t, r.Violations, 1)
	require.Equal(t, "caller_mismatch", r.Violations[0].Kind)
	require.Equal(t, 1, r.Items[0].CheckedCallers)
	require.Equal(t, 1, r.Items[4].CheckedCallers)
	require.Equal(t, 1, r.Items[0].Violations)
	require.Equal(t, 1, r.Items[4].Violations)
	// The duplicated declaration still yields one global return-usage
	// summary (per-item rows above repeat, global lists do not).
	require.Len(t, r.ReturnUsage, 1)
	require.Equal(t, "lib.rs::Book.decide", r.ReturnUsage[0].SymbolID)

	// New declarations carry their own evidence and no invented callers.
	require.Contains(t, r.Items[1].Evidence, "new async function fetch")
	require.Contains(t, r.Items[1].Evidence, "no indexed callers")
	require.Contains(t, r.Items[2].Evidence, "new async function load_all")
	require.Contains(t, r.Items[3].Evidence, "new method Book.describe")
	require.Zero(t, r.Items[1].CheckedCallers)
	require.Empty(t, r.Items[1].Errors)
	require.True(t, r.CallersLowerBound)

	require.Contains(t, r.Items[5].Errors[0], "not a valid Rust function declaration")
	require.Contains(t, r.Items[6].Errors[0], "owner Missing is not an indexed Rust type")
	require.Contains(t, r.Items[7].Errors[0], "has a receiver but the symbol_id names no owner")
	require.Contains(t, r.Items[8].Errors[0], "signature names \"fetch\" but the symbol_id names \"fetch2\"")
	require.Contains(t, r.Items[9].Errors[0], "trait method on Handler cannot be checked")
	require.Contains(t, r.Items[10].Errors[0], "file other.rs is not indexed")
	require.Equal(t, "symbol not found: nonexistent::Missing", r.Items[11].Errors[0])

	require.Contains(t, r.Errors, r.Items[5].Errors[0])
	require.Contains(t, r.Errors, r.Items[11].Errors[0])
}

// A batch of only well-formed new declarations is clean per item, with the
// caller count still reported as a lower bound rather than proof that no
// unresolved dispatch exists.
func TestVerifyChanges_RustProposedOnlyBatch(t *testing.T) {
	g := proposalsGraph(t)
	r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{
		{SymbolID: "lib.rs::fetch", NewSignature: "pub async fn fetch(id: u8) -> bool"},
		{SymbolID: "lib.rs::Book.describe", NewSignature: "fn describe(&self, loud: bool) -> u8"},
	})
	require.True(t, r.Clean, "%+v", r)
	require.True(t, r.CallersLowerBound)
	require.Empty(t, r.Violations)
	require.Empty(t, r.Errors)
	require.Len(t, r.Items, 2)
	for _, item := range r.Items {
		require.Equal(t, VerifyStatusChecked, item.Status)
	}
}

// A generic impl's method lives under its instantiated owner segment, so a
// proposal naming the bare owner still collides with the indexed method.
func TestVerifyChanges_RustProposedCollisionGenericOwner(t *testing.T) {
	extracted, err := languages.NewRustExtractor().Extract("lib.rs", []byte(`
struct Replacer<M>(M);
impl<M> Replacer<M> {
    fn replace(&self, m: M) -> M { m }
}
`))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(extracted.Nodes, extracted.Edges)
	require.NotNil(t, g.GetNode("lib.rs::Replacer<M>.replace"))
	require.NotNil(t, g.GetNode("lib.rs::Replacer"))

	r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{
		{SymbolID: "lib.rs::Replacer.replace", NewSignature: "fn replace(&self, m: u8) -> u8"},
	})
	require.False(t, r.Clean, "%+v", r)
	require.Len(t, r.Items, 1)
	require.Equal(t, VerifyStatusViolation, r.Items[0].Status)
	require.Len(t, r.Violations, 1)
	require.Equal(t, "name_collision", r.Violations[0].Kind)
	require.Contains(t, r.Violations[0].Description, "lib.rs::Replacer<M>.replace")
	require.Contains(t, r.Items[0].Evidence, "collides with lib.rs::Replacer<M>.replace")
}
