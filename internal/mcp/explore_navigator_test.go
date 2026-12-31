//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func TestExploreNavigatorFacadeOptInKeepsTaskAdvisory(t *testing.T) {
	t.Setenv("GORTEX_NAVIGATOR", "off")
	srv, dir := setupTestServer(t)
	task := "how does main call helper"
	call := func(options map[string]any, path string) exploreTaskEnvelope {
		t.Helper()
		result := callFacadeThroughMiddleware(t, srv, t.Context(), "explore", map[string]any{
			"operation": "task",
			"task":      task,
			"path":      path,
			"options":   options,
			"output":    map[string]any{"format": "json"},
		})
		require.False(t, result.IsError, toolResultText(result))
		text, ok := singleTextContent(result)
		require.True(t, ok)
		var env exploreTaskEnvelope
		require.NoError(t, json.Unmarshal([]byte(text), &env))
		return env
	}

	baseline := call(nil, "")
	require.Nil(t, baseline.Navigator)
	env := call(map[string]any{"navigator": navigatorCompact}, "")
	require.NotNil(t, env.Navigator)
	require.Equal(t, navigatorCompact, env.Navigator.Mode)
	require.Equal(t, localizationStateLocalized, env.Completion.State)
	require.Equal(t, "task", env.Completion.Scope)
	require.False(t, env.Terminal)
	require.False(t, env.Completion.Enforceable)
	require.NotEmpty(t, env.Targets)
	require.Equal(t, baseline.Symbols, env.Symbols)
	require.Subset(t, env.Files, baseline.Files)
	scoped := call(map[string]any{"navigator": navigatorCompact}, dir)
	require.Nil(t, scoped.Navigator)
	bodies := 0
	for _, row := range env.Targets {
		if len(row.SourceWindows) > 0 {
			bodies++
		}
		require.Contains(t, env.Symbols, row.ID)
		for _, window := range row.SourceWindows {
			require.GreaterOrEqual(t, window.StartLine, row.Line)
			require.LessOrEqual(t, window.EndLine, row.EndLine)
			require.Equal(t, window.EndLine-window.StartLine+1, len(strings.Split(window.Content, "\n")))
		}
	}
	require.Positive(t, bodies)
	require.LessOrEqual(t, bodies, navigatorBodyLimit)
}

func TestExploreNavigatorModeKeepsLocalizeOutOfThePilot(t *testing.T) {
	t.Setenv("GORTEX_NAVIGATOR", navigatorCompact)
	mode, err := exploreNavigatorMode(makeReq("explore", nil), true)
	require.NoError(t, err)
	require.Empty(t, mode)

	mode, err = exploreNavigatorMode(makeReq("explore", nil), false)
	require.NoError(t, err)
	require.Equal(t, navigatorCompact, mode)

	req := makeReq("explore", map[string]any{"navigator": "off"})
	mode, err = exploreNavigatorMode(req, false)
	require.NoError(t, err)
	require.Empty(t, mode)

	req = makeReq("explore", map[string]any{"navigator": navigatorCompact})
	_, err = exploreNavigatorMode(req, true)
	require.ErrorContains(t, err, "only on explore.task")

	req = makeReq("explore", map[string]any{"navigator": true})
	_, err = exploreNavigatorMode(req, false)
	require.ErrorContains(t, err, "must be compact")

	req = makeReq("explore", map[string]any{"navigator": navigatorCompact, "format": "text"})
	_, err = exploreNavigatorMode(req, false)
	require.ErrorContains(t, err, "requires JSON")

	t.Setenv("GORTEX_NAVIGATOR", "unknown")
	mode, err = exploreNavigatorMode(makeReq("explore", nil), false)
	require.NoError(t, err)
	require.Empty(t, mode)
}

func TestExploreNavigatorCapabilityIsTaskOnly(t *testing.T) {
	srv, _, _, _ := setupOverlayServer(t)
	for _, operation := range []string{"task", "localize"} {
		req := makeReq("capabilities", map[string]any{"domain": "explore", "operation": operation, "detail": "schema"})
		result, err := srv.handleCapabilities(t.Context(), req)
		require.NoError(t, err)
		properties := unmarshalResult(t, result)["input_schema"].(map[string]any)["properties"].(map[string]any)
		options := properties["options"].(map[string]any)["properties"].(map[string]any)
		if operation == "task" {
			require.Contains(t, options, "navigator")
			require.ElementsMatch(t, []string{"off", navigatorCompact}, options["navigator"].(map[string]any)["enum"])
		} else {
			require.NotContains(t, options, "navigator")
		}
	}
}

func TestNavigatorWindowsPreserveQuestionAlignedCoordinates(t *testing.T) {
	lines := make([]string, 160)
	for i := range lines {
		lines[i] = fmt.Sprintf("// filler %d", i)
	}
	lines[0] = "func resolveResponse() {"
	lines[40] = "  maxDurationMs := opts.Timeout"
	lines[118] = "  return eventSource.close()"
	windows := navigatorWindows(strings.Join(lines, "\n"), 200, exploreTerminalTerms("maxDurationMs closes eventSource"))
	require.NotEmpty(t, windows)
	require.LessOrEqual(t, len(windows), navigatorWindowLimit+1)
	var seen string
	for _, window := range windows {
		require.Equal(t, strings.Join(lines[window.StartLine-200:window.EndLine-199], "\n"), window.Content)
		seen += window.Content
	}
	require.Contains(t, seen, "maxDurationMs := opts.Timeout")
	require.Contains(t, seen, "return eventSource.close()")
	require.NotContains(t, seen, "// filler 95")
}

func TestNavigatorSharedCallerRequiresComplementaryEvidence(t *testing.T) {
	caller := navigatorTestNode("router.go", "routeRequest")
	decode := navigatorTestNode("router.go", "decodeHeader")
	verify := navigatorTestNode("router.go", "verifySignature")
	foreign := navigatorTestNode("other.go", "routeOther")
	targets := []exploreTarget{
		{node: decode, callers: []*graph.Node{caller, foreign}},
		{node: verify, callers: []*graph.Node{caller, foreign}},
	}
	task := "Why does the header decoder run before it can verify the signature?"
	callerFound, callees := navigatorSharedCaller(task, targets, nil, func(*graph.Node) bool { return true })
	require.Same(t, caller, callerFound)
	require.Equal(t, []string{decode.ID, verify.ID}, callees)

	callerFound, _ = navigatorSharedCaller(task, targets, []exploreTarget{{node: caller}}, func(*graph.Node) bool { return true })
	require.Nil(t, callerFound)
	callerFound, _ = navigatorSharedCaller(task, targets, nil, func(n *graph.Node) bool { return n != caller })
	require.Nil(t, callerFound)
	callerFound, _ = navigatorSharedCaller("How does the decoder handle the header?", targets, nil, func(*graph.Node) bool { return true })
	require.Nil(t, callerFound)

	ambiguous := navigatorTestNode("router.go", "routeOther")
	for i := range targets {
		targets[i].callers = append(targets[i].callers, ambiguous)
	}
	callerFound, _ = navigatorSharedCaller(task, targets, nil, func(*graph.Node) bool { return true })
	require.Nil(t, callerFound)
}

func TestNavigatorRelatedSourceReadsOnlyTheSharedCaller(t *testing.T) {
	srv, dir := setupTestServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "transport_queue.go"), []byte(`package main

func closeTransportQueue() {
	decodeHeader()
	verifySignature()
}

func decodeHeader() {}
func verifySignature() {}
`), 0o644))
	_, err := srv.indexer.Index(dir)
	require.NoError(t, err)
	ctx := t.Context()
	findFunction := func(name string) *graph.Node {
		for _, node := range srv.engineFor(ctx).FindSymbols(name) {
			if node.Kind == graph.KindFunction && node.Name == name {
				return node
			}
		}
		return nil
	}
	caller, decode, verify := findFunction("closeTransportQueue"), findFunction("decodeHeader"), findFunction("verifySignature")
	require.NotNil(t, caller)
	require.NotNil(t, decode)
	require.NotNil(t, verify)
	selection := &exploreSelection{targets: []exploreTarget{
		{node: decode, callers: []*graph.Node{caller}},
		{node: verify, callers: []*graph.Node{caller}},
	}}
	task := "Why does the header decoder run before it can verify the signature?"
	result := srv.navigatorRelatedSource(ctx, task, selection, nil)
	require.NotNil(t, result)
	require.Equal(t, caller.FilePath, result.File)
	require.Equal(t, caller.ID, result.Caller)
	require.Equal(t, []string{decode.ID, verify.ID}, result.Callees)
	require.Len(t, result.SourceWindows, 1)
	require.Equal(t, 3, result.SourceWindows[0].StartLine)
	require.Contains(t, result.SourceWindows[0].Content, "verifySignature()")
	require.NotContains(t, result.SourceWindows[0].Content, "func verifySignature()")

	selection.opts = query.QueryOptions{SearchNodeFilter: func(n *graph.Node) bool { return n.ID != caller.ID }}
	require.Nil(t, srv.navigatorRelatedSource(ctx, task, selection, nil))
}

func TestNavigatorBudgetPreservesIdentityAndCompletion(t *testing.T) {
	contract := exploreTaskCompletionContract()
	large := navigatorSourceWindow{StartLine: 10, EndLine: 10, Content: strings.Repeat("x", 1600)}
	small := navigatorSourceWindow{StartLine: 11, EndLine: 11, Content: "return owner()"}
	env := exploreTaskEnvelope{
		Task: "find owner", Files: []string{"owner.go"}, Symbols: []string{"owner.go::owner"},
		Targets: []exploreTaskTargetRow{{
			Rank: 1, ID: "owner.go::owner", File: "owner.go",
			SourceWindows: []navigatorSourceWindow{large, small, large},
		}},
		Completion: contract.Completion,
		Terminal:   contract.Terminal,
		Navigator:  &navigatorEvidencePlan{Mode: navigatorCompact},
	}
	body, err := marshalNavigatorEvidence(env, nil, 2200)
	require.NoError(t, err)
	require.LessOrEqual(t, len(body), 2200)
	var got exploreTaskEnvelope
	require.NoError(t, json.Unmarshal(body, &got))
	require.True(t, got.Truncated)
	require.Equal(t, env.Symbols, got.Symbols)
	require.Equal(t, env.Completion, got.Completion)
	require.False(t, got.Terminal)
	require.Contains(t, got.Targets[0].SourceWindows, small)
}

func navigatorTestNode(file, name string) *graph.Node {
	return &graph.Node{
		ID: "repo/" + file + "::" + name, Name: name, Kind: graph.KindMethod,
		FilePath: "repo/" + file, RepoPrefix: "repo", StartLine: 1, EndLine: 2,
	}
}
