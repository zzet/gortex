package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/semantic/lsp"
)

func simulationSignatureServer(t *testing.T, params, args string) *Server {
	t.Helper()
	s, _ := setupMoveInlineRepo(t, map[string]string{
		"target.go":      "package p\n\nfunc Target(" + params + ") {}\n",
		"caller.go":      "package p\n\nfunc Caller() { Target(" + args + ") }\n",
		"caller_test.go": "package p\n\nimport \"testing\"\n\nfunc TestCaller(t *testing.T) { Caller() }\n",
	})
	s.indexer.ResolveAll()
	return s
}

func requireSignatureImpact(t *testing.T, out map[string]any) {
	t.Helper()
	require.NotNil(t, out["impact"], "%v", out)
	impact := out["impact"].(map[string]any)
	require.Equal(t, float64(2), impact["total_affected"], "Caller and TestCaller, not the parameter or its owner")
	require.Equal(t, []any{"caller_test.go"}, impact["test_files"])
	require.Equal(t, []any{"caller_test.go"}, out["test_targets"])
}

func TestSimulationSignatureImpact(t *testing.T) {
	const owner = "target.go::Target"
	const param = owner + "#param:n"
	const original = "func Target(n int) {}"
	s := simulationSignatureServer(t, "n int", "1")
	require.NotNil(t, s.graph.GetNode(param))

	cases := []struct {
		name, declaration        string
		added, removed           []string
		rename, broken, noImpact bool
	}{
		{name: "remove last", declaration: "func Target() {}", removed: []string{param}},
		{name: "add", declaration: "func Target(n int, label string) {}", added: []string{owner + "#param:label"}},
		{name: "same ID type", declaration: "func Target(n string) {}"},
		{name: "same canonical type", declaration: "func Target(n *int) {}"},
		{name: "variadic", declaration: "func Target(n ...int) {}"},
		{name: "rename", declaration: "func Renamed(n int) {}", added: []string{"target.go::Renamed#param:n"}, removed: []string{param}, rename: true},
		{name: "delete", removed: []string{owner, param}, broken: true},
		{name: "new callable", declaration: original + "\nfunc Added(n int) {}", added: []string{"target.go::Added", "target.go::Added#param:n"}, noImpact: true},
		{name: "move declaration", declaration: "\n\n" + original, noImpact: true},
		{name: "undo", declaration: original, noImpact: true},
	}
	edits := make([]string, len(cases))
	for i, tc := range cases {
		edits[i] = buildSingleFileEdit("target.go", "package p\n\n"+tc.declaration+"\n")
	}
	chain := callToolByName(t, s, t.Context(), "simulate_chain", map[string]any{
		"steps": "[" + strings.Join(edits, ",") + "]", "diagnostics": false,
	})
	require.False(t, chain.IsError, toolResultText(chain))
	steps := unmarshalResult(t, chain)["steps"].([]any)
	require.Len(t, steps, len(cases))
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			preview := callToolByName(t, s, t.Context(), "preview_edit", map[string]any{
				"workspace_edit": edits[i], "diagnostics": false,
			})
			require.False(t, preview.IsError, toolResultText(preview))
			for _, out := range []map[string]any{unmarshalResult(t, preview), steps[i].(map[string]any)} {
				require.ElementsMatch(t, tc.added, out["symbols_added"])
				require.ElementsMatch(t, tc.removed, out["symbols_removed"])
				if tc.rename {
					require.Equal(t, []any{map[string]any{"from": owner, "to": "target.go::Renamed"}}, out["symbols_renamed"])
				} else {
					require.Empty(t, out["symbols_renamed"])
				}
				if tc.broken {
					broken := out["broken_callers"].([]any)
					require.Len(t, broken, 1)
					require.Equal(t, "caller.go::Caller", broken[0].(map[string]any)["caller_id"])
					require.Equal(t, owner, broken[0].(map[string]any)["target_id"])
				} else {
					require.Empty(t, out["broken_callers"])
				}
				if tc.noImpact {
					require.Nil(t, out["impact"])
					require.Empty(t, out["test_targets"])
				} else {
					requireSignatureImpact(t, out)
				}
			}
		})
	}
}

func TestSimulationStableParameterEvidence(t *testing.T) {
	// The TS extractor does not include parameters in the owner's signature.
	// The same-ID optional and type changes must come from the binding itself.
	s, _ := setupMoveInlineRepo(t, map[string]string{"target.ts": "export function Target(x: string) {}\n"})
	const owner = "target.ts::Target"
	require.NotNil(t, s.graph.GetNode(owner+"#param:x@0"))
	caller := &graph.Node{ID: "use.test.ts::run", Name: "run", Kind: graph.KindFunction, FilePath: "use.test.ts"}
	s.graph.AddNode(caller)
	s.graph.AddEdge(&graph.Edge{From: caller.ID, To: owner, Kind: graph.EdgeCalls, Confidence: 1})
	for _, param := range []string{"x?: string", "x: number"} {
		res := callToolByName(t, s, t.Context(), "preview_edit", map[string]any{
			"workspace_edit": buildSingleFileEdit("target.ts", "export function Target("+param+") {}\n"), "diagnostics": false,
		})
		require.False(t, res.IsError, toolResultText(res))
		out := unmarshalResult(t, res)
		require.Empty(t, out["symbols_removed"])
		require.Empty(t, out["symbols_added"])
		require.Empty(t, out["broken_callers"])
		require.Equal(t, []any{caller.FilePath}, out["test_targets"], "%s: %v", param, out)
	}
}

func TestSimulationReorderedAndRepeatedParameterChanges(t *testing.T) {
	s := simulationSignatureServer(t, "n int, flag bool", "1, true")
	// A stored declaration need not carry the full textual signature.
	// Reordering here is observable only through position metadata.
	owner := *s.graph.GetNode("target.go::Target")
	owner.Meta = nil
	s.graph.AddNode(&owner)
	for _, params := range []string{"flag bool, n int", "n string, flag int"} {
		raw := buildSingleFileEdit("target.go", "package p\n\nfunc Target("+params+") {}\n")
		p := lowerWorkspaceEditPrediction(t, s, raw)
		require.Empty(t, p.step.symbolsAdded)
		require.Empty(t, p.step.symbolsRemoved)
		require.Empty(t, p.step.brokenCallers)
		require.Equal(t, []string{"target.go::Target"}, p.step.impactSeeds)
		require.Equal(t, []string{"target.go::Target"}, p.impactIDs)
		require.Equal(t, 2, p.impact.TotalAffected)
		require.Equal(t, []string{"caller_test.go"}, p.impact.TestFiles)
	}
}

func TestChangeContractSignatureOutsideOriginalRanges(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	// Insert a replacement and comment out the old declaration. Neither
	// insertion touches a line in the original declaration's range.
	const edit = `{"changes":{"target.go":[
		{"range":{"start":{"line":1,"character":0},"end":{"line":1,"character":0}},"newText":"func Target(n string) {}\n/*"},
		{"range":{"start":{"line":3,"character":0},"end":{"line":3,"character":0}},"newText":"*/\n"}
	]}}`
	p := lowerWorkspaceEditPrediction(t, s, edit)
	require.Equal(t, []string{"target.go::Target"}, p.changedIDs)
	env := s.assembleEnvelope(t.Context(), p, nil)
	require.Equal(t, 2, env.Risk.BlastSize)
	require.Equal(t, []string{"caller_test.go"}, env.Blast["test_files"])
	require.NotEqual(t, verdictRefuse, env.Verdict)

	// With neither signature text nor ownership, this same edit has no
	// remaining source of seeds. An unassessed blast is not a low risk.
	target := *s.graph.GetNode("target.go::Target")
	target.Meta = nil
	s.graph.AddNode(&target)
	require.True(t, s.graph.RemoveEdge("target.go::Target#param:n", target.ID, graph.EdgeParamOf))
	p = lowerWorkspaceEditPrediction(t, s, edit)
	require.Empty(t, p.impactIDs)
	for _, gated := range []bool{false, true} {
		p.riskGate = gated
		env = s.assembleEnvelope(t.Context(), p, nil)
		require.Equal(t, false, env.Blast["assessed"])
		require.Equal(t, analysis.RiskLevel(riskUnknown), env.Blast["risk"])
		require.NotContains(t, env.Blast, "total_affected")
		require.True(t, env.Risk.LowerBound)
		require.Equal(t, "medium", env.Risk.Tier)
		if gated {
			require.Equal(t, verdictRefuse, env.Verdict)
		} else {
			require.Equal(t, verdictWarn, env.Verdict)
		}
	}
}

func TestPreviewEditSignatureFreshness(t *testing.T) {
	s, root := newRelationFixture(t)
	pendingFreshnessReceipt(s, "new-caller", "", writeUnindexed(t, root, "namer.go", "package p\nfunc Namer() { Target() }\n"), 1)
	pendingFreshnessReceipt(s, "other", "", writeUnindexed(t, root, "other.go", "package p\nfunc Other(arg int) {}\n"), 2)
	out := lifecycleResultPayload(t, callChangeTool(t, s.handlePreviewEdit, "preview_edit", map[string]any{
		"workspace_edit": buildSingleFileEdit("target.go", "package p\n\nfunc Target(arg int) {}\n"), "diagnostics": false,
	}))
	require.Equal(t, "pending", out["graph_freshness"])
	require.Equal(t, []any{"namer.go"}, out["pending_files"])
	require.Equal(t, false, out["complete"])
}

func TestSimulateChainInheritedSignatureUndo(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	s.SetOverlayManager(daemon.NewOverlayManager(time.Minute))
	const session = "signature-undo"
	require.NoError(t, s.overlays.RegisterWithID(session, ""))
	const prefix = "func Target(n int"
	const extra = ", label string"
	require.NoError(t, s.overlays.Push(session, daemon.OverlayFile{
		Path: filepath.Join(s.indexer.RootPath(), "target.go"), Content: "package p\n\n" + prefix + extra + ") {}\n",
	}, nil))
	// The first step edits only the caller. The second undoes the inherited
	// signature using a relative path, not the editor's absolute spelling.
	first := buildSingleFileEdit("caller.go", "package p\n\nfunc Caller() { Target(1) }\n")
	undo, err := json.Marshal(lsp.WorkspaceEdit{Changes: map[string][]lsp.TextEdit{
		"target.go": {{Range: lsp.Range{Start: lsp.Position{Line: 2, Character: len(prefix)}, End: lsp.Position{Line: 2, Character: len(prefix) + len(extra)}}}},
	}})
	require.NoError(t, err)
	res := callToolByName(t, s, WithSessionID(t.Context(), session), "simulate_chain", map[string]any{
		"steps": "[" + first + "," + string(undo) + "]", "inherit_overlay": true, "diagnostics": false,
	})
	require.False(t, res.IsError, toolResultText(res))
	steps := unmarshalResult(t, res)["steps"].([]any)
	require.Len(t, steps, 2)
	requireSignatureImpact(t, steps[0].(map[string]any))
	last := steps[1].(map[string]any)
	require.Empty(t, last["symbols_added"])
	require.Empty(t, last["symbols_removed"])
	require.Nil(t, last["impact"])
	require.Empty(t, last["test_targets"])
}

func TestPreviewEditSignatureRoutedWorktree(t *testing.T) {
	stack := newViewStack(t)
	require.NoError(t, writeSeedFile(filepath.Join(stack.worktreeRoot, "edit.go"), "package repo\n\nfunc New() {}\n"))
	const target = "repo/edit.go::New" // Only exists on the selected checkout.
	visible := viewRepoNode("repo/use_test.go::TestNew", "TestNew", graph.KindFunction, "repo/use_test.go", 3)
	masked := viewRepoNode("repo/keep.go::BaseOnly", "BaseOnly", graph.KindFunction, "repo/keep.go", 6)
	stack.store.AddBatch([]*graph.Node{visible, masked}, []*graph.Edge{
		{From: visible.ID, To: target, Kind: graph.EdgeCalls, FilePath: visible.FilePath, Confidence: 1},
		{From: masked.ID, To: target, Kind: graph.EdgeCalls, FilePath: masked.FilePath, Confidence: 1},
	})
	res, err := stack.callHandler(t, stack.worktreeRoot, "preview_edit", map[string]any{
		"workspace_edit": buildSingleFileEdit("repo/edit.go", "package repo\n\nfunc New(n int) {}\n"), "diagnostics": false,
	}, stack.srv.handlePreviewEdit)
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	out := unmarshalResult(t, res)
	require.Empty(t, out["symbols_removed"])
	require.Empty(t, out["broken_callers"])
	require.Equal(t, []any{visible.FilePath}, out["test_targets"])
	require.Equal(t, float64(1), out["impact"].(map[string]any)["total_affected"])
}

func TestEditSignatureRoutedWorktreeURI(t *testing.T) {
	stack := newViewStack(t)
	path := filepath.Join(stack.worktreeRoot, "edit.go")
	require.NoError(t, writeSeedFile(path, "package repo\n\nfunc New() {}\n"))
	res, err := stack.callHandler(t, stack.worktreeRoot, "change_contract", map[string]any{
		"source": "edit", "workspace_edit": buildSingleFileEdit(nativeFileURI(path), "package repo\n\nfunc New(n int) {}\n"), "format": "json",
	}, stack.srv.handleChangeContract)
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	var envelope changeEnvelope
	require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &envelope))
	require.ElementsMatch(t, []changedSymbolRef{
		{ID: "repo/edit.go::New", Name: "New", Kind: string(graph.KindFunction), File: "repo/edit.go"},
		{ID: "repo/edit.go::New#param:n", Name: "n", Kind: string(graph.KindParam), File: "repo/edit.go"},
	}, envelope.ChangedSymbols)
}

func TestPreviewEditUnverifiedParameterType(t *testing.T) {
	s, _ := setupMoveInlineRepo(t, map[string]string{"target.go": "package p\n\ntype Request struct{}\n"})
	// A cross-file inferred annotation with no corroborating owner reference.
	const owner = "consumer.go::Handle"
	const param = owner + "#param:req"
	s.graph.AddNode(&graph.Node{ID: owner, Name: "Handle", Kind: graph.KindFunction, FilePath: "consumer.go", Language: "go"})
	s.graph.AddNode(&graph.Node{ID: param, Name: "req", Kind: graph.KindParam, FilePath: "consumer.go", Language: "go", Meta: map[string]any{"position": 0, "type": "Request"}})
	s.graph.AddEdge(&graph.Edge{From: param, To: owner, Kind: graph.EdgeParamOf, Origin: graph.OriginASTResolved})
	s.graph.AddEdge(&graph.Edge{From: param, To: "target.go::Request", Kind: graph.EdgeTypedAs, Origin: graph.OriginASTInferred, Confidence: 0.6})
	res := callToolByName(t, s, t.Context(), "preview_edit", map[string]any{
		"workspace_edit": buildSingleFileEdit("target.go", "package p\n"), "diagnostics": false,
	})
	require.False(t, res.IsError, toolResultText(res))
	impact := unmarshalResult(t, res)["impact"].(map[string]any)
	require.Equal(t, float64(1), impact["total_affected"])
	require.Equal(t, float64(1), impact["inferred_count"])
	direct := impact["by_depth"].(map[string]any)["1"].([]any)
	require.Len(t, direct, 1)
	row := direct[0].(map[string]any)
	require.Equal(t, owner, row["id"])
	require.Equal(t, "INFERRED", row["confidence_label"])
	require.Equal(t, true, row["inferred_parameter_type"])
	require.Equal(t, true, impact["unverified_parameter_type"])
	require.Equal(t, "LOW", impact["risk"])
	require.NotEqual(t, true, impact["lower_bound"])
	require.Equal(t, true, impact["complete"])
	require.Equal(t, false, impact["truncated"])
}

func TestSimulationIncompleteParameterOwnership(t *testing.T) {
	const param = "target.go::Target#param:n"
	for _, scenario := range []string{"missing", "non-callable", "ambiguous", "overflow", "base overflow"} {
		t.Run(scenario, func(t *testing.T) {
			s := simulationSignatureServer(t, "n int", "1")
			switch scenario {
			case "missing", "non-callable":
				require.True(t, s.graph.RemoveEdge(param, "target.go::Target", graph.EdgeParamOf))
				if scenario == "non-callable" {
					s.graph.AddEdge(&graph.Edge{From: param, To: param, Kind: graph.EdgeParamOf})
				}
			case "ambiguous":
				s.graph.AddEdge(&graph.Edge{From: param, To: "caller.go::Caller", Kind: graph.EdgeParamOf})
			default:
				// No independent signature: the only proof of Target must
				// come from a completed parameter batch.
				target := *s.graph.GetNode("target.go::Target")
				target.Meta = nil
				s.graph.AddNode(&target)
				// Leave just one row for the simulated side, or cut the
				// first batch even though its owner row was already seen.
				filler := analysis.ImpactNeighborLimit - len(s.graph.GetOutEdges(param)) - 1
				if scenario == "base overflow" {
					filler += 2
				}
				for i := range filler {
					s.graph.AddEdge(&graph.Edge{From: param, To: fmt.Sprintf("target.go::Value%d", i), Kind: graph.EdgeReads})
				}
			}
			raw := buildSingleFileEdit("target.go", "package p\n\nfunc Target(other int) {}\n")
			res := callToolByName(t, s, t.Context(), "preview_edit", map[string]any{"workspace_edit": raw, "diagnostics": false})
			require.False(t, res.IsError, toolResultText(res))
			out := unmarshalResult(t, res)
			require.Equal(t, []any{param}, out["symbols_removed"])
			impact := out["impact"].(map[string]any)
			if scenario == "base overflow" {
				require.Equal(t, false, impact["assessed"])
				require.NotContains(t, impact, "total_affected")
			} else {
				requireSignatureImpact(t, out)
			}
			for _, result := range []map[string]any{out, impact} {
				require.Equal(t, false, result["complete"])
				require.Equal(t, true, result["lower_bound"])
				require.Equal(t, strings.Contains(scenario, "overflow"), result["truncated"])
				require.Contains(t, fmt.Sprint(result["incomplete_reasons"]), "parameter ownership")
			}
		})
	}
}

func TestSimulationPartialOwnershipAcrossFiles(t *testing.T) {
	s, _ := setupMoveInlineRepo(t, map[string]string{
		"a.go":   "package p\nfunc A(n int) {}\n",
		"b.go":   "package p\nfunc B(n int) {}\n",
		"use.go": "package p\nfunc UseA() { A(1) }\nfunc UseB() { B(1) }\n",
	})
	s.indexer.ResolveAll()
	for _, id := range []string{"a.go::A", "b.go::B"} {
		n := *s.graph.GetNode(id)
		n.Meta = nil // isolate parameter evidence from declaration text
		s.graph.AddNode(&n)
	}
	s.graph.AddEdge(&graph.Edge{From: "b.go::B#param:n", To: "a.go::A", Kind: graph.EdgeParamOf})
	raw := workspaceEditJSON(t, map[string]string{
		"a.go": "package p\nfunc A(n string) {}\n",
		"b.go": "package p\nfunc B(n string) {}\n",
	})
	res := callToolByName(t, s, t.Context(), "preview_edit", map[string]any{"workspace_edit": raw, "diagnostics": false})
	require.False(t, res.IsError, toolResultText(res))
	out := unmarshalResult(t, res)
	require.Equal(t, false, out["complete"])
	require.Equal(t, false, out["truncated"])
	impact := out["impact"].(map[string]any)
	require.Equal(t, float64(1), impact["total_affected"])
	require.Equal(t, "use.go::UseA", impact["by_depth"].(map[string]any)["1"].([]any)[0].(map[string]any)["id"])
}

// Reject a second base projection. The staged membership is authoritative,
// even when a later metadata query returns only a subset of the bodies.
type simulationInventoryGap struct {
	*graph.Graph
	read bool
}

func (g *simulationInventoryGap) FindFileNodesBounded(ctx context.Context, path string, scope graph.LocalizationNodeScope, limit int) (graph.BoundedNodeProjection, error) {
	if g.read {
		return graph.BoundedNodeProjection{}, errors.New("unexpected second projection")
	}
	g.read = true
	return g.Graph.FindFileNodesBounded(ctx, path, scope, limit)
}

func (g *simulationInventoryGap) GetNodesByIDsContext(_ context.Context, ids []string) (map[string]*graph.Node, error) {
	nodes := g.GetNodesByIDs(ids)
	if nodes["target.go::Target"] != nil {
		delete(nodes, "target.go::Target")
		delete(nodes, "target.go::Target#param:n")
		return nodes, errors.New("private storage failure")
	}
	return nodes, nil
}

func TestSimulationPartialInventory(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	s.graph.AddNode(&graph.Node{ID: "target.go::Gone", FilePath: "target.go", Kind: graph.KindFunction, Name: "Gone"})
	s.graph.AddEdge(&graph.Edge{From: "caller.go::Caller", To: "target.go::Gone", Kind: graph.EdgeCalls, Confidence: 1})
	s.graph = &simulationInventoryGap{Graph: s.graph.(*graph.Graph)}
	res := callToolByName(t, s, t.Context(), "preview_edit", map[string]any{
		"workspace_edit": buildSingleFileEdit("target.go", "package p\n\nfunc Target(n string) {}\n"), "diagnostics": false,
	})
	require.False(t, res.IsError, toolResultText(res))
	require.NotContains(t, toolResultText(res), "private storage")
	out := unmarshalResult(t, res)
	require.Equal(t, false, out["complete"])
	require.Equal(t, false, out["truncated"])
	require.Empty(t, out["symbols_added"])
	require.Empty(t, out["symbols_renamed"])
	require.Equal(t, []any{"target.go::Gone"}, out["symbols_removed"])
	require.Equal(t, "target.go::Gone", out["broken_callers"].([]any)[0].(map[string]any)["target_id"])
	requireSignatureImpact(t, out)
}

func TestSimulationPartialHighRiskPreview(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	s.graph = &simulationInventoryGap{Graph: s.graph.(*graph.Graph)}
	const id = "target.go::Target"
	diff := &analysis.DiffResult{ChangedSymbols: []analysis.ChangedSymbol{{ID: id}}}
	rows := make([]analysis.ImpactEntry, highRiskD1Threshold)
	rows[len(rows)-1].InferredParameterType = true
	impact := map[string]*analysis.ImpactResult{id: {ByDepth: map[int][]analysis.ImpactEntry{1: rows}, InferredCount: 1}}
	previews, err := s.highRiskPreviews(t.Context(), diff, impact)
	require.NoError(t, err)
	require.Empty(t, previews)
	rows[len(rows)-1].InferredParameterType = false
	impact[id].InferredCount = 0
	previews, err = s.highRiskPreviews(t.Context(), diff, impact)
	require.NoError(t, err)
	require.Len(t, previews, 1)
	require.False(t, previews[0].Complete)
	require.True(t, previews[0].LowerBound)
	require.Contains(t, previews[0].Summary, "partial")
}

func TestSimulationPartialConsumers(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	const target = "target.go::Target"
	require.True(t, s.graph.RemoveEdge(target+"#param:n", target, graph.EdgeParamOf))
	edit := buildSingleFileEdit("target.go", "package p\n\nfunc Target(n string) {}\n")
	p := lowerWorkspaceEditPrediction(t, s, edit)
	require.Contains(t, p.changedIDs, target)
	require.True(t, p.impact.LowerBound)
	require.False(t, p.impact.Truncated)
	require.Equal(t, 2, p.impact.TotalAffected)
	env := s.assembleEnvelope(t.Context(), p, nil)
	require.Equal(t, verdictWarn, env.Verdict)
	require.Equal(t, false, env.Blast["complete"])
	require.Contains(t, fmt.Sprint(env.Reasons), "parameter ownership")
	p.riskGate = true
	env = s.assembleEnvelope(t.Context(), p, nil)
	require.Equal(t, verdictRefuse, env.Verdict)
	require.Contains(t, fmt.Sprint(env.Reasons), "required risk-gate targets")

	for _, tc := range []struct{ edit, want string }{
		{edit, prReviewWarn},
		{buildSingleFileEdit("target.go", "package p\n"), prReviewBlock},
	} {
		sim, gate, err := s.buildPRReviewSimulation(t.Context(), makeReq("pr_review_context", map[string]any{
			"session_id": "simulation-review", "edits": "[" + tc.edit + "]",
		}))
		require.NoError(t, err)
		require.True(t, sim.Ran)
		require.False(t, sim.Complete)
		require.Equal(t, false, sim.Steps[0]["complete"])
		require.Equal(t, true, sim.Cumulative["lower_bound"])
		require.Equal(t, tc.want, gate.Status)
	}
}

func TestSimulationPartialKeepAndUndo(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	s.SetOverlayManager(daemon.NewOverlayManager(time.Minute))
	const session = "simulation-keep"
	ctx := WithSessionID(t.Context(), session)
	s.graph.AddEdge(&graph.Edge{From: "target.go::Target#param:n", To: "caller.go::Caller", Kind: graph.EdgeParamOf})
	for i, typ := range []string{"string", "int"} {
		content := "package p\n\nfunc Target(n " + typ + ") {}\n"
		res := callToolByName(t, s, ctx, "simulate_chain", map[string]any{
			"steps":           "[" + buildSingleFileEdit("target.go", content) + "]",
			"inherit_overlay": true, "keep": true, "diagnostics": true,
		})
		require.False(t, res.IsError, toolResultText(res))
		out := unmarshalResult(t, res)
		require.Equal(t, true, out["kept"])
		require.Equal(t, i == 1, out["complete"])
		step := out["steps"].([]any)[0].(map[string]any)
		require.Contains(t, step, "diagnostics_summary")
		if i == 0 {
			requireSignatureImpact(t, step)
		} else {
			require.Nil(t, step["impact"])
		}
		files, err := s.overlays.Files(session)
		require.NoError(t, err)
		require.Len(t, files, 1)
		require.Equal(t, content, files["target.go"].Content)
	}
}

func TestSimulationStopPromotesReportedSnapshot(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	s.SetOverlayManager(daemon.NewOverlayManager(time.Minute))
	first := "package p\n\nfunc Target(n string) {}\n"
	edits := []lsp.WorkspaceEdit{
		fullFileSimulationEdit("target.go", first),
		fullFileSimulationEdit("later.go", "package p\nfunc Later() {}\n"),
	}
	for _, stop := range []bool{true, false} {
		session := fmt.Sprintf("stop-%v", stop)
		ctx := WithSessionID(t.Context(), session)
		report := simulationChainReport{
			stopOnError: stop, stoppedAt: -1,
			diagnose: func(_ *simulation, i int) []map[string]any {
				if i != 0 {
					return nil
				}
				return []map[string]any{{"diagnostics": []map[string]any{{"severity": 1}}}}
			},
		}
		sim, err := s.simulateSteps(ctx, edits, false, &report)
		require.NoError(t, err)
		id, err := s.persistSimulationOverlay(ctx, sim)
		require.NoError(t, err)
		require.Equal(t, session, id)
		files, err := s.overlays.Files(session)
		require.NoError(t, err)
		if stop {
			require.Equal(t, 0, report.stoppedAt)
			require.Len(t, report.steps, 1)
			require.Equal(t, []string{"target.go"}, sim.cumulative["files_touched"])
			require.Len(t, files, 1)
			require.Equal(t, first, files["target.go"].Content)
		} else {
			require.Equal(t, -1, report.stoppedAt)
			require.Len(t, files, 2)
			require.Contains(t, sim.cumulative["symbols_added"], "later.go::Later")
		}
	}
}

// End just the analysis context at a specific read. No timers or sleeps.
type simulationPhaseStore struct {
	*graph.Graph
	phase string
	stop  context.CancelFunc
}

func (g *simulationPhaseStore) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	if g.phase == "inventory" {
		g.stop()
		return nil, ctx.Err()
	}
	return g.GetNodesByIDs(ids), nil
}

func (g *simulationPhaseStore) BFSContext(ctx context.Context, seeds []string, dir graph.Direction, kinds []graph.EdgeKind, depth, limit int) ([]graph.BFSHop, error) {
	if g.phase == "caller" && seeds[0] == "f.go::B" {
		g.stop()
		return nil, ctx.Err()
	}
	return g.BFS(seeds, dir, kinds, depth, limit)
}

func (g *simulationPhaseStore) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if q.Accept != nil && (g.phase == "owners" && q.Outgoing && q.Accept(graph.EdgeParamOf) ||
		g.phase == "implementors" && !q.Outgoing && q.Accept(graph.EdgeImplements) && !q.Accept(graph.EdgeCalls) ||
		g.phase == "impact" && !q.Outgoing && q.Accept(graph.EdgeCalls)) {
		g.stop()
	}
	return g.Graph.ReadImpactEdges(ctx, ids, q)
}

func TestSimulationBudgetRetainsCompletedChecks(t *testing.T) {
	for _, phase := range []string{"before", "inventory", "owners", "caller", "implementors", "impact"} {
		t.Run(phase, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			g := &simulationPhaseStore{Graph: graph.New(), phase: phase, stop: stop}
			a := &graph.Node{ID: "f.go::A", FilePath: "f.go", Name: "A", Kind: graph.KindFunction}
			b := &graph.Node{ID: "f.go::B", FilePath: "f.go", Name: "B", Kind: graph.KindMethod}
			param := &graph.Node{ID: "f.go::A#param:n", FilePath: "f.go", Name: "n", Kind: graph.KindParam}
			caller := &graph.Node{ID: "c.go::Caller", FilePath: "c.go", Name: "Caller", Kind: graph.KindFunction}
			g.AddBatch([]*graph.Node{a, b, param, caller}, []*graph.Edge{
				{From: param.ID, To: a.ID, Kind: graph.EdgeParamOf},
				{From: caller.ID, To: a.ID, Kind: graph.EdgeCalls},
				{From: caller.ID, To: b.ID, Kind: graph.EdgeCalls},
				{From: caller.ID, To: b.ID, Kind: graph.EdgeImplements},
			})
			s := &Server{graph: g, engine: query.NewEngine(g)}
			step := simulationStep{}
			if phase == "before" {
				stop()
			}
			s.analyzeSimulationStep(ctx, &step, graph.NewOverlayLayer(), map[string]*graph.Node{a.ID: a, b.ID: b, param.ID: param})
			require.Equal(t, []string{a.ID, b.ID}, step.impactSeeds)
			result := step.report()
			require.Equal(t, true, result["lower_bound"])
			require.Equal(t, true, result["truncated"])
			require.Equal(t, false, result["complete"])
			require.Contains(t, result["summary"], "deadline")
			require.Equal(t, phase == "impact", result["impact"].(map[string]any)["assessed"])
			switch phase {
			case "caller":
				require.Len(t, step.brokenCallers, 1)
				require.Equal(t, a.ID, step.brokenCallers[0]["target_id"])
			case "implementors":
				require.Len(t, step.brokenCallers, 2)
			case "impact":
				require.Len(t, step.brokenImplementors, 1)
				require.Equal(t, caller.ID, step.brokenImplementors[0]["implementor_id"])
			}
		})
	}
}

func TestSimulationBoundedImplementors(t *testing.T) {
	g := graph.New()
	target := &graph.Node{ID: "api.go::Run", Name: "Run", Kind: graph.KindMethod}
	visible := &graph.Node{ID: "impl.go::Run", Name: "Run", Kind: graph.KindMethod}
	g.AddBatch([]*graph.Node{target, visible}, []*graph.Edge{
		{From: visible.ID, To: target.ID, Kind: graph.EdgeImplements},
		{From: "hidden", To: target.ID, Kind: graph.EdgeImplements},
	})
	for i := range analysis.ImpactNeighborLimit {
		g.AddEdge(&graph.Edge{From: fmt.Sprintf("reader%d", i), To: target.ID, Kind: graph.EdgeReads})
	}
	var step simulationStep
	step.checkImplementors(t.Context(), g, []string{target.ID}, map[string]*graph.Node{target.ID: target})
	require.Len(t, step.brokenImplementors, 1)
	require.Equal(t, visible.ID, step.brokenImplementors[0]["implementor_id"])
	require.True(t, step.issues.truncated())
	require.NotContains(t, fmt.Sprint(step.report()), "hidden")
}

func TestSimulationUnsupportedFileCoverage(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	s.SetOverlayManager(daemon.NewOverlayManager(time.Minute))
	s.memories = newMemoryManager("", "")
	t.Setenv("GORTEX_RISK_GATE_MIN_CALLERS", "1")
	ackRiskSymbols(t, s, "target.go::Target")
	files := map[string]string{"LICENSE": "Example terms\n", "go.sum": "example.com/lib v1.0.0 h1:hash\n"}
	for _, mixed := range []bool{false, true} {
		if mixed {
			files["target.go"] = "package p\n\nfunc Target(n string) {}\n"
		}
		edit := workspaceEditJSON(t, files)
		out := unmarshalResult(t, callToolByName(t, s, t.Context(), "preview_edit", map[string]any{
			"workspace_edit": edit, "diagnostics": false,
		}))
		require.Equal(t, true, out["complete"], "%v", out)
		require.Contains(t, out["touched_files"], "LICENSE")
		require.Contains(t, out["overlay_paths"], "go.sum")
		if mixed {
			requireSignatureImpact(t, out)
		}
		env := contractEnvelope(t, s, map[string]any{"source": "edit", "workspace_edit": edit, "risk_gate": true})
		require.False(t, hasErrorRiskGate(env), "%+v", env.Reasons)
		require.NotEqual(t, verdictRefuse, env.Verdict)
	}

	ctx := WithSessionID(t.Context(), "non-code")
	out := unmarshalResult(t, callToolByName(t, s, ctx, "simulate_chain", map[string]any{
		"steps": "[" + workspaceEditJSON(t, files) + "]", "diagnostics": false, "keep": true,
	}))
	require.Equal(t, true, out["complete"])
	require.Equal(t, true, out["kept"])
	kept, err := s.overlays.Files("non-code")
	require.NoError(t, err)
	for path, content := range files {
		require.Equal(t, content, kept[path].Content)
	}

	// The same extension is not exempt if the old content was indexed.
	s.graph.AddNode(&graph.Node{ID: "LICENSE::Prior", FilePath: "LICENSE", Name: "Prior", Kind: graph.KindFunction})
	env := contractEnvelope(t, s, map[string]any{"source": "edit", "workspace_edit": workspaceEditJSON(t, files), "risk_gate": true})
	require.Equal(t, verdictRefuse, env.Verdict)
	require.True(t, hasErrorRiskGate(env))
	require.Equal(t, false, env.Blast["complete"])
}

func TestSimulationUnsupportedFileRequiresCheckedAbsence(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	for _, tc := range []struct {
		name string
		rows graph.BoundedNodeProjection
		err  error
	}{
		{name: "read failure", err: errors.New("private projection failure")},
		{name: "cut", rows: graph.BoundedNodeProjection{Truncated: true}},
		{name: "indexed only in the selected checkout", rows: overlayLayerProjection(1, 1, "LICENSE")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := &overlayLayerTestStore{Store: s.graph}
			selected.fileFn = func(context.Context, string, graph.LocalizationNodeScope, int) (graph.BoundedNodeProjection, error) {
				return tc.rows, tc.err
			}
			ctx := withRequestView(t.Context(), &requestView{reader: selected})
			res, err := s.handlePreviewEdit(ctx, makeReq("preview_edit", map[string]any{
				"workspace_edit": buildSingleFileEdit("LICENSE", "Updated terms\n"), "diagnostics": false,
			}))
			require.NoError(t, err)
			require.False(t, res.IsError, toolResultText(res))
			out := unmarshalResult(t, res)
			require.Equal(t, false, out["complete"])
			require.Equal(t, false, out["impact"].(map[string]any)["assessed"])
			require.NotContains(t, toolResultText(res), "private projection failure")
			require.Len(t, selected.fileCalls, 1)
			require.Equal(t, 1, selected.fileCalls[0].limit)
		})
	}
}

func TestSimulationUnmappedInheritedBuffer(t *testing.T) {
	s, _ := setupContractMultiRepoServer(t, "api", "worker")
	s.SetOverlayManager(daemon.NewOverlayManager(time.Minute))
	const session = "unmapped"
	require.NoError(t, s.overlays.RegisterWithID(session, ""))
	require.NoError(t, s.overlays.Push(session, daemon.OverlayFile{Path: "unmapped/file.go", Content: "package elsewhere\n"}, nil))
	res, err := s.handleSimulateChain(WithSessionID(t.Context(), session), makeReq("simulate_chain", map[string]any{
		"steps":           "[" + buildSingleFileEdit("api/new.go", "package main\nfunc Added() {}\n") + "]",
		"inherit_overlay": true, "diagnostics": false, "keep": true,
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	out := unmarshalResult(t, res)
	require.Equal(t, true, out["kept"])
	require.Equal(t, false, out["complete"])
	require.Equal(t, false, out["truncated"])
	require.Contains(t, out["cumulative"].(map[string]any)["symbols_added"], "api/new.go::Added")
}

func TestSimulationInvalidBuffersCannotBeKept(t *testing.T) {
	s, _, _, _ := setupOverlayServer(t)
	const session = "invalid-buffer"
	ctx := WithSessionID(t.Context(), session)
	require.NoError(t, s.overlays.RegisterWithID(session, ""))
	outside := filepath.Join(t.TempDir(), "outside.go")
	good := buildSingleFileEdit("target.go", "package main\nfunc Added() {}\n")
	for _, bad := range []string{
		buildSingleFileEdit(outside, ""), buildSingleFileEdit("file://%zz", ""),
		buildSingleFileEdit("untitled://scratch", ""),
		`{"changes":{"new.go":[{"range":{"start":{"line":-1},"end":{"line":0}},"newText":"package p"}]}}`,
	} {
		res, err := s.handleSimulateChain(ctx, makeReq("simulate_chain", map[string]any{
			"steps": "[" + good + "," + bad + "]", "diagnostics": false, "keep": true,
		}))
		require.NoError(t, err)
		require.True(t, res.IsError)
		files, err := s.overlays.Files(session)
		require.NoError(t, err)
		require.Empty(t, files)
	}
	require.NoError(t, s.overlays.Push(session, daemon.OverlayFile{Path: outside, Content: "package other\n"}, nil))
	res, err := s.handleSimulateChain(ctx, makeReq("simulate_chain", map[string]any{
		"steps": "[" + good + "]", "inherit_overlay": true, "diagnostics": false, "keep": true,
	}))
	require.NoError(t, err)
	require.True(t, res.IsError)
	files, err := s.overlays.Files(session)
	require.NoError(t, err)
	require.NotContains(t, files, "target.go")
}

func TestSimulationCallerCutKeepsBreakage(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	for i := range 205 {
		id := fmt.Sprintf("use.go::Caller%d", i)
		s.graph.AddNode(&graph.Node{ID: id, Name: id, FilePath: "use.go", Kind: graph.KindFunction})
		s.graph.AddEdge(&graph.Edge{From: id, To: "target.go::Target", Kind: graph.EdgeCalls, Confidence: 1})
	}
	res, err := s.handlePreviewEdit(t.Context(), makeReq("preview_edit", map[string]any{
		"workspace_edit": buildSingleFileEdit("target.go", "package p\n"), "diagnostics": false,
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	out := unmarshalResult(t, res)
	broken := out["broken_callers"].([]any)
	require.NotEmpty(t, broken)
	require.LessOrEqual(t, len(broken), 200)
	require.Equal(t, true, out["truncated"])
	require.Contains(t, fmt.Sprint(out["incomplete_reasons"]), "broken caller")
}

type cancelParameterReadStore struct {
	*graph.Graph
	cancel context.CancelFunc
}

func (s *cancelParameterReadStore) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if q.Outgoing && q.Accept != nil && q.Accept(graph.EdgeParamOf) {
		s.cancel()
	}
	return s.Graph.ReadImpactEdges(ctx, ids, q)
}

func TestSimulationCancellationDuringParameterRead(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.graph = &cancelParameterReadStore{Graph: s.graph.(*graph.Graph), cancel: cancel}
	res, err := s.handleSimulateChain(ctx, makeReq("simulate_chain", map[string]any{
		"steps": "[" + buildSingleFileEdit("target.go", "package p\n\nfunc Target(n string) {}\n") + "]", "diagnostics": false,
	}))
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, res)
}
