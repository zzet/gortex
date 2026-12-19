//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func TestChangeImpactRejectsExplicitBindingsButKeepsTheFileCaller(t *testing.T) {
	s, _, _, _ := setupOverlayServer(t)
	const owner = "target.go::Target"
	const param = owner + "#param:p"
	const local = owner + "#local:x@+1"
	for id, kind := range map[string]graph.NodeKind{param: graph.KindParam, local: graph.KindLocal} {
		s.graph.AddNode(&graph.Node{ID: id, Kind: kind, Name: "binding", FilePath: "target.go"})
		s.graph.AddEdge(&graph.Edge{From: id, To: owner, Kind: graph.EdgeValueFlow})
	}
	for _, target := range []map[string]any{
		{"symbol": param},
		{"symbols": []any{owner, param, local}},
	} {
		res, err := s.handleFacade(t.Context(), "change", makeReq("change", map[string]any{
			"operation": "impact", "target": target, "output": map[string]any{"format": "json"},
		}))
		require.NoError(t, err)
		require.True(t, res.IsError, toolResultText(res))
		require.Contains(t, toolResultText(res), "unsupported_target")
		require.Contains(t, toolResultText(res), param)
		if target["symbols"] != nil {
			require.Contains(t, toolResultText(res), local)
		}
	}
	contract, err := s.handleChangeContract(t.Context(), makeReq("change_contract", map[string]any{
		"source": "symbols", "symbols": owner + "," + local,
	}))
	require.NoError(t, err)
	require.True(t, contract.IsError)
	require.Contains(t, toolResultText(contract), local)
	res := changeFileCall(t, s, "impact", "target.go", nil)
	require.False(t, res.IsError, toolResultText(res))
	require.Equal(t, float64(1), unmarshalResult(t, res)["total_affected"])
	require.Contains(t, toolResultText(res), "caller.go::Caller")
}

func TestChangeContractImpactGateCountsCallersNotBindingReferences(t *testing.T) {
	t.Setenv("GORTEX_RISK_GATE_MIN_CALLERS", "1")
	g := graph.New()
	const owner = "owner.go::Target"
	const binding = "owner.go::Target#local:result@+1"
	g.AddNode(&graph.Node{ID: owner, Name: "Target", Kind: graph.KindFunction, FilePath: "owner.go"})
	g.AddNode(&graph.Node{ID: binding, Name: "result", Kind: graph.KindLocal, FilePath: "owner.go"})
	g.AddEdge(&graph.Edge{From: binding, To: owner, Kind: graph.EdgeReferences, Confidence: 1})
	s := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
	args := map[string]any{"source": "symbols", "symbols": owner, "risk_gate": true}
	require.False(t, hasErrorRiskGate(contractEnvelope(t, s, args)))
	g.AddNode(&graph.Node{ID: "caller.go::Use", Name: "Use", Kind: graph.KindFunction, FilePath: "caller.go"})
	g.AddEdge(&graph.Edge{From: "caller.go::Use", To: owner, Kind: graph.EdgeCalls, Confidence: 1})
	require.True(t, hasErrorRiskGate(contractEnvelope(t, s, args)))
}

func TestChangeContractImpactAddedLocalKeepsEnclosingCallerChain(t *testing.T) {
	s, _, file, _ := setupOverlayServer(t)
	// Neither tier fills the output cap, but a missing seed would force the
	// whole request onto the shorter live walk and drop second-hop callers.
	const owner = "target.go::Target"
	for i := range 27 {
		direct := fmt.Sprintf("direct.go::D%d", i)
		outer := fmt.Sprintf("outer.go::O%d", i)
		s.graph.AddNode(&graph.Node{ID: direct, Kind: graph.KindFunction, FilePath: "direct.go", Name: direct})
		s.graph.AddNode(&graph.Node{ID: outer, Kind: graph.KindFunction, FilePath: "outer.go", Name: outer})
		s.graph.AddEdge(&graph.Edge{From: direct, To: owner, Kind: graph.EdgeCalls, Confidence: 1})
		s.graph.AddEdge(&graph.Edge{From: outer, To: direct, Kind: graph.EdgeCalls, Confidence: 1})
	}
	p := lowerWorkspaceEditPrediction(t, s, buildSingleFileEdit(file, "package main\n\nfunc Target() { x := 1; _ = x }\n"))
	env := s.assembleEnvelope(t.Context(), p, nil)
	var found bool
	for _, sym := range env.ChangedSymbols {
		if sym.Kind == string(graph.KindLocal) && sym.Name == "x" {
			found = true
		}
	}
	require.True(t, found, "the speculative local must stay in the change inventory: %v", env.ChangedSymbols)
	require.Equal(t, 55, env.Risk.BlastSize) // 27 pairs plus Caller
	require.False(t, env.Risk.LowerBound)
}

func TestPreviewEditImpactRemovedBindingDoesNotBreakConsumers(t *testing.T) {
	s, _, file, _ := setupOverlayServer(t)
	const local = "target.go::Target#local:previous@+1"
	s.graph.AddNode(&graph.Node{ID: local, Kind: graph.KindLocal, Name: "previous", FilePath: "target.go", StartLine: 3, EndLine: 3})
	s.graph.AddEdge(&graph.Edge{From: "target.go::Target", To: local, Kind: graph.EdgeReads, Confidence: 1})
	res := callToolByName(t, s, t.Context(), "preview_edit", map[string]any{
		"workspace_edit": buildSingleFileEdit(file, "package main\n\nfunc Target() {}\n"), "diagnostics": false,
	})
	require.False(t, res.IsError, toolResultText(res))
	out := unmarshalResult(t, res)
	require.Contains(t, out["symbols_removed"], local)
	require.Empty(t, out["broken_callers"])
	require.Nil(t, out["impact"], "there are no removed declarations to score")
}
