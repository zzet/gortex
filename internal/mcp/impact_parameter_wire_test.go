package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

const (
	parameterImpactType  = "model.go::Request"
	parameterImpactOwner = "handler.go::Handle"
	parameterImpactArg   = parameterImpactOwner + "#param:r"
)

// A cross-file inferred annotation has visible ownership but no semantic proof.
func addUnverifiedParameter(g *graph.Graph) {
	g.AddBatch([]*graph.Node{
		{ID: parameterImpactOwner, Kind: graph.KindFunction, Name: "Handle", FilePath: "handler.go"},
		{ID: parameterImpactArg, Kind: graph.KindParam, Name: "r", FilePath: "handler.go", Meta: map[string]any{"type": "Request"}},
	}, []*graph.Edge{
		{From: parameterImpactArg, To: parameterImpactType, Kind: graph.EdgeTypedAs, FilePath: "handler.go", Origin: graph.OriginASTInferred, Confidence: .8},
		{From: parameterImpactArg, To: parameterImpactOwner, Kind: graph.EdgeParamOf, FilePath: "handler.go", Origin: graph.OriginASTResolved, Confidence: 1},
	})
}

func parameterImpactGraph() *graph.Graph {
	g := graph.New()
	g.AddNode(&graph.Node{ID: parameterImpactType, Kind: graph.KindType, Name: "Request", FilePath: "model.go"})
	addUnverifiedParameter(g)
	return g
}

func TestImpactUnverifiedParameterWire(t *testing.T) {
	g := parameterImpactGraph()
	reach.BuildIndex(g)
	srv := reviewFamilyServer(t, g)
	for _, format := range []string{"json", "toon", "gcx"} {
		t.Run(format, func(t *testing.T) {
			text := impactSafetyResponse(t, t.Context(), srv, parameterImpactType, format, true, 0)
			require.NotContains(t, text, "likely_unused")
			require.NotContains(t, text, parameterImpactOwner)
			require.Contains(t, text, "zero observed dependents is not proof of zero impact")
			switch format {
			case "json":
				var result map[string]any
				require.NoError(t, json.Unmarshal([]byte(text), &result))
				require.Equal(t, "MEDIUM", result["risk"])
				require.EqualValues(t, 0, result["total_affected"])
				require.Equal(t, true, result["unverified_parameter_type"])
				require.Equal(t, true, result["lower_bound"])
				require.Equal(t, false, result["complete"])
				require.Equal(t, false, result["truncated"])
				require.NotContains(t, result, "boundaries")
				require.Contains(t, result["summary"], "unverified parameter type")
				require.NotContains(t, result["summary"], "dispatch")
			case "toon":
				require.Contains(t, text, "unverified_parameter_type: true")
				require.Contains(t, text, "lower_bound: true")
				require.Contains(t, text, "complete: false")
				require.Contains(t, text, "truncated: false")
			case "gcx":
				sections := gcxSections(t, text)
				require.Equal(t, "explain_change_impact.summary", sections[0].Header.Tool)
				summary := sections[0].Rows[0]
				require.Equal(t, "MEDIUM", summary["risk"])
				require.Equal(t, "0", summary["total_affected"])
				require.Equal(t, "true", summary["unverified_parameter_type"])
				require.Equal(t, "true", summary["lower_bound"])
				require.Equal(t, "false", summary["complete"])
				require.Equal(t, "false", summary["truncated"])
			}
		})
	}
}

func TestImpactUnverifiedParameterPreservesBreakingContract(t *testing.T) {
	const consumer = "client.go::Response"
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: parameterImpactType, Kind: graph.KindType, Name: "Request", FilePath: "model.go", Meta: map[string]any{"shape": &contracts.Shape{Kind: "struct"}}},
		{ID: consumer, Kind: graph.KindType, Name: "Response", FilePath: "client.go", Meta: map[string]any{"shape": &contracts.Shape{Kind: "struct", Fields: []contracts.ShapeField{{Name: "missing", Type: "string", Required: true}}}}},
	}, nil)
	addUnverifiedParameter(g)
	srv := reviewFamilyServer(t, g)
	registry := contracts.NewRegistry()
	registry.Add(contracts.Contract{ID: "GET /payload", Role: contracts.RoleProvider, RepoPrefix: "repo", Meta: map[string]any{"response_type": parameterImpactType}})
	registry.Add(contracts.Contract{ID: "GET /payload", Role: contracts.RoleConsumer, RepoPrefix: "client", Meta: map[string]any{"response_type": consumer}})
	srv.SetContractRegistry(registry)
	text := impactSafetyResponse(t, t.Context(), srv, parameterImpactType, "gcx", true, 0)
	row := gcxSections(t, text)[0].Rows[0]
	require.Equal(t, "HIGH", row["risk"])
	require.Contains(t, row["summary"], "risk: HIGH")
	require.Contains(t, row["summary"], "unverified parameter type")
	require.Equal(t, "true", row["unverified_parameter_type"])
	require.Equal(t, "false", row["complete"])
}

func TestAnalyzeImpactUnverifiedParameterRanking(t *testing.T) {
	g := parameterImpactGraph()
	srv := reviewFamilyServer(t, g)
	// The overlay cannot use a published base record. Its target row must
	// carry the same floor as the closure, even at zero direct fan-in.
	ctx := WithOverlayView(t.Context(), graph.NewOverlaidView(g, graph.NewOverlayLayer()))
	call := func(format string, compact bool) string {
		t.Helper()
		res, err := srv.handleAnalyzeImpactComposite(ctx, makeReq("analyze", map[string]any{
			"id": parameterImpactType, "format": format, "compact": compact, "refresh_cochange": false,
		}))
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))
		return toolText(res)
	}
	var result struct {
		Target  map[string]any `json:"target"`
		Symbols []impactRow    `json:"symbols"`
	}
	require.NoError(t, json.Unmarshal([]byte(call("json", false)), &result))
	require.Equal(t, true, result.Target["unverified_parameter_type"])
	require.Equal(t, true, result.Target["lower_bound"])
	require.Equal(t, false, result.Target["truncated"])
	require.NotContains(t, result.Target, "zero_dependents_caveat")
	require.Len(t, result.Symbols, 1)
	require.Equal(t, parameterImpactType, result.Symbols[0].ID)
	require.Zero(t, result.Symbols[0].ReachCount)
	require.True(t, result.Symbols[0].ReachLowerBound)
	require.Equal(t, "MEDIUM", result.Symbols[0].Risk)

	target := gcxSections(t, call("gcx", false))[0]
	require.Equal(t, "true", target.Header.Meta["unverified_parameter_type"])
	require.Equal(t, "true", target.Header.Meta["lower_bound"])
	require.Equal(t, "false", target.Header.Meta["truncated"])
	require.Equal(t, "true", target.Rows[0]["reach_lower_bound"])
	require.Contains(t, call("json", true), "lower bound; unverified_parameter_type")

	// A fixed ID list does not walk a closure. Its published hit must still
	// distinguish an uncertain empty record from an exact one.
	reach.BuildIndex(g)
	fixed := callAnalyzeImpact(t, srv, map[string]any{"ids": parameterImpactType, "kinds": "all", "refresh_cochange": false})
	row := fixed["symbols"].([]any)[0].(map[string]any)
	require.Equal(t, true, row["reach_lower_bound"])
	require.Equal(t, "MEDIUM", row["risk"])
}
