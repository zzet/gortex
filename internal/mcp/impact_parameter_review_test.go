package mcp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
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
		{"zero", 0, 0, false, prReviewWarn, "MEDIUM"},
		{"another file unscored", 0, 0, true, prReviewWarn, "MEDIUM"},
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
			require.False(t, out.Complete)
			require.Equal(t, tc.verdict, out.Verdict)
			require.NotNil(t, out.Impact)
			require.Equal(t, tc.risk, out.Impact.Risk)
			require.Equal(t, tc.callers, out.Impact.TotalAffected)
			require.True(t, out.Impact.LowerBound)
			require.True(t, out.Impact.UnverifiedParameterType)
			require.Equal(t, tc.dispatch > 50, out.Impact.Truncated)
			require.Contains(t, out.Impact.Summary, "unverified parameter type")
			gates := map[string]reviewGate{}
			for _, gate := range out.Gates {
				gates[gate.Name] = gate
			}
			require.Equal(t, tc.verdict, gates["impact"].Status)
			require.Equal(t, prReviewWarn, gates["diff_context"].Status)
			for _, name := range []string{"impact", "diff_context"} {
				detail := gates[name].Detail
				require.Contains(t, detail, "lower bound")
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
			require.Equal(t, "false", sections[0].Rows[0]["complete"])
			require.Equal(t, tc.verdict, sections[0].Rows[0]["verdict"])
			require.Contains(t, sections[1].Rows, map[string]string{"name": "impact", "status": tc.verdict, "detail": gates["impact"].Detail})
		})
	}
}

func TestPRImpactUnverifiedParameterReceipt(t *testing.T) {
	g := parameterImpactGraph()
	// Cover the changed type so a missing test cannot mask a false merge-ready decision.
	g.AddNode(&graph.Node{ID: "test", Name: "TestRequest", Kind: graph.KindFunction, FilePath: "model_test.go"})
	g.AddEdge(&graph.Edge{From: "test", To: parameterImpactType, Kind: graph.EdgeTests, Confidence: 1})
	srv := reviewFamilyServer(t, g)
	args := map[string]any{"number": float64(8), "files": `["model.go"]`, "receipt": true, "scrub": true, "format": "json"}
	result := unmarshalResult(t, callPRTool(t, srv, "get_pr_impact", srv.handleGetPRImpact, args))
	require.Equal(t, true, result["incomplete"])
	require.Equal(t, true, result["unverified_parameter_type"])
	receipt := result["receipt"].(map[string]any)
	require.Equal(t, "review-impact", receipt["next_safe_action"])
	require.Equal(t, true, receipt["unverified_parameter_type"])
	require.EqualValues(t, 1, receipt["affected_count"])
	require.Equal(t, false, receipt["merge_blocker"])
	require.NotContains(t, fmt.Sprint(receipt), "::")

	args["format"] = "toon"
	toon := toolText(callPRTool(t, srv, "get_pr_impact", srv.handleGetPRImpact, args))
	require.Contains(t, toon, "unverified_parameter_type: true")
	require.Contains(t, toon, "next_safe_action: review-impact")
	args["format"] = "gcx"
	pr := gcxSections(t, toolText(callPRTool(t, srv, "get_pr_impact", srv.handleGetPRImpact, args)))
	require.Equal(t, "review-impact", pr[0].Header.Meta["next_safe_action"])
	risk := gcxSections(t, toolText(callPRRisk(t, srv, map[string]any{"ids": parameterImpactType, "format": "gcx"})))
	for _, summary := range []map[string]string{pr[0].Rows[0], risk[0].Rows[0]} {
		require.Equal(t, "true", summary["incomplete"])
		require.Equal(t, "true", summary["unverified_parameter_type"])
	}
	var flowReason string
	for _, row := range risk[1].Rows {
		if row["axis"] == "flow" {
			flowReason = row["reason"]
		}
	}
	require.Contains(t, flowReason, "unverified_parameter_type")
	require.NotContains(t, flowReason, "dispatch")

	triage := callPRTool(t, srv, "triage_prs", srv.handleTriagePRs, map[string]any{
		"prs": `[{"number":8,"title":"Request change"}]`, "files": `{"8":["model.go"]}`, "format": "gcx",
	})
	require.False(t, triage.IsError, toolText(triage))
	row := gcxSections(t, toolText(triage))[1].Rows[0]
	require.Equal(t, "true", row["incomplete"])
	require.Equal(t, "true", row["unverified_parameter_type"])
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
		require.Equal(t, false, payload["complete"])
		require.Equal(t, false, payload["truncated"])
		require.Equal(t, true, payload["lower_bound"])
		require.Equal(t, true, payload["unverified_parameter_type"])
	}
	require.Equal(t, "MEDIUM", detect["risk"])
	require.Contains(t, diff["impact_note"], "unverified_parameter_type")
	require.NotContains(t, diff["impact_note"], "dispatch")

	out := decodeReviewDiff(t, callReview(t, srv, args))
	require.Equal(t, "REVIEW", out.Verdict)
	require.NotNil(t, out.Checks)
	require.Equal(t, review.CheckPartial, out.Checks.Impact.Status)
	require.Contains(t, out.Checks.Impact.Reason, "unverified_parameter_type")
	require.Equal(t, 1, out.Checks.Impact.FilesChecked)
	require.Zero(t, out.Checks.Impact.FilesSkipped)
	pack := callReviewPackCtx(t, t.Context(), srv, map[string]any{"scope": "unstaged", "format": "gcx"})
	require.False(t, pack.IsError, toolText(pack))
	sections := gcxSections(t, toolText(pack))
	require.Equal(t, "true", sections[0].Header.Meta["unverified_parameter_type"])
	require.Equal(t, "review_pack.checks", sections[1].Header.Tool)
	require.Contains(t, sections[1].Rows, map[string]string{
		"check": "impact", "status": string(review.CheckPartial), "files_checked": "1", "files_skipped": "0", "reason": out.Checks.Impact.Reason,
	})
}
