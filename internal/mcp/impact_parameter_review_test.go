//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/review"
)

func TestPRReviewUnverifiedParameterGate(t *testing.T) {
	for _, tc := range []struct {
		name              string
		dispatch, callers int
		bindingOnlyFile   bool
		verdict, risk     string
	}{
		{"inference alone", 0, 0, false, prReviewPass, "LOW"},
		{"another file unscored", 0, 0, true, prReviewWarn, "LOW"},
		{"dispatch", 1, 0, false, prReviewWarn, "MEDIUM"},
		{"truncated dispatch and confirmed callers", 51, 10, false, prReviewBlock, "CRITICAL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := parameterImpactGraph()
			for i := range tc.dispatch {
				name := fmt.Sprintf("Interface%d", i)
				g.AddNode(&graph.Node{ID: name, Name: name, Kind: graph.KindInterface, FilePath: "api.go"})
				g.AddEdge(&graph.Edge{From: parameterImpactType, To: name, Kind: graph.EdgeImplements, Confidence: 1})
			}
			for i := range tc.callers {
				name := fmt.Sprintf("Use%d", i)
				g.AddNode(&graph.Node{ID: name, Name: name, Kind: graph.KindFunction, FilePath: "use.go"})
				g.AddEdge(&graph.Edge{From: name, To: parameterImpactType, Kind: graph.EdgeReferences, Confidence: 1})
			}
			srv := reviewFamilyServer(t, g)
			ids := parameterImpactType
			if tc.bindingOnlyFile {
				ids += "," + parameterImpactArg
			}
			args := map[string]any{"ids": ids, "sections": "diff_context", "format": "json"}
			out := decodePRReviewFull(t, callPRReviewContext(t, srv, t.Context(), args))
			complete := tc.dispatch == 0 && !tc.bindingOnlyFile
			require.Equal(t, complete, out.Complete)
			require.Equal(t, tc.verdict, out.Verdict)
			require.NotNil(t, out.Impact)
			require.Equal(t, tc.risk, out.Impact.Risk)
			require.Equal(t, tc.callers+1, out.Impact.TotalAffected)
			require.Equal(t, 1, out.Impact.InferredCount)
			require.Equal(t, tc.dispatch > 0, out.Impact.LowerBound)
			require.True(t, out.Impact.UnverifiedParameterType)
			require.Equal(t, tc.dispatch > 50, out.Impact.Truncated)
			require.Contains(t, out.Impact.Summary, "1 inferred")
			require.Contains(t, out.Impact.Summary, "callers not followed")
			gates := map[string]reviewGate{}
			for _, gate := range out.Gates {
				gates[gate.Name] = gate
			}
			impactGate, diffGate := tc.verdict, prReviewWarn
			if tc.bindingOnlyFile {
				impactGate = prReviewPass
			}
			if complete {
				diffGate = prReviewPass
			}
			require.Equal(t, impactGate, gates["impact"].Status)
			require.Equal(t, diffGate, gates["diff_context"].Status)
			for _, name := range []string{"impact", "diff_context"} {
				detail := gates[name].Detail
				require.Equal(t, tc.dispatch > 0, strings.Contains(detail, "lower bound"), detail)
				require.Equal(t, tc.dispatch > 0 || tc.bindingOnlyFile && name == "diff_context", strings.Contains(detail, "incomplete"), detail)
				require.Contains(t, detail, "unverified_parameter_type")
				require.Equal(t, tc.dispatch != 0, strings.Contains(detail, "dispatch"), detail)
				require.Equal(t, tc.dispatch > 50, strings.Contains(detail, "truncated"), detail)
				require.Equal(t, tc.bindingOnlyFile && name == "diff_context", strings.Contains(detail, "UNKNOWN"), detail)
				require.NotContains(t, detail, "budget exhausted")
			}

			args["format"] = "gcx"
			res := callPRReviewContext(t, srv, t.Context(), args)
			require.False(t, res.IsError, toolText(res))
			sections := gcxSections(t, toolText(res))
			require.Equal(t, "true", sections[0].Header.Meta["unverified_parameter_type"])
			require.Equal(t, "1", sections[0].Header.Meta["inferred_count"])
			require.Equal(t, fmt.Sprint(complete), sections[0].Rows[0]["complete"])
			require.Equal(t, tc.verdict, sections[0].Rows[0]["verdict"])
			require.Contains(t, sections[1].Rows, map[string]string{"name": "impact", "status": impactGate, "detail": gates["impact"].Detail})
		})
	}
}

func TestPRImpactUnverifiedParameterReceipt(t *testing.T) {
	g := parameterImpactGraph()
	// A covered type can be merge-ready even with unverified signatures.
	g.AddNode(&graph.Node{ID: "test", Name: "TestRequest", Kind: graph.KindFunction, FilePath: "model_test.go"})
	g.AddEdge(&graph.Edge{From: "test", To: parameterImpactType, Kind: graph.EdgeTests, Confidence: 1})
	srv := reviewFamilyServer(t, g)
	args := map[string]any{"number": float64(8), "files": `["model.go"]`, "receipt": true, "scrub": true, "format": "json"}
	result := unmarshalResult(t, callPRTool(t, srv, "get_pr_impact", srv.handleGetPRImpact, args))
	require.Equal(t, false, result["incomplete"])
	require.EqualValues(t, 2, result["total_affected"])
	require.EqualValues(t, 1, result["inferred_count"])
	require.NotContains(t, result["blast"], "warning")
	require.NotContains(t, fmt.Sprint(result["blast"]), parameterImpactOwner)
	require.Equal(t, true, result["unverified_parameter_type"])
	receipt := result["receipt"].(map[string]any)
	require.Equal(t, "merge-ready", receipt["next_safe_action"])
	require.Equal(t, true, receipt["unverified_parameter_type"])
	require.EqualValues(t, 2, receipt["affected_count"])
	require.EqualValues(t, 1, receipt["inferred_count"])
	require.Equal(t, false, receipt["merge_blocker"])
	require.NotContains(t, fmt.Sprint(receipt), "::")

	args["format"] = "toon"
	toon := toolText(callPRTool(t, srv, "get_pr_impact", srv.handleGetPRImpact, args))
	require.Contains(t, toon, "unverified_parameter_type: true")
	require.Contains(t, toon, "inferred_count: 1")
	require.Contains(t, toon, "incomplete: false")
	require.Contains(t, toon, "next_safe_action: merge-ready")
	args["format"] = "gcx"
	pr := gcxSections(t, toolText(callPRTool(t, srv, "get_pr_impact", srv.handleGetPRImpact, args)))
	require.Equal(t, "merge-ready", pr[0].Header.Meta["next_safe_action"])
	risk := gcxSections(t, toolText(callPRRisk(t, srv, map[string]any{"ids": parameterImpactType, "format": "gcx"})))
	for _, summary := range []map[string]string{pr[0].Rows[0], risk[0].Rows[0]} {
		require.Equal(t, "false", summary["incomplete"])
		require.Equal(t, "2", summary["total_affected"])
		require.Equal(t, "1", summary["inferred_count"])
		require.Equal(t, "true", summary["unverified_parameter_type"])
	}
	var flowReason string
	for _, row := range risk[1].Rows {
		if row["axis"] == "flow" {
			flowReason = row["reason"]
		}
	}
	require.Contains(t, flowReason, "unverified_parameter_type")
	require.Contains(t, flowReason, "1 inferred")
	require.NotContains(t, flowReason, "lower bound")
	require.NotContains(t, flowReason, "dispatch")

	triage := callPRTool(t, srv, "triage_prs", srv.handleTriagePRs, map[string]any{
		"prs": `[{"number":8,"title":"Request change"}]`, "files": `{"8":["model.go"]}`, "format": "gcx",
	})
	require.False(t, triage.IsError, toolText(triage))
	row := gcxSections(t, toolText(triage))[1].Rows[0]
	require.Equal(t, "false", row["incomplete"])
	require.Equal(t, "1", row["inferred_count"])
	require.Equal(t, "true", row["unverified_parameter_type"])
}

func TestInferredSignatureAPISummaryAndPrompt(t *testing.T) {
	g := parameterImpactGraph()
	srv := reviewFamilyServer(t, g)
	registry := contracts.NewRegistry()
	registry.Add(contracts.Contract{ID: "GET /payload", Type: contracts.ContractHTTP, Role: contracts.RoleProvider,
		SymbolID: parameterImpactType, Meta: map[string]any{"path": "/payload", "method": "GET"}})
	srv.SetContractRegistry(registry)
	rep := unmarshalResult(t, callAPIImpact(t, srv, map[string]any{"route": "/payload", "format": "json"}))
	summary := rep["impact_summary"].(map[string]any)
	require.EqualValues(t, 1, summary["total_affected"])
	require.EqualValues(t, 1, summary["inferred_count"])
	require.Equal(t, true, summary["unverified_parameter_type"])
	require.EqualValues(t, 0, summary["affected_callers"])
	require.EqualValues(t, 0, summary["affected_flows"])
	require.NotContains(t, summary, "warning")
	require.Equal(t, "LOW", summary["risk_level"])

	impact := analysis.AnalyzeImpact(g, []string{parameterImpactType}, nil, nil)
	var b strings.Builder
	writePromptImpactRisk(&b, impact)
	writePromptBlastRadius(&b, impact)
	require.Contains(t, b.String(), parameterImpactOwner)
	require.Contains(t, b.String(), "1 inferred")
	require.Contains(t, b.String(), "callers not followed")
	require.NotContains(t, b.String(), "WILL BREAK")
	require.NotContains(t, b.String(), "lower bound")
}

func TestInferredSignaturesPreserveDiffRiskPagination(t *testing.T) {
	// The first 50 declarations in path order exclude the sole critical file.
	// Risk order admits it first, leaving the inferred type for page two.
	// Each file contributes one slot in the first round.
	files := map[string]string{"model.go": "package pkg\n", "z.go": "package pkg\n"}
	for i := range 49 {
		files[fmt.Sprintf("a%02d.go", i)] = "package pkg\n"
	}
	dir := initReviewDiffGitRepo(t, files)
	for i := range 49 {
		writeUnindexed(t, dir, fmt.Sprintf("a%02d.go", i), fmt.Sprintf("package pkg\n\nfunc A%d() {}\n", i))
	}
	writeUnindexed(t, dir, "model.go", "package pkg\n\ntype Request struct{}\n")
	writeUnindexed(t, dir, "z.go", "package pkg\n\nfunc Hub() {}\n")
	srv, g, _ := indexSingleRepoServer(t, dir, config.Default().Index)
	addUnverifiedParameter(g)
	for i := range 10 {
		id := fmt.Sprintf("Use%d", i)
		g.AddNode(&graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: "use.go"})
		g.AddEdge(&graph.Edge{From: id, To: "z.go::Hub", Kind: graph.EdgeCalls, Confidence: 1})
	}
	args := map[string]any{"scope": "unstaged", "format": "json", "max_bytes": 0}
	for page, first := range []string{"z.go", "model.go"} {
		res, err := srv.handleDiffContext(t.Context(), makeReq("diff_context", args))
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))
		got := resultJSON(t, res)
		require.Equal(t, true, got["complete"])
		require.Equal(t, page == 0, got["truncated"])
		require.EqualValues(t, 1, got["inferred_count"])
		require.Equal(t, first, got["files"].([]any)[0].(map[string]any)["file_path"])
		pageFiles := got["files"].([]any)
		if page == 0 {
			require.Len(t, pageFiles, 50)
			for _, file := range pageFiles {
				require.NotEqual(t, "model.go", file.(map[string]any)["file_path"])
			}
			require.NotEmpty(t, got["next_cursor"])
		} else {
			require.Len(t, pageFiles, 1)
			symbols := pageFiles[0].(map[string]any)["symbols"].([]any)
			require.Len(t, symbols, 1)
			require.Equal(t, parameterImpactType, symbols[0].(map[string]any)["id"])
			require.NotContains(t, got, "next_cursor")
		}
		args["cursor"] = got["next_cursor"]
	}
}

func TestUnverifiedParameterInMatchedDiff(t *testing.T) {
	dir := initReviewDiffGitRepo(t, map[string]string{"model.go": "package pkg\n\ntype Request struct{}\n"})
	writeUnindexed(t, dir, "model.go", "package pkg\n\ntype Request struct{} // inbound\n")
	srv, g, _ := indexSingleRepoServer(t, dir, config.Default().Index)
	require.NotNil(t, g.GetNode(parameterImpactType))
	addUnverifiedParameter(g)
	args := map[string]any{"scope": "unstaged", "format": "json"}
	detect := decodeJSONResult(t, changeFileCall(t, srv, "detect", "model.go", map[string]any{"scope": "unstaged"}))
	diffRes, err := srv.handleDiffContext(t.Context(), makeReq("diff_context", args))
	require.NoError(t, err)
	require.False(t, diffRes.IsError, toolText(diffRes))
	diff := resultJSON(t, diffRes)
	for _, payload := range []map[string]any{detect, diff} {
		require.Equal(t, true, payload["complete"])
		require.Equal(t, false, payload["truncated"])
		require.NotEqual(t, true, payload["lower_bound"])
		require.EqualValues(t, 1, payload["inferred_count"])
		require.Equal(t, true, payload["unverified_parameter_type"])
	}
	require.Equal(t, "LOW", detect["risk"])
	require.Contains(t, diff["impact_note"], "unverified_parameter_type")
	require.NotContains(t, diff["impact_note"], "dispatch")
	compact, err := srv.handleDiffContext(t.Context(), makeReq("diff_context", map[string]any{"scope": "unstaged", "compact": true}))
	require.NoError(t, err)
	require.Contains(t, toolText(compact), "unverified_parameter_type")
	require.NotContains(t, toolText(compact), "incomplete:")

	out := decodeReviewDiff(t, callReview(t, srv, args))
	require.Equal(t, "APPROVE", out.Verdict)
	require.Len(t, out.FileRisk, 1)
	require.Equal(t, 1, out.FileRisk[0].Affected)
	require.Equal(t, 1, out.FileRisk[0].InferredCount)
	require.True(t, out.FileRisk[0].UnverifiedParameterType)
	require.NotNil(t, out.Checks)
	require.Equal(t, review.CheckRan, out.Checks.Impact.Status)
	require.Contains(t, out.Checks.Impact.Reason, "unverified_parameter_type")
	require.Equal(t, 1, out.Checks.Impact.FilesChecked)
	require.Zero(t, out.Checks.Impact.FilesSkipped)
	pack := callReviewPackCtx(t, t.Context(), srv, map[string]any{"scope": "unstaged", "format": "gcx"})
	require.False(t, pack.IsError, toolText(pack))
	sections := gcxSections(t, toolText(pack))
	require.Equal(t, "true", sections[0].Header.Meta["unverified_parameter_type"])
	require.Equal(t, "1", sections[0].Header.Meta["inferred_count"])
	require.Equal(t, "review_pack.checks", sections[1].Header.Tool)
	require.Contains(t, sections[1].Rows, map[string]string{
		"check": "impact", "status": string(review.CheckRan), "files_checked": "1", "files_skipped": "0", "reason": out.Checks.Impact.Reason,
	})
}
