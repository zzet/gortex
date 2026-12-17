package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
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
	require.Equal(t, float64(0), impact["total_affected"])
	require.Equal(t, true, impact["unverified_parameter_type"])
	require.Equal(t, true, impact["lower_bound"])
	require.Equal(t, false, impact["complete"])
	require.Equal(t, false, impact["truncated"])
}

func TestSimulationIncompleteParameterOwnership(t *testing.T) {
	const param = "target.go::Target#param:n"
	for _, scenario := range []string{"ambiguous", "overflow"} {
		t.Run(scenario, func(t *testing.T) {
			s := simulationSignatureServer(t, "n int", "1")
			if scenario == "ambiguous" {
				s.graph.AddEdge(&graph.Edge{From: param, To: "caller.go::Caller", Kind: graph.EdgeParamOf})
			} else {
				// Leave just one row for the simulated side. Neither batch
				// alone overflows, but they must share a physical scan limit.
				filler := analysis.ImpactNeighborLimit - len(s.graph.GetOutEdges(param)) - 1
				for i := range filler {
					s.graph.AddEdge(&graph.Edge{From: param, To: fmt.Sprintf("target.go::Value%d", i), Kind: graph.EdgeReads})
				}
			}
			raw := buildSingleFileEdit("target.go", "package p\n\nfunc Target(other int) {}\n")
			res := callToolByName(t, s, t.Context(), "preview_edit", map[string]any{"workspace_edit": raw, "diagnostics": false})
			require.True(t, res.IsError, toolResultText(res))
			require.Contains(t, toolResultText(res), "parameter ownership")
		})
	}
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
