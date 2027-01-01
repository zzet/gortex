//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

func TestFacadeVerifyRustConditionReturn(t *testing.T) {
	file, err := languages.NewRustExtractor().Extract("lib.rs", []byte(`fn allowed() -> bool { true }
fn run() { if crate::allowed() {} }`))
	require.NoError(t, err)
	defer file.Tree.Release()
	g := graph.New()
	g.AddBatch(file.Nodes, file.Edges)
	resolver.ResolveRustScopeCalls(g)
	req := makeReq("change", map[string]any{
		"operation": "verify", "source": map[string]any{"changes": []map[string]any{{
			"symbol_id": "lib.rs::allowed", "new_signature": "fn allowed() -> Result<bool, String>",
		}}},
		"output": map[string]any{"compact": true},
	})
	res, err := gateServer(t, g).handleFacade(t.Context(), "change", req)
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	text := compactWitnessPayload(t, res)
	require.Contains(t, text, "return_usage lib.rs::allowed call_sites:1 condition:1")
	require.Contains(t, text, "verify_v1\tfalse\t1\t0\t1\t0\n")
	require.Contains(t, text, "violation\t\"caller_mismatch\"\t\"lib.rs::run\"")
}

func TestFacadeVerifyRustCallerCoverage(t *testing.T) {
	const known = "lib.rs::Book.decide"
	const missing = "tests/common.rs::scenario"
	g := graph.New()
	for _, id := range []string{known, missing} {
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Language: "rust", Meta: map[string]any{"signature": "fn decide()"}})
	}
	g.AddNode(&graph.Node{ID: "caller", Kind: graph.KindFunction})
	g.AddEdge(&graph.Edge{From: "caller", To: known, Kind: graph.EdgeCalls})
	for origin, kind := range map[string]graph.EdgeKind{
		graph.OriginSpeculative: graph.EdgeCalls,
		graph.OriginTextMatched: graph.EdgeCalls,
		graph.OriginASTResolved: graph.EdgeReferences,
	} {
		g.AddNode(&graph.Node{ID: origin, Kind: graph.KindFunction})
		g.AddEdge(&graph.Edge{From: origin, To: missing, Kind: kind, Origin: origin})
	}
	srv := gateServer(t, g)
	verify := func(compact bool, ids ...string) string {
		t.Helper()
		var changes []map[string]any
		for _, id := range ids {
			changes = append(changes, map[string]any{"symbol_id": id, "new_signature": "fn decide(n: u8)"})
		}
		req := makeReq("change", map[string]any{
			"operation": "verify", "source": map[string]any{"changes": changes},
			"output": map[string]any{"format": "json", "compact": compact},
		})
		res, err := srv.handleFacade(t.Context(), "change", req)
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		return compactWitnessPayload(t, res)
	}
	var r analysis.VerifyResult
	require.NoError(t, json.Unmarshal([]byte(verify(false, missing)), &r))
	require.False(t, r.Clean)
	require.True(t, r.CallersLowerBound)
	require.Zero(t, r.CheckedCallers)
	require.Empty(t, r.ReturnUsage)
	require.Empty(t, r.Violations)
	require.Len(t, r.Errors, 1)
	require.Contains(t, r.Errors[0], missing)

	// The first change's caller cannot certify the second one.
	text := verify(true, known, missing)
	require.Contains(t, text, "verify_v1\tfalse\t1\t0\t1\t1\n")
	require.Contains(t, text, "callers_lower_bound\ttrue\n")
	require.Contains(t, text, r.Errors[0])
	require.Contains(t, verify(true, known), "callers_lower_bound\ttrue\n")
}

func TestVerifyRustExternalTrait(t *testing.T) {
	const source = `use std::fmt;
struct X;
impl fmt::Display for X {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result { todo!() }
}
impl Drop for X { fn drop(&mut self) {} }
impl From<u8> for X { fn from(_: u8) -> Self { X } }
impl Iterator for X {
    type Item = u8;
    fn next(&mut self) -> Option<Self::Item> { None }
}
impl serde::Serialize for X {
    fn serialize<S: serde::Serializer>(&self, s: S) -> Result<S::Ok, S::Error> { todo!() }
}`
	file, err := languages.NewRustExtractor().Extract("lib.rs", []byte(source))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(file.Nodes, file.Edges)
	resolver.ResolveRustScopeCalls(g)
	srv := gateServer(t, g)
	ctx := t.Context()

	// PR review echoes the indexed signature even for a body-only change.
	var changed []analysis.ChangedSymbol
	for _, name := range []string{"fmt", "drop", "from", "next", "serialize"} {
		changed = append(changed, analysis.ChangedSymbol{ID: "lib.rs::X." + name})
	}
	pre := precomputePRReviewVerify(g, srv.engineFor(ctx), changed)
	require.Len(t, pre.bySymbol, len(changed))
	result, gate := assemblePRReviewVerify(pre, changed)
	require.Equal(t, prReviewPass, gate.Status, gate.Detail)
	require.True(t, result.Clean, "%+v", result)

	const id = "lib.rs::X.fmt"
	check := func(proposal string) *changeCheck {
		match := analysis.CompareSignature(g, g.GetNode(id), proposal)
		return srv.changeCheckFor(ctx, g, id, proposal, match, changeWitness{}, true, nil, &changeWork{})
	}
	unchanged := check("fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result")
	require.Equal(t, changeCompatible, unchanged.State, unchanged.Detail)
	require.True(t, unchanged.Complete)
	modified := check("fn fmt(&self, out: &fmt::Formatter<'_>) -> fmt::Result")
	require.Equal(t, changeUnverified, modified.State)
	require.Contains(t, modified.Detail, "unresolved Rust trait override Display.fmt")
}

func TestChangeSessionRustTraitMove(t *testing.T) {
	const source = `trait Gate { fn ready(&self) -> bool; }
struct Book;
impl Book { fn ready(&self) -> u8 { 1 } }
fn run(book: &Book) -> u8 { book.ready() }`
	file, err := languages.NewRustExtractor().Extract("lib.rs", []byte(source))
	require.NoError(t, err)
	defer file.Tree.Release()
	g := graph.New()
	g.AddBatch(file.Nodes, file.Edges)
	resolver.ResolveRustScopeCalls(g)

	// The parameters still match. Only verification against the proposed
	// trait can catch that the implementation returns the wrong type.
	const id = "lib.rs::Book.ready"
	const proposal = "impl Gate for Book { fn ready(&self) -> u8 { 1 } }"
	match := analysis.CompareSignature(g, g.GetNode(id), proposal)
	check := gateServer(t, g).changeCheckFor(t.Context(), g, id, proposal, match, changeWitness{}, true, nil, &changeWork{})
	require.Equal(t, changeIncompatible, check.State, check.Detail)
	require.Len(t, check.Sites, 1)
	require.Equal(t, "interface_violation", check.Sites[0].Kind)
	require.Equal(t, "lib.rs::Gate.ready", check.Sites[0].SymbolID)
}

func TestChangeSessionRustShape(t *testing.T) {
	const id = "src/lib.rs::Event"
	const old = "enum Event { Stop, Wait }"
	const proposed = "enum Event { Wait }"
	index := func(decl string) *graph.Graph {
		t.Helper()
		file, err := languages.NewRustExtractor().Extract("src/lib.rs", []byte(decl+"\nfn stop() -> Event { Event::Stop }"))
		require.NoError(t, err)
		if file.Tree != nil {
			defer file.Tree.Close()
		}
		g := graph.New()
		g.AddBatch(file.Nodes, file.Edges)
		resolver.ResolveRustScopeCalls(g)
		return g
	}
	g := index(old)
	run := changeRun{s: gateServer(t, g), st: &changeState{}, reader: g, tree: &changeObservation{}}
	proposal := changeProposal{Target: changeTarget{ID: id, File: "src/lib.rs"}, Signature: proposed}
	proposal.ShapeHash, _ = g.GetNode(id).Meta["rust_decl_hash"].(string)
	run.checkProposal(t.Context(), &proposal, true, nil)
	require.Equal(t, changeIncompatible, proposal.Check.State)
	require.Contains(t, proposal.Check.Detail, "relations.references")
	require.False(t, proposal.Check.Complete)
	require.Len(t, proposal.Check.Sites, 1)
	require.Equal(t, "src/lib.rs::stop", proposal.Check.Sites[0].SymbolID)

	// The removed variant is no longer resolvable. That must not erase the
	// predicted conflict or convert the now-identical proposal to a pass.
	run.files = []changeFile{}
	run.reader = index(proposed)
	_, _, ok := run.checkProposal(t.Context(), &proposal, true, map[string]bool{"src/lib.rs": true})
	require.False(t, ok)
	require.Equal(t, "matches", proposal.Outcome)
	require.Equal(t, changeIncompatible, proposal.Check.State)
	require.Len(t, proposal.Unconfirmed, 1)
}

func TestFacadeVerifyRustUnknown(t *testing.T) {
	const id = "lib.rs::first"
	const other = "lib.rs::second"
	const caller = "lib.rs::caller"
	g := graph.New()
	g.AddNode(&graph.Node{ID: caller, Name: "caller", FilePath: "lib.rs", Kind: graph.KindFunction})
	for _, target := range []string{id, other} {
		g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, FilePath: "lib.rs", Language: "rust", Meta: map[string]any{"signature": "fn f(x: T)"}})
		g.AddEdge(&graph.Edge{From: caller, To: target, Kind: graph.EdgeCalls, Meta: map[string]any{graph.MetaReturnUsage: graph.ReturnUsageAssigned}})
	}
	srv := gateServer(t, g)
	changes := []map[string]any{{"symbol_id": id, "new_signature": "pub(super) fn first(x: Result<T,"}}
	call := func(compact bool) string {
		t.Helper()
		req := makeReq("change", map[string]any{
			"operation": "verify", "source": map[string]any{"changes": changes},
			"output": map[string]any{"format": "json", "compact": compact},
		})
		res, err := srv.handleFacade(t.Context(), "change", req)
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		return compactWitnessPayload(t, res)
	}
	var r analysis.VerifyResult
	require.NoError(t, json.Unmarshal([]byte(call(false)), &r))
	require.False(t, r.Clean)
	require.Empty(t, r.Violations)
	require.Len(t, r.Errors, 1)
	require.Contains(t, r.Errors[0], id)
	require.Contains(t, r.Errors[0], "arity unknown")
	require.Equal(t, prReviewWarn, prReviewVerifyGate(&r).Status)
	text := call(true)
	require.Contains(t, text, "verify_v1\tfalse\t1\t0\t0\t1\n")
	require.Contains(t, text, "error\t\""+r.Errors[0]+"\"")
	require.NotContains(t, text, "violation\t")
	require.Contains(t, text, "return_usage "+id+" call_sites:1 assigned:1")

	changes = append(changes, map[string]any{"symbol_id": other, "new_signature": "fn second()"})
	var batch analysis.VerifyResult
	require.NoError(t, json.Unmarshal([]byte(call(false)), &batch))
	require.Equal(t, r.Errors, batch.Errors)
	require.Len(t, batch.Violations, 1)
	require.Equal(t, caller, batch.Violations[0].SymbolID)
	require.Contains(t, batch.Violations[0].Description, "parameter count changed from 1 to 0 in "+other)
}
