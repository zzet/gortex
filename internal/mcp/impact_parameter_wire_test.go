package mcp

import (
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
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
	installCommunitiesForTest(srv, &analysis.CommunityResult{NodeToComm: map[string]string{
		parameterImpactType: "models", parameterImpactOwner: "handlers",
	}})
	for _, format := range []string{"json", "toon", "gcx"} {
		t.Run(format, func(t *testing.T) {
			text := impactSafetyResponse(t, t.Context(), srv, parameterImpactType, format, false, 0)
			require.NotContains(t, text, "likely_unused")
			require.NotContains(t, text, "zero observed dependents")
			require.NotContains(t, text, "change is community-local")
			require.NotContains(t, text, parameterImpactArg)
			require.Contains(t, text, parameterImpactOwner)
			require.Contains(t, text, "1 inferred")
			require.Contains(t, text, "callers not followed")
			switch format {
			case "json":
				var result map[string]any
				require.NoError(t, json.Unmarshal([]byte(text), &result))
				require.Equal(t, "LOW", result["risk"])
				require.EqualValues(t, 1, result["total_affected"])
				require.EqualValues(t, 1, result["inferred_count"])
				require.EqualValues(t, 1, result["by_depth_counts"].(map[string]any)["1"])
				require.Equal(t, true, result["unverified_parameter_type"])
				require.NotContains(t, result, "lower_bound")
				require.Equal(t, true, result["complete"])
				require.Equal(t, false, result["truncated"])
				require.NotContains(t, result, "boundaries")
				require.Equal(t, []any{"models"}, result["affected_communities"])
				row := result["by_depth"].(map[string]any)["1"].([]any)[0].(map[string]any)
				require.Equal(t, parameterImpactOwner, row["id"])
				require.Equal(t, "INFERRED", row["confidence_label"])
				require.Equal(t, true, row["inferred_parameter_type"])
				require.NotContains(t, result["summary"], "dispatch")
			case "toon":
				require.Contains(t, text, "unverified_parameter_type: true")
				require.Contains(t, text, "inferred_count: 1")
				require.Contains(t, text, "inferred_parameter_type")
				require.Contains(t, text, "confidence_label")
				require.Contains(t, text, "INFERRED")
				require.NotContains(t, text, "lower_bound: true")
				require.Contains(t, text, "complete: true")
				require.Contains(t, text, "truncated: false")
			case "gcx":
				sections := gcxSections(t, text)
				require.Equal(t, "explain_change_impact.summary", sections[0].Header.Tool)
				summary := sections[0].Rows[0]
				require.Equal(t, "LOW", summary["risk"])
				require.Equal(t, "1", summary["total_affected"])
				require.Equal(t, "1", summary["inferred_count"])
				require.Equal(t, "true", summary["unverified_parameter_type"])
				require.Equal(t, "false", summary["lower_bound"])
				require.Equal(t, "true", summary["complete"])
				require.Equal(t, "false", summary["truncated"])
				require.Len(t, sections[1].Rows, 1)
				row := sections[1].Rows[0]
				require.Equal(t, parameterImpactOwner, row["id"])
				require.Equal(t, "INFERRED", row["confidence_label"])
				require.Equal(t, "true", row["inferred_parameter_type"])
			}
		})
	}
}

func TestImpactUnverifiedParameterPaging(t *testing.T) {
	g := parameterImpactGraph()
	seed := *g.GetNode(parameterImpactType)
	seed.RepoPrefix = "model"
	owner := *g.GetNode(parameterImpactOwner)
	owner.RepoPrefix = "consumer"
	ordinary := newTestNode("z.go::Use", "Use", graph.KindFunction, "z.go", 1)
	ordinary.RepoPrefix = "provider"
	g.AddBatch([]*graph.Node{&seed, &owner, ordinary}, []*graph.Edge{
		{From: ordinary.ID, To: parameterImpactType, Kind: graph.EdgeReferences, Confidence: 1},
	})
	srv := reviewFamilyServer(t, g)
	for _, page := range []struct {
		name     string
		summary  bool
		offset   int
		id, repo string
	}{
		{name: "summary", summary: true},
		{name: "ordinary", id: ordinary.ID, repo: ordinary.RepoPrefix},
		{name: "inferred", offset: 1, id: owner.ID, repo: owner.RepoPrefix},
	} {
		t.Run(page.name, func(t *testing.T) {
			for _, format := range []string{"json", "toon", "gcx"} {
				text := impactSafetyResponse(t, t.Context(), srv, parameterImpactType, format, page.summary, page.offset)
				require.Contains(t, text, "1 inferred", format)
				for _, id := range []string{ordinary.ID, owner.ID} {
					if id == page.id {
						require.Contains(t, text, id, format)
					} else {
						require.NotContains(t, text, id, format)
					}
				}
				switch format {
				case "json":
					var result map[string]any
					require.NoError(t, json.Unmarshal([]byte(text), &result))
					require.Equal(t, true, result["cross_repo_impact"])
					require.EqualValues(t, 2, result["total_affected"])
					require.EqualValues(t, 2, result["by_depth_counts"].(map[string]any)["1"])
					require.EqualValues(t, 1, result["inferred_count"])
					require.Equal(t, true, result["complete"])
					require.Equal(t, false, result["truncated"])
					if page.summary {
						require.NotContains(t, result, "by_depth")
						require.NotContains(t, result, "by_repo")
					} else {
						require.Equal(t, page.offset == 0, result["by_depth_truncated"])
						require.Equal(t, result["by_depth"].(map[string]any)["1"], result["by_repo"].(map[string]any)[page.repo])
					}
				case "toon":
					require.Contains(t, text, "inferred_count: 1")
					require.Contains(t, text, "total_affected: 2")
					require.Contains(t, text, "complete: true")
				case "gcx":
					sections := gcxSections(t, text)
					summary := sections[0].Rows[0]
					require.Equal(t, "1", summary["inferred_count"])
					require.Equal(t, "2", summary["total_affected"])
					require.Equal(t, "true", summary["complete"])
					require.Equal(t, "false", summary["truncated"])
					if page.summary {
						require.Empty(t, sections[1].Rows)
					} else {
						entry := sections[1].Rows[0]
						require.Equal(t, page.repo, entry["repo"])
						require.Equal(t, strconv.FormatBool(page.id == owner.ID), entry["inferred_parameter_type"])
					}
				}
			}
		})
	}
}

func TestImpactUnverifiedParameterPreservesLimits(t *testing.T) {
	for _, tc := range []struct {
		name          string
		dispatch, cut bool
	}{{"dispatch", true, false}, {"cut", false, true}, {"both", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			g := parameterImpactGraph()
			site := newTestNode("impl.go::Impl.Run", "Run", graph.KindMethod, "impl.go", 1)
			nodes := []*graph.Node{site}
			var edges []*graph.Edge
			if tc.dispatch {
				target := newTestNode("api.go::Service.Run", "Run", graph.KindMethod, "api.go", 1)
				nodes = append(nodes, target)
				edges = append(edges, &graph.Edge{From: site.ID, To: target.ID, Kind: graph.EdgeImplements, Confidence: 1})
			}
			if tc.cut {
				// Overflow the second tier so that the inferred first-tier row fits.
				direct := newTestNode("run.go::Call", "Call", graph.KindFunction, "run.go", 1)
				nodes = append(nodes, direct)
				edges = append(edges, &graph.Edge{From: direct.ID, To: site.ID, Kind: graph.EdgeCalls, Confidence: 1})
				for i := range 51 {
					name := fmt.Sprintf("Outer%02d", i)
					outer := newTestNode("outer.go::"+name, name, graph.KindFunction, "outer.go", i+1)
					nodes = append(nodes, outer)
					edges = append(edges, &graph.Edge{From: outer.ID, To: direct.ID, Kind: graph.EdgeCalls, Confidence: 1})
				}
			}
			g.AddBatch(nodes, edges)
			srv := reviewFamilyServer(t, g)
			ids := parameterImpactType + "," + site.ID
			text := impactSafetyResponse(t, t.Context(), srv, ids, "gcx", true, 0)
			summary := gcxSections(t, text)[0].Rows[0]
			require.Equal(t, "1", summary["inferred_count"])
			require.Equal(t, "true", summary["unverified_parameter_type"])
			require.Equal(t, "true", summary["lower_bound"])
			require.Equal(t, "false", summary["complete"])
			require.Equal(t, strconv.FormatBool(tc.cut), summary["truncated"])
			require.Equal(t, strconv.FormatBool(tc.dispatch), summary["unresolved_dispatch"])
			require.NotEqual(t, "LOW", summary["risk"])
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
	require.Contains(t, row["summary"], "1 inferred")
	require.Equal(t, "1", row["inferred_count"])
	require.Equal(t, "true", row["unverified_parameter_type"])
	require.Equal(t, "true", row["complete"])
	require.Equal(t, "false", row["lower_bound"])
}

func TestImpactAmbiguousParameterDoesNotDiagnoseUnused(t *testing.T) {
	g := parameterImpactGraph()
	other := newTestNode("handler.go::Other", "Other", graph.KindFunction, "handler.go", 2)
	g.AddBatch([]*graph.Node{other}, []*graph.Edge{
		{From: parameterImpactArg, To: other.ID, Kind: graph.EdgeParamOf, FilePath: other.FilePath, Origin: graph.OriginASTResolved, Confidence: 1},
	})
	srv := reviewFamilyServer(t, g)
	text := impactSafetyResponse(t, t.Context(), srv, parameterImpactType, "json", false, 0)
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &result))
	require.EqualValues(t, 0, result["total_affected"])
	require.EqualValues(t, 0, result["inferred_count"])
	require.Equal(t, true, result["unverified_parameter_type"])
	require.Equal(t, true, result["complete"])
	require.NotContains(t, result, "lower_bound")
	require.Equal(t, zeroDependentsCaveat, result["zero_impact_warning"])
	require.NotContains(t, text, "likely_unused")
	require.NotContains(t, text, parameterImpactOwner)
	require.NotContains(t, text, other.ID)
}

func TestAnalyzeImpactInferredRowsFollowRankedDependents(t *testing.T) {
	g := parameterImpactGraph()
	ordinary := newTestNode("z.go::Use", "Use", graph.KindFunction, "z.go", 1)
	g.AddBatch([]*graph.Node{ordinary}, []*graph.Edge{
		{From: ordinary.ID, To: parameterImpactType, Kind: graph.EdgeReferences, Confidence: 1},
	})
	srv := reviewFamilyServer(t, g)
	args := map[string]any{"id": parameterImpactType, "refresh_cochange": false}
	all := callAnalyzeImpact(t, srv, args)
	require.Equal(t, []string{parameterImpactType, ordinary.ID, parameterImpactOwner}, impactRowIDs(t, all))
	args["limit"] = 2
	page := callAnalyzeImpact(t, srv, args)
	require.Equal(t, []string{parameterImpactType, ordinary.ID}, impactRowIDs(t, page))
	require.EqualValues(t, 3, page["total"])
	require.Equal(t, true, page["truncated"])
	target := page["target"].(map[string]any)
	require.EqualValues(t, 2, target["dependents"])
	require.EqualValues(t, 1, target["inferred_count"])
	require.Equal(t, true, target["complete"])
	require.Equal(t, false, target["truncated"])

	// A request for scored rows must not interpret a missing score as zero.
	delete(args, "limit")
	args["min_score"] = 0.0
	filtered := callAnalyzeImpact(t, srv, args)
	require.Equal(t, []string{parameterImpactType, ordinary.ID}, impactRowIDs(t, filtered))
	require.Equal(t, target, filtered["target"])
}

func TestAnalyzeImpactUnverifiedParameterRanking(t *testing.T) {
	g := parameterImpactGraph()
	caller := newTestNode("outer.go::Outer", "Outer", graph.KindFunction, "outer.go", 1)
	g.AddBatch([]*graph.Node{caller}, []*graph.Edge{
		{From: caller.ID, To: parameterImpactOwner, Kind: graph.EdgeCalls, Confidence: 1},
	})
	srv := reviewFamilyServer(t, g)
	// The overlay cannot use a published record. Its target row still knows
	// about the signature, but must not rank it or follow its caller.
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
	require.NotContains(t, result.Target, "lower_bound")
	require.Equal(t, true, result.Target["complete"])
	require.Equal(t, false, result.Target["truncated"])
	require.EqualValues(t, 1, result.Target["dependents"])
	require.EqualValues(t, 1, result.Target["inferred_count"])
	require.EqualValues(t, 1, result.Target["dependents_by_depth"].(map[string]any)["1"])
	require.NotContains(t, result.Target, "zero_dependents_caveat")
	require.Len(t, result.Symbols, 2)
	seed, owner := result.Symbols[0], result.Symbols[1]
	require.Equal(t, parameterImpactType, seed.ID)
	require.Zero(t, seed.ReachCount)
	require.False(t, seed.ReachLowerBound)
	require.Equal(t, "LOW", seed.Risk)
	require.Equal(t, 1, seed.InferredCount)
	require.True(t, seed.UnverifiedParameterType)
	require.Equal(t, parameterImpactOwner, owner.ID)
	require.Equal(t, "INFERRED", owner.ConfidenceLabel)
	require.True(t, owner.InferredParameterType)
	require.Equal(t, 1, owner.Depth)
	require.Zero(t, owner.FanIn)
	require.Zero(t, owner.Score)
	require.Equal(t, "UNKNOWN", owner.Risk)

	target := gcxSections(t, call("gcx", false))[0]
	require.Equal(t, "true", target.Header.Meta["unverified_parameter_type"])
	require.Equal(t, "1", target.Header.Meta["inferred_count"])
	require.Equal(t, "true", target.Header.Meta["complete"])
	require.NotContains(t, target.Header.Meta, "lower_bound")
	require.Equal(t, "false", target.Header.Meta["truncated"])
	require.Equal(t, "false", target.Rows[0]["reach_lower_bound"])
	require.Equal(t, "INFERRED", target.Rows[1]["confidence_label"])
	require.Equal(t, "true", target.Rows[1]["inferred_parameter_type"])
	toon := call("toon", false)
	require.Contains(t, toon, "inferred_count: 1")
	require.Contains(t, toon, "inferred_parameter_type")
	require.Contains(t, toon, parameterImpactOwner)
	require.NotContains(t, toon, caller.ID)
	compact := call("json", true)
	require.NotContains(t, compact, "lower bound")
	require.Contains(t, compact, "inferred_count=1")
	require.Contains(t, compact, "INFERRED")

	// Fixed-ID ranking must not start a walk on a miss. A hit can expose
	// the separate inference without changing the scored reach.
	args := map[string]any{"ids": parameterImpactType, "kinds": "all", "refresh_cochange": false}
	cold := callAnalyzeImpact(t, srv, args)["symbols"].([]any)[0].(map[string]any)
	require.NotContains(t, cold, "inferred_count")
	require.NotContains(t, cold, "unverified_parameter_type")
	reach.BuildIndex(g)
	fixed := callAnalyzeImpact(t, srv, args)
	row := fixed["symbols"].([]any)[0].(map[string]any)
	require.Equal(t, true, row["unverified_parameter_type"])
	require.EqualValues(t, 1, row["inferred_count"])
	require.NotContains(t, row, "reach_lower_bound")
	require.EqualValues(t, 0, row["reach_count"])
	require.Equal(t, cold["score"], row["score"])
	require.Equal(t, "LOW", row["risk"])
}
