//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
)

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
