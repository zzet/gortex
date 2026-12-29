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

func proposalsFacadeGraph(t *testing.T) *graph.Graph {
	t.Helper()
	extracted, err := languages.NewRustExtractor().Extract("lib.rs", []byte(`
struct Book { title: u8 }
impl Book {
    fn decide(&self, n: u8) -> bool { n > 0 }
}
fn caller(b: Book) -> bool { b.decide(3) }
`))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(extracted.Nodes, extracted.Edges)
	resolver.ResolveRustScopeCalls(g)
	require.NotNil(t, g.GetNode("lib.rs::Book.decide"))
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

// The facade change/verify user and the direct verify_change tool see the
// same mixed batch: one indexed violation, two new declarations checked,
// and one malformed proposal reported unverified in JSON and compact form.
func TestFacadeVerifyRustProposedDeclarations(t *testing.T) {
	srv := gateServer(t, proposalsFacadeGraph(t))
	changes := []map[string]any{
		{"symbol_id": "lib.rs::Book.decide", "new_signature": "fn decide(&self, n: u8, extra: u8) -> bool"},
		{"symbol_id": "lib.rs::fetch", "new_signature": "pub async fn fetch(id: u8) -> bool"},
		{"symbol_id": "lib.rs::Book.describe", "new_signature": "fn describe(&self, loud: bool) -> u8"},
		{"symbol_id": "lib.rs::broken", "new_signature": "pub async fn broken("},
	}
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
	require.Equal(t, 1, r.CheckedCallers)
	require.Len(t, r.Violations, 1)
	require.Equal(t, "lib.rs::caller", r.Violations[0].SymbolID)
	require.Len(t, r.Items, 4)
	require.Equal(t, analysis.VerifyStatusViolation, r.Items[0].Status)
	require.Equal(t, analysis.VerifyStatusChecked, r.Items[1].Status)
	require.Equal(t, analysis.VerifyStatusChecked, r.Items[2].Status)
	require.Equal(t, analysis.VerifyStatusUnverified, r.Items[3].Status)
	require.Contains(t, r.Items[1].Evidence, "async function fetch")
	require.Contains(t, r.Items[2].Evidence, "method Book.describe")
	require.Contains(t, r.Items[3].Evidence, "signature invalid")

	text := call(true)
	require.Contains(t, text, "verify_v1\tfalse\t1\t0\t1\t1\n")
	require.Contains(t, text, "item\t0\t\"violation\"\t\"lib.rs::Book.decide\"\t1\t0\t1\t0\t")
	require.Contains(t, text, "item\t1\t\"checked\"\t\"lib.rs::fetch\"\t0\t0\t0\t0\t\"new async function fetch")
	require.Contains(t, text, "item\t2\t\"checked\"\t\"lib.rs::Book.describe\"")
	require.Contains(t, text, "item\t3\t\"unverified\"\t\"lib.rs::broken\"\t0\t0\t0\t1\t")

	// A single indexed change keeps the established compact output, while
	// a single proposed declaration still carries its item evidence.
	single := func(change map[string]any) string {
		t.Helper()
		req := makeReq("change", map[string]any{
			"operation": "verify", "source": map[string]any{"changes": []map[string]any{change}},
			"output": map[string]any{"format": "json", "compact": true},
		})
		res, err := srv.handleFacade(t.Context(), "change", req)
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		return compactWitnessPayload(t, res)
	}
	require.NotContains(t, single(changes[0]), "\nitem\t")
	require.Contains(t, single(changes[1]), "item\t0\t\"checked\"\t\"lib.rs::fetch\"")

	// The direct tool keeps the same per-item contract in compact output.
	raw, err := json.Marshal(changes)
	require.NoError(t, err)
	res, err := srv.handleVerifyChange(t.Context(), makeReq("verify_change", map[string]any{
		"changes": string(raw), "compact": true,
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	direct := toolResultText(res)
	require.Contains(t, direct, "item\t1\t\"checked\"\t\"lib.rs::fetch\"")
	require.Contains(t, direct, "item\t3\t\"unverified\"\t\"lib.rs::broken\"")
}
