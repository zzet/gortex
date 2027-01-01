//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

func TestExploreTaskExplicitJSONReturnsStructuredEnvelope(t *testing.T) {
	srv, _ := setupTestServer(t)
	ctx := t.Context()

	// 1. Facade explore(operation:"task", output:{format:"json"}).
	facadeRes := callFacadeThroughMiddleware(t, srv, ctx, "explore", map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
		"output":    map[string]any{"format": "json"},
	})
	require.False(t, facadeRes.IsError, toolResultText(facadeRes))
	require.Nil(t, facadeRes.StructuredContent, "explore.task JSON must not duplicate payload in StructuredContent")
	require.Len(t, facadeRes.Content, 1)
	facadeText, ok := singleTextContent(facadeRes)
	require.True(t, ok)
	require.True(t, json.Valid([]byte(facadeText)), "expected valid JSON, got:\n%s", facadeText)

	var env exploreTaskEnvelope
	require.NoError(t, json.Unmarshal([]byte(facadeText), &env))
	require.Equal(t, "how does main call helper", env.Task)
	require.NotEmpty(t, env.Files)
	require.NotEmpty(t, env.Symbols)
	require.Equal(t, len(env.Symbols), len(env.Targets))
	require.NotEmpty(t, env.AnswerDraft)
	require.Equal(t, localizationStateLocalized, env.Completion.State)
	require.Equal(t, "task", env.Completion.Scope)
	require.Equal(t, "continue_task", env.Completion.RequiredAction)
	require.False(t, env.Terminal)
	for i, row := range env.Targets {
		require.Equal(t, i+1, row.Rank)
		require.Equal(t, env.Symbols[i], row.ID)
		require.NotEmpty(t, row.File)
		require.NotEmpty(t, row.Location)
	}
	// Verify neighbor IDs are surfaced on targets with call edges (main <-> helper).
	foundNeighbor := false
	for _, row := range env.Targets {
		if len(row.Callers) > 0 || len(row.Callees) > 0 {
			foundNeighbor = true
			break
		}
	}
	require.True(t, foundNeighbor, "expected callers or callees on ranked targets: %+v", env.Targets)

	// 2. Legacy explore(task:"...", format:"json").
	legacyHandler := srv.wrapToolHandler(srv.handleExplore)
	legacyRes, err := legacyHandler(ctx, makeReq("explore", map[string]any{
		"task":   "how does main call helper",
		"format": "json",
	}))
	require.NoError(t, err)
	require.False(t, legacyRes.IsError, toolResultText(legacyRes))
	require.Nil(t, legacyRes.StructuredContent, "legacy explore explicit JSON must not duplicate payload in StructuredContent")
	require.Len(t, legacyRes.Content, 1)
	legacyText, ok := singleTextContent(legacyRes)
	require.True(t, ok)
	var legacyEnv exploreTaskEnvelope
	require.NoError(t, json.Unmarshal([]byte(legacyText), &legacyEnv))
	require.Equal(t, env.Symbols, legacyEnv.Symbols)
	require.Equal(t, localizationStateLocalized, legacyEnv.Completion.State)
	require.False(t, legacyEnv.Terminal)

	// 3. Default omitted-format explore.task remains Markdown.
	defaultRes := callFacadeThroughMiddleware(t, srv, ctx, "explore", map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
	})
	require.False(t, defaultRes.IsError)
	defaultText, ok := singleTextContent(defaultRes)
	require.True(t, ok)
	require.False(t, json.Valid([]byte(defaultText)), "default explore.task must remain Markdown")
	require.Contains(t, defaultText, "EXPLORE — ")
	require.Contains(t, defaultText, "## Completion")

	// 4. Nil-outline fallback preserves full source budget identically to nil provider.
	targets := exploreTestTargets()
	withoutProvider := srv.buildExploreTaskEnvelope("retry backoff", targets, exploreDefaultBudgetTokens, 0, nil, nil)
	providerCalls := 0
	withNilOutline := srv.buildExploreTaskEnvelope("retry backoff", targets, exploreDefaultBudgetTokens, 0, nil, func([]exploreTarget) *localizationPageOutline {
		providerCalls++
		return nil
	})
	require.Equal(t, 1, providerCalls)
	rawWithout, err := json.Marshal(withoutProvider)
	require.NoError(t, err)
	rawWithNil, err := json.Marshal(withNilOutline)
	require.NoError(t, err)
	require.JSONEq(t, string(rawWithout), string(rawWithNil))
}

func TestExploreTaskExplicitJSONSelfFitsExplicitMaxBytes(t *testing.T) {
	srv := &Server{}
	longBody := "func Retry(ctx context.Context) error {\n" +
		strings.Repeat("\t// backoff retry jitter delay logic step\n", 14) +
		"\treturn nil\n}"
	makeNeighbors := func(prefix string, count int) []*graph.Node {
		out := make([]*graph.Node, 0, count)
		for i := 0; i < count; i++ {
			out = append(out, &graph.Node{
				ID:       fmt.Sprintf("pkg/very/long/neighbor/path/%s_%02d.go::CallerOrCalleeLongSymbolName%02d", prefix, i, i),
				Name:     fmt.Sprintf("%s_%02d", prefix, i),
				Kind:     graph.KindFunction,
				FilePath: fmt.Sprintf("pkg/very/long/neighbor/path/%s_%02d.go", prefix, i),
			})
		}
		return out
	}
	targets := []exploreTarget{
		{
			node: &graph.Node{
				ID: "retry.go::Retry", Name: "Retry", Kind: graph.KindFunction,
				FilePath: "retry.go", StartLine: 10, EndLine: 30, Language: "go",
			},
			source:  longBody,
			callers: makeNeighbors("callerA", 4),
			callees: makeNeighbors("calleeA", 4),
		},
		{
			node: &graph.Node{
				ID: "backoff.go::Backoff", Name: "Backoff", Kind: graph.KindFunction,
				FilePath: "backoff.go", StartLine: 5, EndLine: 25, Language: "go",
			},
			source:  strings.ReplaceAll(longBody, "Retry", "Backoff"),
			callers: makeNeighbors("callerB", 4),
			callees: makeNeighbors("calleeB", 4),
		},
	}
	outlineRows := make([]localizationOutlineRow, 0, 20)
	for i := 0; i < 20; i++ {
		outlineRows = append(outlineRows, localizationOutlineRow{
			Name: fmt.Sprintf("RetryDeclaration%02d", i),
			Line: i + 1,
			Kind: "f",
		})
	}
	provider := exploreTaskOutlineProvider(func([]exploreTarget) *localizationPageOutline {
		return &localizationPageOutline{
			Leading: &localizationFileOutline{File: "retry.go", Declared: len(outlineRows), Rows: outlineRows, all: outlineRows},
			Others: []*localizationFileOutline{
				{File: "backoff.go", Declared: len(outlineRows), Rows: outlineRows, all: outlineRows, rank: 1},
			},
		}
	})

	fullPayload := srv.buildExploreTaskEnvelope("retry backoff", targets, exploreMaxBudgetTokens, 0, nil, provider)
	fullBytes, err := json.Marshal(fullPayload)
	require.NoError(t, err)

	// Fit under a cap smaller than full source + outlines + neighbors, above mandatory skeleton floor.
	skeletonOnly := srv.buildExploreTaskEnvelope("retry backoff", targets, exploreMaxBudgetTokens, 1, nil, provider)
	skeletonBytes, err := json.Marshal(skeletonOnly)
	require.NoError(t, err)
	require.Less(t, len(skeletonBytes), len(fullBytes))

	capBytes := len(skeletonBytes) + 120
	require.Less(t, capBytes, len(fullBytes))
	fitted := srv.buildExploreTaskEnvelope("retry backoff", targets, exploreMaxBudgetTokens, capBytes, nil, provider)
	fittedBytes, err := json.Marshal(fitted)
	require.NoError(t, err)
	require.LessOrEqual(t, len(fittedBytes), capBytes, "expected fitted JSON <= %d bytes, got %d:\n%s", capBytes, len(fittedBytes), string(fittedBytes))

	var env exploreTaskEnvelope
	require.NoError(t, json.Unmarshal(fittedBytes, &env))
	require.True(t, env.Truncated)
	require.Len(t, env.Symbols, len(targets), "symbols must never be emptied")
	require.Len(t, env.Targets, len(targets), "len(symbols) must stay equal to len(targets)")
	require.Equal(t, []string{"retry.go::Retry", "backoff.go::Backoff"}, env.Symbols)
	require.NotEmpty(t, env.Files)
	require.NotEmpty(t, env.AnswerDraft)

	// Mandatory floor: even at maxBytes=1, ranked files, symbols, answer_draft, and target identity rows stay intact.
	var floorEnv exploreTaskEnvelope
	require.NoError(t, json.Unmarshal(skeletonBytes, &floorEnv))
	require.Equal(t, []string{"retry.go::Retry", "backoff.go::Backoff"}, floorEnv.Symbols)
	require.Len(t, floorEnv.Targets, 2)
	for i, row := range floorEnv.Targets {
		require.Equal(t, i+1, row.Rank)
		require.NotEmpty(t, row.ID)
		require.NotEmpty(t, row.Name)
		require.NotEmpty(t, row.Kind)
		require.NotEmpty(t, row.File)
		require.Greater(t, row.Line, 0)
		require.NotEmpty(t, row.Location)
		require.Empty(t, row.Source)
		require.Empty(t, row.Callers)
		require.Empty(t, row.Callees)
	}

	// Metadata-heavy + fields-filtered case: excluded callers/callees must not displace requested source.
	shortSourceTargets := []exploreTarget{
		{
			node:    targets[0].node,
			source:  "func Retry(ctx context.Context) error { return nil }",
			callers: makeNeighbors("heavyCaller", 12),
			callees: makeNeighbors("heavyCallee", 12),
		},
	}
	unfilteredNoCap := srv.buildExploreTaskEnvelope("Retry", shortSourceTargets, exploreMaxBudgetTokens, 0, nil, nil)
	unfilteredRaw, err := json.Marshal(unfilteredNoCap)
	require.NoError(t, err)
	fields := []string{"id", "name", "source"}
	filteredNoCap := srv.buildExploreTaskEnvelope("Retry", shortSourceTargets, exploreMaxBudgetTokens, 0, fields, nil)
	filteredRaw, err := json.Marshal(filteredNoCap)
	require.NoError(t, err)
	require.Less(t, len(filteredRaw), len(unfilteredRaw))

	// Choose a byte cap between filteredRaw and unfilteredRaw so unfiltered would overflow,
	// while the fields-filtered projection fits WITH source intact.
	midCap := len(filteredRaw) + 64
	require.Less(t, midCap, len(unfilteredRaw))
	filteredFitted := srv.buildExploreTaskEnvelope("Retry", shortSourceTargets, exploreMaxBudgetTokens, midCap, fields, nil)
	filteredFittedRaw, err := json.Marshal(filteredFitted)
	require.NoError(t, err)
	require.LessOrEqual(t, len(filteredFittedRaw), midCap)
	var projected map[string]any
	require.NoError(t, json.Unmarshal(filteredFittedRaw, &projected))
	projTargets, ok := projected["targets"].([]any)
	require.True(t, ok)
	require.Len(t, projTargets, 1)
	firstRow := projTargets[0].(map[string]any)
	require.Contains(t, firstRow["source"], "func Retry", "excluded callers/callees must not displace requested source")
	require.NotContains(t, firstRow, "callers")
	require.NotContains(t, firstRow, "callees")
}

func TestExploreTaskMarkdownHonorsExplicitMaxBytesThroughMiddleware(t *testing.T) {
	srv, _ := setupTestServer(t)
	ctx := t.Context()

	capped := callFacadeThroughMiddleware(t, srv, ctx, "explore", map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
		"output":    map[string]any{"max_bytes": 3000},
	})
	require.False(t, capped.IsError, toolResultText(capped))
	cappedText := resultText(capped)
	require.LessOrEqual(t, len(cappedText), 3000, "default Markdown explore.task must honor output.max_bytes")
	require.Contains(t, cappedText, "EXPLORE — ")
	require.Contains(t, cappedText, "helper", "ranked evidence must survive the cap")
	require.Contains(t, cappedText, "## Completion")
	require.Contains(t, cappedText, `"required_action": "continue_task"`, "completion contract must stay intact under the cap")
	require.False(t, json.Valid([]byte(cappedText)), "capped default explore.task must remain Markdown")

	continued := callFacadeThroughMiddleware(t, srv, ctx, "explore", map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
		"options":   map[string]any{"continue_task": true},
		"output":    map[string]any{"max_bytes": 3000},
	})
	require.False(t, continued.IsError, toolResultText(continued))
	continuedText := resultText(continued)
	require.LessOrEqual(t, len(continuedText), 3000, "continued explore.task must honor output.max_bytes")
	require.Contains(t, continuedText, "helper")
	require.Contains(t, continuedText, `"required_action": "continue_task"`)

	byTokens := callFacadeThroughMiddleware(t, srv, ctx, "explore", map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
		"output":    map[string]any{"max_tokens": 800},
	})
	require.False(t, byTokens.IsError, toolResultText(byTokens))
	byTokensText := resultText(byTokens)
	require.LessOrEqual(t, len(byTokensText), tokensToBytes(800), "tighter max_tokens must bound the reply in bytes")
	require.Contains(t, byTokensText, `"required_action": "continue_task"`)

	tiny := callFacadeThroughMiddleware(t, srv, ctx, "explore", map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
		"output":    map[string]any{"max_bytes": 200},
	})
	require.True(t, tiny.IsError, "cap below the mandatory minimum must refuse, got:\n%s", resultText(tiny))
	require.Contains(t, resultText(tiny), "does not fit the output budget of 200 bytes")

	optOut := callFacadeThroughMiddleware(t, srv, ctx, "explore", map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
		"output":    map[string]any{"max_bytes": 0},
	})
	require.False(t, optOut.IsError, toolResultText(optOut))
	require.Contains(t, resultText(optOut), "## Likely targets", "max_bytes:0 opt-out must keep the full uncapped rendering")
}

func TestExploreTaskJSONHonorsExplicitMaxBytesThroughMiddleware(t *testing.T) {
	srv, _ := setupTestServer(t)
	ctx := t.Context()

	capped := callFacadeThroughMiddleware(t, srv, ctx, "explore", map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
		"output":    map[string]any{"format": "json", "max_bytes": 8000},
	})
	require.False(t, capped.IsError, toolResultText(capped))
	text, ok := singleTextContent(capped)
	require.True(t, ok)
	require.LessOrEqual(t, len(text), 8000)
	require.True(t, json.Valid([]byte(text)), "expected valid JSON, got:\n%s", text)
	var env exploreTaskEnvelope
	require.NoError(t, json.Unmarshal([]byte(text), &env))
	require.NotEmpty(t, env.Symbols)
	require.Equal(t, len(env.Symbols), len(env.Targets), "mandatory identity floor must stay aligned")

	tiny := callFacadeThroughMiddleware(t, srv, ctx, "explore", map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
		"output":    map[string]any{"format": "json", "max_bytes": 10},
	})
	require.True(t, tiny.IsError, "JSON below the mandatory floor must refuse, got:\n%s", resultText(tiny))
	require.Contains(t, resultText(tiny), "does not fit the output budget of 10 bytes")
}

func TestGuardExploreTaskExplicitBudget(t *testing.T) {
	oversized := func() *mcp.CallToolResult {
		return &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent(strings.Repeat("a", 150))}}
	}
	markedCtx := func(req mcp.CallToolRequest, mark bool) context.Context {
		ctx := withExploreTaskBudgetMarker(withExplicitBudget(t.Context(), req))
		if mark {
			markCappedExploreTask(ctx)
		}
		return ctx
	}

	t.Run("refuses a marked oversized reply at its actual size", func(t *testing.T) {
		req := makeReq("explore", map[string]any{"task": "x", "max_bytes": 100})
		got := guardExploreTaskExplicitBudget(markedCtx(req, true), req, oversized())
		require.True(t, got.IsError)
		require.Contains(t, resultText(got), "does not fit the output budget of 100 bytes")
		require.Contains(t, resultText(got), "at least 150")
	})

	t.Run("leaves unmarked replies untouched", func(t *testing.T) {
		req := makeReq("explore", map[string]any{"task": "x", "max_bytes": 100})
		// Marker allocated but never set by a leaf (replay/localize), absent
		// entirely (no wrapper), and uncapped marked: all pass through.
		got := guardExploreTaskExplicitBudget(markedCtx(req, false), req, oversized())
		require.False(t, got.IsError)
		got = guardExploreTaskExplicitBudget(withExplicitBudget(t.Context(), req), req, oversized())
		require.False(t, got.IsError)
	})

	t.Run("marked task session notes ride in diagnostics, not content", func(t *testing.T) {
		live, _ := setupTestServer(t)
		sess := live.sessionFor(t.Context())
		require.NotNil(t, sess)
		arm := func() {
			sess.mu.Lock()
			sess.momentumReads = momentumReadThreshold - 1
			sess.momentumNudged = false
			sess.mu.Unlock()
		}
		req := makeReq("explore", map[string]any{"task": "x", "max_bytes": 3000})

		arm()
		unmarked := live.maybeAttachMomentumNote(t.Context(), "explore",
			&mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent("body")}})
		require.Len(t, unmarked.Content, 2, "unmarked replies keep the note in content")

		arm()
		marked := live.maybeAttachMomentumNote(markedCtx(req, true), "explore",
			&mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent("body")}})
		require.Len(t, marked.Content, 1, "marked capped task keeps content to the body")
		require.NotContains(t, resultText(marked), "Session note")
		diagnostics, ok := marked.Meta.AdditionalFields["diagnostics"].([]string)
		require.True(t, ok)
		require.Len(t, diagnostics, 1)
		require.Contains(t, diagnostics[0], "Session note")
	})
}

func quotedRetryBytes(t *testing.T, res *mcp.CallToolResult) int {
	t.Helper()
	require.True(t, res.IsError, toolResultText(res))
	_, after, found := strings.Cut(resultText(res), "at least ")
	require.True(t, found)
	var quoted int
	_, err := fmt.Sscanf(after, "%d", &quoted)
	require.NoError(t, err)
	return quoted
}

func TestExploreTaskCappedStaysBoundedWhileWarming(t *testing.T) {
	srv, _ := setupTestServer(t)
	srv.readinessBroadcaster = newReadinessBroadcaster(&fakeSpecificSender{}, zap.NewNop())
	srv.readinessBroadcaster.publish(map[string]any{"phase": "deferred_passes_all", "ready": false})
	ctx := t.Context()
	call := func(args map[string]any) *mcp.CallToolResult {
		return callFacadeThroughMiddleware(t, srv, ctx, "explore", args)
	}

	markdown := call(map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
		"output":    map[string]any{"max_bytes": 3000},
	})
	require.False(t, markdown.IsError, toolResultText(markdown))
	mdText := resultText(markdown)
	require.LessOrEqual(t, len(mdText), 3000, "warming must not push a capped Markdown task over its cap")
	require.Contains(t, mdText, "EXPLORE — ")
	require.NotContains(t, mdText, `"warming"`, "warming stays out of capped content")
	env, ok := markdown.Meta.AdditionalFields["warming"].(warmupEnvelope)
	require.True(t, ok, "warming envelope preserved typed in meta")
	require.Equal(t, "deferred_passes_all", env.Phase)
	require.Contains(t, markdown.Meta.AdditionalFields, "gortex_facade", "existing meta preserved")

	jsonRes := call(map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
		"output":    map[string]any{"format": "json", "max_bytes": 8000},
	})
	require.False(t, jsonRes.IsError, toolResultText(jsonRes))
	jsonText, ok := singleTextContent(jsonRes)
	require.True(t, ok)
	require.LessOrEqual(t, len(jsonText), 8000)
	require.True(t, json.Valid([]byte(jsonText)))
	require.NotContains(t, jsonText, `"warming"`, "warming key stays out of capped JSON content")
	_, ok = jsonRes.Meta.AdditionalFields["warming"].(warmupEnvelope)
	require.True(t, ok, "warming envelope preserved typed in meta for JSON too")

	tiny := call(map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
		"output":    map[string]any{"max_bytes": 200},
	})
	require.True(t, tiny.IsError, toolResultText(tiny))
	require.Contains(t, resultText(tiny), "does not fit the output budget of 200 bytes")
	retryBytes := quotedRetryBytes(t, tiny)
	require.Greater(t, retryBytes, 200)
	retry := call(map[string]any{
		"operation": "task",
		"task":      "how does main call helper",
		"output":    map[string]any{"max_bytes": retryBytes},
	})
	require.False(t, retry.IsError, toolResultText(retry))
	require.LessOrEqual(t, len(resultText(retry)), retryBytes, "retry at the quoted size must succeed while warming")
}

func TestExploreTaskCappedArgGuardRiderStaysOutOfContent(t *testing.T) {
	srv, _ := setupTestServer(t)
	h := srv.wrapToolHandler(func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if p := pendingArgGuardRider(ctx); p != nil {
			p.text = "Note: ignored unknown option: bogus_opt"
			p.ignored = "bogus_opt"
		}
		return srv.handleExplore(ctx, req)
	})

	markdown, err := h(withArgGuardRiderSlot(t.Context()), makeReq("explore", map[string]any{
		"task": "how does main call helper", "max_bytes": 3000,
	}))
	require.NoError(t, err)
	require.False(t, markdown.IsError, toolResultText(markdown))
	mdText := resultText(markdown)
	require.LessOrEqual(t, len(mdText), 3000)
	require.Contains(t, mdText, "EXPLORE — ")
	require.NotContains(t, mdText, "ignored unknown option", "arg-guard rider stays out of capped content")
	diagnostics, ok := markdown.Meta.AdditionalFields["diagnostics"].([]string)
	require.True(t, ok)
	require.Contains(t, diagnostics, "Note: ignored unknown option: bogus_opt")

	jsonRes, err := h(withArgGuardRiderSlot(t.Context()), makeReq("explore", map[string]any{
		"task": "how does main call helper", "format": "json", "max_bytes": 8000,
	}))
	require.NoError(t, err)
	require.False(t, jsonRes.IsError, toolResultText(jsonRes))
	jsonText, ok := singleTextContent(jsonRes)
	require.True(t, ok)
	require.LessOrEqual(t, len(jsonText), 8000)
	require.True(t, json.Valid([]byte(jsonText)))
	require.NotContains(t, jsonText, "bogus_opt", "ignored-option signal stays out of capped JSON content")
	diagnostics, ok = jsonRes.Meta.AdditionalFields["diagnostics"].([]string)
	require.True(t, ok)
	require.Contains(t, diagnostics, "Note: ignored unknown option: bogus_opt")
}

func TestExploreTaskCappedExclusionsStayVisibleAndRetryConverges(t *testing.T) {
	srv, _ := setupTestServer(t)
	prefix := `pending<repo>&"x"`
	fences := []store_sqlite.BareOwnerTransition{{
		BareOwnerObservation: store_sqlite.BareOwnerObservation{
			Graph: store_sqlite.DedicatedGraph{GraphID: "g1", RepoPrefix: prefix, FamilyID: "fam1"},
		},
		Phase: store_sqlite.BareOwnerRebuilding,
	}}
	ctx := withBareOwnerExclusions(t.Context(), fences)
	call := func(output map[string]any) *mcp.CallToolResult {
		return callFacadeThroughMiddleware(t, srv, ctx, "explore", map[string]any{
			"operation": "task",
			"task":      "how does main call helper",
			"output":    output,
		})
	}
	quoted := quotedRetryBytes(t, call(map[string]any{"max_bytes": 200}))
	markdown := call(map[string]any{"max_bytes": quoted})
	require.False(t, markdown.IsError, toolResultText(markdown))
	require.LessOrEqual(t, len(resultText(markdown)), quoted,
		"total bytes including the appended exclusion block must fit the quoted retry size")
	require.Contains(t, resultText(markdown), "Incomplete: this answer leaves out "+prefix,
		"exclusion note stays visible in Markdown content")
	require.Contains(t, resultText(markdown), "main.go::")

	// Cap below the reserve itself: the quote must be the true final size
	// (floor body + exact exclusion fragment), not an uncapped body.
	quoted = quotedRetryBytes(t, call(map[string]any{"format": "json", "max_bytes": 10}))
	jsonRes := call(map[string]any{"format": "json", "max_bytes": quoted})
	require.False(t, jsonRes.IsError, toolResultText(jsonRes))
	jsonText, ok := singleTextContent(jsonRes)
	require.True(t, ok)
	require.Equal(t, quoted, len(jsonText),
		"final delivered length must equal the size quoted at the sub-reserve cap")
	require.True(t, json.Valid([]byte(jsonText)))
	var obj map[string]any
	require.NoError(t, json.Unmarshal([]byte(jsonText), &obj))
	require.Equal(t, true, obj["incomplete"], "incomplete stays visible in capped JSON")
	require.Equal(t, []any{prefix}, obj["excluded_repositories"])
	require.NotEmpty(t, obj["symbols"], "nonempty targets survive the tight cap")
	encodedPrefixes, err := json.Marshal([]string{prefix})
	require.NoError(t, err)
	require.Contains(t, jsonText, `"excluded_repositories":`+string(encodedPrefixes),
		"exclusion prefixes are counted with exact JSON escaping")
}

func TestExploreTaskExplicitJSONEmptyResult(t *testing.T) {
	srv, _ := setupTestServer(t)
	res := callFacadeThroughMiddleware(t, srv, t.Context(), "explore", map[string]any{
		"operation": "task",
		"task":      "zzzzCompletelyUnmatchedSymbol99999",
		"output":    map[string]any{"format": "json"},
	})
	require.False(t, res.IsError, toolResultText(res))
	require.Len(t, res.Content, 1)
	text, ok := singleTextContent(res)
	require.True(t, ok)
	require.True(t, json.Valid([]byte(text)), "expected valid JSON, got:\n%s", text)

	var raw map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &raw))
	require.Equal(t, []any{}, raw["files"], "empty files must serialize as [] not null")
	require.Equal(t, []any{}, raw["symbols"], "empty symbols must serialize as [] not null")
	require.Equal(t, []any{}, raw["targets"], "empty targets must serialize as [] not null")
	require.Equal(t, []any{}, raw["answer_draft"], "empty answer_draft must serialize as [] not null")

	var env exploreTaskEnvelope
	require.NoError(t, json.Unmarshal([]byte(text), &env))
	require.Equal(t, localizationStateLocalized, env.Completion.State)
	require.Equal(t, "task", env.Completion.Scope)
	require.False(t, env.Terminal)
	require.Contains(t, env.Message, "No ranked symbols matched")
}

func TestExploreTaskExplicitJSONMergesViewAndWarmingRidersAsJSON(t *testing.T) {
	t.Run("view rider merges freshness JSON", func(t *testing.T) {
		f := newViewStackWithSibling(t)
		ctx := WithSessionCWD(t.Context(), f.repoRoot)
		res := callFacadeThroughMiddleware(t, f.srv, ctx, "explore", map[string]any{
			"operation": "task",
			"task":      "where is Work defined",
			"view":      map[string]any{"kind": "worktree", "checkout_id": viewTestWorktree},
			"output":    map[string]any{"format": "json"},
		})
		require.False(t, res.IsError, toolResultText(res))
		require.Len(t, res.Content, 1)
		text, ok := singleTextContent(res)
		require.True(t, ok)
		require.True(t, json.Valid([]byte(text)), "expected valid JSON with view rider, got:\n%s", text)

		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &obj))
		require.Contains(t, obj, "completion")
		require.Contains(t, obj, "symbols")
		freshness, ok := obj["freshness"].(map[string]any)
		require.True(t, ok, "expected structured freshness view rider in JSON payload: %s", text)
		require.NotEmpty(t, freshness["actual_view"])
		require.NotEmpty(t, freshness["requested_view"])
	})

	t.Run("warming rider merges warming JSON", func(t *testing.T) {
		srv, _ := setupTestServer(t)
		srv.readinessBroadcaster = newReadinessBroadcaster(&fakeSpecificSender{}, zap.NewNop())
		srv.readinessBroadcaster.publish(map[string]any{"phase": "deferred_passes_all", "ready": false})

		res := callFacadeThroughMiddleware(t, srv, t.Context(), "explore", map[string]any{
			"operation": "task",
			"task":      "how does main call helper",
			"output":    map[string]any{"format": "json"},
		})
		require.False(t, res.IsError, toolResultText(res))
		require.Len(t, res.Content, 1)
		text, ok := singleTextContent(res)
		require.True(t, ok)
		require.True(t, json.Valid([]byte(text)), "expected valid JSON with warming rider, got:\n%s", text)

		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &obj))
		require.Contains(t, obj, "completion")
		require.Contains(t, obj, "symbols")
		warming, ok := obj["warming"].(map[string]any)
		require.True(t, ok, "expected structured warming object in JSON payload: %s", text)
		require.Equal(t, true, warming["warming"])
		require.Equal(t, "deferred_passes_all", warming["phase"])
	})
}

func TestExplicitJSONPreservesStructuredContentAndWrapsProseOnly(t *testing.T) {
	t.Run("tools_search surfaces StructuredContent tools array", func(t *testing.T) {
		t.Setenv("GORTEX_LAZY_TOOLS", "1")
		srv, _ := setupTestServer(t)
		h := srv.wrapToolHandler(srv.handleToolsSearch)
		res, err := h(t.Context(), makeReq(LazyToolsSearchName, map[string]any{
			"query":  "select:get_architecture",
			"format": "json",
		}))
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		require.Len(t, res.Content, 1)
		text, ok := singleTextContent(res)
		require.True(t, ok)
		require.True(t, json.Valid([]byte(text)), "expected valid JSON, got:\n%s", text)

		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &obj))
		require.NotEqual(t, "text", obj["format"], "must surface StructuredContent instead of text wrapper")
		tools, ok := obj["tools"].([]any)
		require.True(t, ok, "expected canonical top-level tools array: %s", text)
		require.NotEmpty(t, tools)
	})

	t.Run("routed post-terminal localization replay retains completion JSON after view rider", func(t *testing.T) {
		f := newViewStackWithSibling(t)
		completion := newLocalizationCompletion(true, "PRIMARY: repo/work.go — repo/work.go::Work")
		replayHandler := f.srv.wrapToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return localizationAnswerReadyResult(completion), nil
		})
		ctx := WithSessionCWD(t.Context(), f.repoRoot)
		res, err := replayHandler(ctx, makeReq("explore", map[string]any{
			"operation": "localize",
			"task":      "where is Work",
			"view":      map[string]any{"kind": "worktree", "checkout_id": viewTestWorktree},
			"output":    map[string]any{"format": "json"},
		}))
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		require.Len(t, res.Content, 1)
		text, ok := singleTextContent(res)
		require.True(t, ok)
		require.True(t, json.Valid([]byte(text)), "expected valid JSON after view rider, got:\n%s", text)

		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &obj))
		require.Equal(t, true, obj["terminal"])
		comp, ok := obj["completion"].(map[string]any)
		require.True(t, ok, "expected completion JSON object: %s", text)
		require.Equal(t, localizationStateAnswerReady, comp["state"])
		require.Contains(t, obj, "freshness")
	})

	t.Run("prose-only analyze help wraps cleanly", func(t *testing.T) {
		srv, _ := setupTestServer(t)
		h := srv.wrapToolHandler(srv.handleAnalyze)
		res, err := h(t.Context(), makeReq("analyze", map[string]any{
			"kind":   "help",
			"format": "json",
		}))
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		require.Len(t, res.Content, 1)
		text, ok := singleTextContent(res)
		require.True(t, ok)
		require.True(t, json.Valid([]byte(text)), "expected wrapped JSON, got:\n%s", text)

		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &obj))
		require.Equal(t, "analyze", obj["tool"])
		require.Equal(t, "text", obj["format"])
		require.NotEmpty(t, obj["text"])
	})

	t.Run("freshness-eligible prose handler wraps before freshness merge", func(t *testing.T) {
		srv, dir := setupTestServer(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() { helper() }\nfunc helper() {}\n// drifted\n"), 0o644))
		h := srv.wrapToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("plain prose summary for main.go"), nil
		})
		res, err := h(t.Context(), makeReq("read_file", map[string]any{
			"path":   "main.go",
			"format": "json",
		}))
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		require.Len(t, res.Content, 1)
		text, ok := singleTextContent(res)
		require.True(t, ok)
		require.True(t, json.Valid([]byte(text)), "expected valid JSON with merged freshness, got:\n%s", text)

		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &obj))
		require.Equal(t, "read_file", obj["tool"])
		require.Equal(t, "text", obj["format"])
		require.Equal(t, "plain prose summary for main.go", obj["text"])
		require.Contains(t, obj, "freshness", "freshness must merge as structured JSON key")
	})

	t.Run("facade prose handler wraps before facade freshness merge", func(t *testing.T) {
		srv, dir := setupTestServer(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() { helper() }\nfunc helper() {}\n// drifted\n"), 0o644))

		srv.facades.mu.Lock()
		orig := srv.facades.captured["read_file"]
		srv.facades.captured["read_file"] = capturedFacadeTool{
			tool: orig.tool,
			handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("plain prose summary for main.go"), nil
			},
		}
		srv.facades.mu.Unlock()
		t.Cleanup(func() {
			srv.facades.mu.Lock()
			srv.facades.captured["read_file"] = orig
			srv.facades.mu.Unlock()
		})

		const session = "facade-prose-wrap-freshness"
		srv.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
		ctx := WithSessionID(t.Context(), session)

		res := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
			"operation": "file",
			"target":    map[string]any{"file": "main.go"},
			"output":    map[string]any{"format": "json"},
		})
		require.False(t, res.IsError, toolResultText(res))
		require.Len(t, res.Content, 1)
		text, ok := singleTextContent(res)
		require.True(t, ok)
		require.True(t, json.Valid([]byte(text)), "expected valid JSON with merged facade freshness, got:\n%s", text)

		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &obj))
		require.Equal(t, "read", obj["tool"])
		require.Equal(t, "text", obj["format"])
		require.Equal(t, "plain prose summary for main.go", obj["text"])
		require.Contains(t, obj, "freshness", "facade freshness must merge as structured JSON key")
	})
}

func TestExplicitJSONTerminalPendingRendersJSONInGCXSession(t *testing.T) {
	selectedProjectionRegistry(t)
	s, path, _, raw := acknowledgedCanonicalFile(t)
	external := []byte(strings.Replace(string(raw), "func Target()", "// external version\n\nfunc Target()", 1))
	require.NoError(t, os.WriteFile(path+".external", external, 0o600))
	require.NoError(t, os.Rename(path+".external", path))
	pendingFileProjections.markSuspect(path)

	session := "gcx-terminal-pending-json"
	require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { s.DisconnectSession(session) })
	ctx := s.WithClientSession(WithSessionID(t.Context(), session), session)
	// Initialize with claude-code so the session defaults to GCX (which falls back to TOON in respondJSONOrTOON).
	require.NotNil(t, s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"claude-code","version":"1"}}}`)))
	s.NoteSessionClient(session, "claude-code", "1")
	s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	require.Equal(t, "gcx", s.resolveSessionFormat(ctx), "fixture sanity: session default must be gcx")

	watcher := &checkedPendingTierWatcher{mutationTestWatcher: mutationTestWatcher{done: make(chan indexer.MutationResult)}}
	s.SetWatcher(watcher)

	var selectedEntry *projectionEntry
	var observationErr error
	var calls atomic.Int32
	s.facades.mu.RLock()
	captured := s.facades.captured["get_file_summary"]
	s.facades.mu.RUnlock()
	leaf := captured.handler
	s.facades.mu.Lock()
	s.facades.captured["get_file_summary"] = capturedFacadeTool{
		tool: captured.tool,
		handler: func(call context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			result, err := leaf(call, request)
			if err == nil && result != nil && !result.IsError && calls.Add(1) <= 2 {
				if facts, _ := call.Value(requestProjectionFactsKey{}).(*requestProjectionFacts); facts != nil {
					facts.mu.RLock()
					for _, entry := range facts.entries {
						selectedEntry = entry
					}
					facts.mu.RUnlock()
				}
				if selectedEntry != nil {
					watcher.armed.Store(true)
				}
			}
			return result, err
		},
	}
	s.facades.mu.Unlock()

	watcher.observe = func() {
		if err := s.indexer.IndexFile(path); err != nil {
			observationErr = err
			return
		}
		retirement := s.canonicalProjectionRetirement(path)
		if retirement == nil {
			observationErr = fmt.Errorf("no canonical retirement callback")
			return
		}
		retirement.run()
	}

	allowance := &projectedSourceAllowance{tool: "get_file_summary"}
	require.True(t, allowance.claim())
	ctx = context.WithValue(ctx, projectedSourceAllowanceKey{}, allowance)
	ctx = context.WithValue(ctx, projectedSourceDeadlineKey{}, time.Now().Add(projectedReadBudget))

	// Nested output.format="json" on the facade request (no top-level "format").
	res := callFacadeThroughMiddleware(t, s, ctx, "read", map[string]any{
		"operation": "summary",
		"path":      "main.go",
		"output":    map[string]any{"format": "json"},
	})
	require.NoError(t, observationErr)
	require.False(t, res.IsError, toolResultText(res))
	require.Len(t, res.Content, 1)
	text, ok := singleTextContent(res)
	require.True(t, ok)
	require.True(t, json.Valid([]byte(text)), "expected valid JSON pending payload in GCX session, got:\n%s", text)

	var obj map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &obj))
	require.Equal(t, false, obj["complete"])
	freshness, ok := obj["freshness"].(map[string]any)
	require.True(t, ok, "expected freshness map in pending JSON: %s", text)
	require.Equal(t, "pending", freshness["graph_freshness"])
	require.Equal(t, "external_write", freshness["file_reason"])
}

func TestExplicitJSONSeparatesDiagnosticsIntoMeta(t *testing.T) {
	srv, _ := setupTestServer(t)
	h := srv.wrapToolHandler(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if p := pendingArgGuardRider(ctx); p != nil {
			p.text = "Note: ignored unknown option: bogus_opt"
			p.ignored = "bogus_opt"
		}
		return mcp.NewToolResultText(`{"ok":true}`), nil
	})

	fences := []store_sqlite.BareOwnerTransition{{
		BareOwnerObservation: store_sqlite.BareOwnerObservation{
			Graph: store_sqlite.DedicatedGraph{GraphID: "g1", RepoPrefix: "pendingrepo", FamilyID: "fam1"},
		},
		Phase: store_sqlite.BareOwnerRebuilding,
	}}

	// Prime session reads up to momentumReadThreshold-1 so the next read fires momentum.
	sessID := "sess_diag_sep_json"
	ctx := WithSessionID(t.Context(), sessID)
	for i := 1; i < momentumReadThreshold; i++ {
		_, err := h(ctx, makeReq("read_file", map[string]any{"format": "json"}))
		require.NoError(t, err)
	}

	// Threshold call with all three signals active under explicit format:"json".
	diagCtx := withBareOwnerExclusions(withArgGuardRiderSlot(ctx), fences)
	res, err := h(diagCtx, makeReq("read_file", map[string]any{"format": "json"}))
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Len(t, res.Content, 1, "explicit JSON must keep a single Content block")
	combinedText := toolResultText(res)
	require.True(t, json.Valid([]byte(combinedText)), "toolResultText must remain valid JSON, got:\n%s", combinedText)

	// Correctness signals MUST remain visible inside Content[0] JSON.
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(combinedText), &payload))
	require.Equal(t, true, payload["ok"])
	require.Equal(t, "bogus_opt", payload["ignored_options"])
	require.Equal(t, true, payload["incomplete"])
	require.Equal(t, []any{"pendingrepo"}, payload["excluded_repositories"])

	// Only the ephemeral momentum note moves out of band to _meta.diagnostics.
	require.NotNil(t, res.Meta)
	diags, ok := res.Meta.AdditionalFields["diagnostics"].([]string)
	require.True(t, ok, "expected _meta.diagnostics []string, got: %#v", res.Meta.AdditionalFields["diagnostics"])
	joined := strings.Join(diags, "\n")
	require.Contains(t, joined, "Session note")
	require.NotContains(t, joined, "bogus_opt", "ignored_options must stay visible in Content[0], not hidden in _meta")
	require.NotContains(t, joined, "pendingrepo", "excluded_repositories must stay visible in Content[0], not hidden in _meta")

	// Cold-facade arguments:{format:"json"} also merges correctness signals into Content[0].
	const facadeSess = "sess_facade_signals"
	srv.NoteSessionToolPolicy(facadeSess, FacadeSurfaceVersion, "hide")
	facadeCtx := withBareOwnerExclusions(withArgGuardRiderSlot(WithSessionID(t.Context(), facadeSess)), fences)
	facadeRes, err := h(facadeCtx, makeReq("workspace", map[string]any{
		"arguments": map[string]any{"format": "json"},
	}))
	require.NoError(t, err)
	require.False(t, facadeRes.IsError, toolResultText(facadeRes))
	require.Len(t, facadeRes.Content, 1)
	var facadePayload map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(facadeRes)), &facadePayload))
	require.Equal(t, "bogus_opt", facadePayload["ignored_options"])
	require.Equal(t, true, facadePayload["incomplete"])
	require.Equal(t, []any{"pendingrepo"}, facadePayload["excluded_repositories"])

	// Non-explicit-JSON call keeps appended diagnostic text blocks in Content[1:].
	nonJSONCtx := withBareOwnerExclusions(withArgGuardRiderSlot(WithSessionID(t.Context(), "sess_diag_non_json")), fences)
	nonJSONRes, err := h(nonJSONCtx, makeReq("read_file", map[string]any{}))
	require.NoError(t, err)
	require.Greater(t, len(nonJSONRes.Content), 1, "non-explicit-JSON call must keep appended diagnostic blocks")

	// mergeResultMeta must not mutate a shared Meta pointer across results.
	base := mergeResultMeta(mcp.NewToolResultText(`{"ok":true}`), map[string]any{"existing": "keep"})
	rebuilt := rebuildTextResult(base, `{"ok":true}`)
	decorated := mergeResultMeta(rebuilt, map[string]any{"diagnostics": []string{"only-on-copy"}})
	require.NotContains(t, base.Meta.AdditionalFields, "diagnostics", "mergeResultMeta must copy-on-write Meta")
	require.Equal(t, []string{"only-on-copy"}, decorated.Meta.AdditionalFields["diagnostics"])
}

func TestExplicitJSONRespectsCompactPrecedence(t *testing.T) {
	srv, _ := setupTestServer(t)
	const compactWire = "relations: ok\nsymbol main.go::main\n"
	h := srv.wrapToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(compactWire), nil
	})

	const facadeSess = "sess_compact_prec_facade"
	srv.NoteSessionToolPolicy(facadeSess, FacadeSurfaceVersion, "hide")
	facadeCtx := WithSessionID(t.Context(), facadeSess)

	// Contrast control: without compact: true, the middleware MUST wrap the exact
	// same response as JSON (so removing the middleware fails this test).
	controlReq := makeReq("relations", map[string]any{
		"output": map[string]any{"format": "json"},
	})
	require.True(t, explicitJSONRequested(controlReq))
	controlRes, err := h(facadeCtx, controlReq)
	require.NoError(t, err)
	require.False(t, controlRes.IsError, toolResultText(controlRes))
	controlText, ok := singleTextContent(controlRes)
	require.True(t, ok)
	require.True(t, json.Valid([]byte(controlText)), "control without compact:true must be wrapped by middleware: %s", controlText)
	var controlObj map[string]any
	require.NoError(t, json.Unmarshal([]byte(controlText), &controlObj))
	require.Equal(t, "text", controlObj["format"])
	require.Equal(t, compactWire, controlObj["text"])

	cases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{
			name: "legacy top-level compact",
			tool: "verify_change",
			args: map[string]any{"format": "json", "compact": true},
		},
		{
			name: "facade options compact with output format json",
			tool: "relations",
			args: map[string]any{
				"options": map[string]any{"compact": true},
				"output":  map[string]any{"format": "json"},
			},
		},
		{
			name: "facade context compact with output format json",
			tool: "relations",
			args: map[string]any{
				"context": map[string]any{"compact": true},
				"output":  map[string]any{"format": "json"},
			},
		},
		{
			name: "facade output compact with output format json",
			tool: "relations",
			args: map[string]any{
				"output": map[string]any{"format": "json", "compact": true},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := makeReq(tc.tool, tc.args)
			require.False(t, explicitJSONRequested(req), "compact: true must override format: json")
			callCtx := t.Context()
			if isFacadeToolName(tc.tool) {
				callCtx = facadeCtx
			}
			res, err := h(callCtx, req)
			require.NoError(t, err)
			require.False(t, res.IsError, toolResultText(res))
			text, ok := singleTextContent(res)
			require.True(t, ok)
			require.Equal(t, compactWire, text, "compact text must be preserved untouched")
			require.False(t, json.Valid([]byte(text)))
		})
	}
}

func TestExplicitJSONPassThroughGuards(t *testing.T) {
	srv, _ := setupTestServer(t)

	t.Run("IsError passes through unchanged", func(t *testing.T) {
		h := srv.wrapToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultError("symbol not found: main.go::Missing"), nil
		})
		res, err := h(t.Context(), makeReq("get_symbol_source", map[string]any{"format": "json"}))
		require.NoError(t, err)
		require.True(t, res.IsError)
		text, ok := singleTextContent(res)
		require.True(t, ok)
		require.Equal(t, "symbol not found: main.go::Missing", text)
	})

	t.Run("already-valid JSON is not re-wrapped", func(t *testing.T) {
		const rawJSON = `{"symbols":["main.go::main"],"count":1}`
		h := srv.wrapToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(rawJSON), nil
		})
		res, err := h(t.Context(), makeReq("search_symbols", map[string]any{"format": "json"}))
		require.NoError(t, err)
		require.False(t, res.IsError)
		text, ok := singleTextContent(res)
		require.True(t, ok)
		require.Equal(t, rawJSON, text)
	})

	t.Run("explicit GCX and TOON pass through untouched", func(t *testing.T) {
		for _, tc := range []struct {
			format string
			wire   string
		}{
			{"gcx", "GCX1|search_symbols\nid\tname\nmain.go::main\tmain\n"},
			{"toon", "results[1]{id,name}:\n  main.go::main,main\n"},
		} {
			t.Run(tc.format, func(t *testing.T) {
				h := srv.wrapToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return mcp.NewToolResultText(tc.wire), nil
				})
				res, err := h(t.Context(), makeReq("search_symbols", map[string]any{"format": tc.format}))
				require.NoError(t, err)
				require.False(t, res.IsError)
				text, ok := singleTextContent(res)
				require.True(t, ok)
				require.Equal(t, tc.wire, text)
			})
		}
	})

	t.Run("legacy tool ignores nested arguments.format in GCX session", func(t *testing.T) {
		const gcxWire = "GCX1|read_file\nline\ttext\n1\tpackage main\n"
		const sess = "legacy-gcx-nested-args"
		srv.NoteSessionClient(sess, "claude-code", "1")
		srv.NoteSessionToolPolicy(sess, "full", "eager")
		ctx := WithSessionID(t.Context(), sess)
		require.Equal(t, "gcx", srv.resolveSessionFormat(ctx), "fixture sanity: session default must be gcx")
		h := srv.wrapToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(gcxWire), nil
		})
		req := makeReq("read_file", map[string]any{
			"path":      "main.go",
			"arguments": map[string]any{"format": "json"},
		})
		require.False(t, explicitJSONRequested(req), "legacy tool must inspect top-level format only")
		res, err := h(ctx, req)
		require.NoError(t, err)
		text, ok := singleTextContent(res)
		require.True(t, ok)
		require.Equal(t, gcxWire, text, "GCX output must not be mislabelled as format:text JSON")
	})
}

func TestExplicitJSONWrappedProseTrimsTextUnderFreshnessBudget(t *testing.T) {
	srv, root := newRelationFixture(t)
	srv.SetWatcher(&watchedTierFixture{paths: map[string]indexer.MutationTierState{
		filepath.Join(root, "target.go"): {Generation: 1, AckAt: time.Now()},
	}})
	longProse := strings.Repeat("line with \"quotes\" and\nnewlines in target.go prose output ", 12)
	h := srv.wrapToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(longProse), nil
	})

	const maxBytes = 360
	res, err := h(t.Context(), makeReq("read_file", map[string]any{
		"path":      "target.go",
		"format":    "json",
		"max_bytes": maxBytes,
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	text, ok := singleTextContent(res)
	require.True(t, ok)
	require.LessOrEqual(t, len(text), maxBytes, "wrapped prose + freshness must honor max_bytes")
	require.True(t, json.Valid([]byte(text)), "trimmed response must remain valid JSON: %s", text)

	var obj map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &obj))
	require.Equal(t, "text", obj["format"])
	require.Equal(t, true, obj[budgetTruncatedKey])
	require.Contains(t, obj, "freshness")
	trimmedText, ok := obj["text"].(string)
	require.True(t, ok)
	require.NotEmpty(t, trimmedText, "must trim text rather than dropping the entire answer")
	require.True(t, strings.HasPrefix(longProse, trimmedText))

	t.Run("does not truncate >40KB prose when caller omits max_bytes and max_tokens", func(t *testing.T) {
		hugeProse := strings.Repeat("unbounded prose line for explicit json without budget\n", 900) // ~48 KB > DefaultMaxBytes
		bigH := srv.wrapToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(hugeProse), nil
		})
		res, err := bigH(t.Context(), makeReq("analyze", map[string]any{"kind": "help", "format": "json"}))
		require.NoError(t, err)
		require.False(t, res.IsError)
		body, ok := singleTextContent(res)
		require.True(t, ok)
		require.True(t, json.Valid([]byte(body)))
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &parsed))
		require.Equal(t, hugeProse, parsed["text"], "must not apply 40 KB default cap to prose when caller sent no budget")
		require.NotContains(t, parsed, budgetTruncatedKey)
	})

	t.Run("tiny explicit cap below empty-text skeleton emits minimal truncated envelope", func(t *testing.T) {
		tinyH := srv.wrapToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(longProse), nil
		})
		res, err := tinyH(t.Context(), makeReq("analyze", map[string]any{
			"kind":      "help",
			"format":    "json",
			"max_bytes": 20,
		}))
		require.NoError(t, err)
		require.False(t, res.IsError)
		body, ok := singleTextContent(res)
		require.True(t, ok)
		require.True(t, json.Valid([]byte(body)))
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &parsed))
		require.Equal(t, "", parsed["text"])
		require.Equal(t, true, parsed[budgetTruncatedKey])
	})

	t.Run("re-fits wrapped prose after correctness signals push past explicit max_bytes", func(t *testing.T) {
		sigH := srv.wrapToolHandler(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if p := pendingArgGuardRider(ctx); p != nil {
				p.text = "Note: ignored unknown option: bogus_opt"
				p.ignored = "bogus_opt"
			}
			return mcp.NewToolResultText(longProse), nil
		})
		const capBytes = 240
		res, err := sigH(withArgGuardRiderSlot(t.Context()), makeReq("analyze", map[string]any{
			"kind":      "help",
			"format":    "json",
			"max_bytes": capBytes,
		}))
		require.NoError(t, err)
		require.False(t, res.IsError)
		body, ok := singleTextContent(res)
		require.True(t, ok)
		require.LessOrEqual(t, len(body), capBytes)
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &parsed))
		require.Equal(t, "bogus_opt", parsed["ignored_options"])
		require.Equal(t, true, parsed[budgetTruncatedKey])
	})
}

func TestCLIDefaultFormatMetaPreservesMainStdoutForLegacyTools(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	srv, _ := setupTestServer(t)

	callJSONRPC := func(t *testing.T, id int, tool string, args map[string]any, defaultMeta bool) string {
		t.Helper()
		params := map[string]any{"name": tool, "arguments": args}
		if defaultMeta {
			params["_meta"] = map[string]any{MetaKeyDefaultFormat: true}
		}
		frame, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params":  params,
		})
		require.NoError(t, err)
		raw, err := json.Marshal(srv.MCPServer().HandleMessage(t.Context(), frame))
		require.NoError(t, err)
		var resp struct {
			Error  any                 `json:"error"`
			Result *mcp.CallToolResult `json:"result"`
		}
		require.NoError(t, json.Unmarshal(raw, &resp))
		require.Nil(t, resp.Error, "unexpected JSON-RPC error for %s: %s", tool, string(raw))
		require.NotNil(t, resp.Result)
		require.False(t, resp.Result.IsError, "unexpected tool error for %s: %s", tool, toolResultText(resp.Result))
		text, ok := singleTextContent(resp.Result)
		require.True(t, ok)
		return text
	}

	cases := []struct {
		name  string
		tool  string
		args  map[string]any
		check func(t *testing.T, body string)
	}{
		{
			name: "gortex_wakeup returns JSON object (main behavior)",
			tool: "gortex_wakeup",
			args: map[string]any{"format": "json"},
			check: func(t *testing.T, body string) {
				var obj map[string]any
				require.NoError(t, json.Unmarshal([]byte(body), &obj), "expected JSON from gortex_wakeup: %s", body)
				require.Contains(t, obj, "markdown")
				require.Contains(t, obj, "tokens_est")
				require.NotEqual(t, "text", obj["format"])
			},
		},
		{
			name: "export_context returns JSON briefing (main behavior)",
			tool: "export_context",
			args: map[string]any{"task": "how does main call helper", "format": "json"},
			check: func(t *testing.T, body string) {
				var obj map[string]any
				require.NoError(t, json.Unmarshal([]byte(body), &obj), "expected JSON from export_context: %s", body)
				require.NotEqual(t, "text", obj["format"])
			},
		},
		{
			name: "generate_docs returns JSON bundle (main behavior)",
			tool: "generate_docs",
			args: map[string]any{"format": "json"},
			check: func(t *testing.T, body string) {
				var obj map[string]any
				require.NoError(t, json.Unmarshal([]byte(body), &obj), "expected JSON from generate_docs: %s", body)
				require.NotEqual(t, "text", obj["format"])
			},
		},
		{
			name: "explore legacy with CLI default meta keeps Markdown (main behavior)",
			tool: "explore",
			args: map[string]any{"task": "how does main call helper", "format": "json"},
			check: func(t *testing.T, body string) {
				require.False(t, json.Valid([]byte(body)), "CLI default meta must keep legacy explore Markdown, got JSON: %s", body)
				require.Contains(t, body, "EXPLORE —")
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := callJSONRPC(t, i+1, tc.tool, tc.args, true)
			tc.check(t, body)
		})
	}

	t.Run("explore legacy without CLI default meta returns structured JSON envelope", func(t *testing.T) {
		body := callJSONRPC(t, 100, "explore", map[string]any{
			"task":   "how does main call helper",
			"format": "json",
		}, false)
		var env exploreTaskEnvelope
		require.NoError(t, json.Unmarshal([]byte(body), &env), "explicit format:json must return structured envelope: %s", body)
		require.Equal(t, "how does main call helper", env.Task)
		require.NotEmpty(t, env.Targets)
	})
}

func TestReadFileAndSearchTextExplicitFormatsAndUnknownClientsPreserved(t *testing.T) {
	srv, dir := setupTestServer(t)
	fixturePath := "markup.vue"
	fixtureBody := "<template><div attr=\"x\">&amp;</div></template>\n<script>const ok = a < b && c > d;</script>\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, fixturePath), []byte(fixtureBody), 0o644))
	_, err := srv.indexer.Index(dir)
	require.NoError(t, err)

	for _, client := range []string{"antigravity-client", "claude-code"} {
		t.Run("explicit_overrides_"+client, func(t *testing.T) {
			sessID := "explicit_" + client
			srv.NoteSessionClient(sessID, client, "1.0")
			ctx := WithSessionID(t.Context(), sessID)

			// Explicit output:{format:"json"} on read.file -> valid single-block JSON with Go HTML escaping.
			readJSON := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
				"operation": "file",
				"target":    map[string]any{"file": fixturePath},
				"output":    map[string]any{"format": "json"},
			})
			require.False(t, readJSON.IsError, toolResultText(readJSON))
			require.Len(t, readJSON.Content, 1)
			readJSONText, ok := singleTextContent(readJSON)
			require.True(t, ok)
			require.True(t, json.Valid([]byte(readJSONText)), "expected JSON, got:\n%s", readJSONText)
			require.Contains(t, readJSONText, `\u003c`, "explicit JSON must preserve Go default HTML escaping")
			var readObj map[string]any
			require.NoError(t, json.Unmarshal([]byte(readJSONText), &readObj))
			require.Equal(t, fixtureBody, readObj["content"])
			require.Equal(t, fixturePath, readObj["path"])
			require.NotEmpty(t, readObj["etag"])

			// Explicit output:{format:"json"} on search.text -> valid single-block JSON with Go HTML escaping.
			searchJSON := callFacadeThroughMiddleware(t, srv, ctx, "search", map[string]any{
				"operation": "text",
				"query":     "<template>",
				"output":    map[string]any{"format": "json"},
			})
			require.False(t, searchJSON.IsError, toolResultText(searchJSON))
			require.Len(t, searchJSON.Content, 1)
			searchJSONText, ok := singleTextContent(searchJSON)
			require.True(t, ok)
			require.True(t, json.Valid([]byte(searchJSONText)), "expected JSON, got:\n%s", searchJSONText)
			require.Contains(t, searchJSONText, `\u003c`)
			var searchObj map[string]any
			require.NoError(t, json.Unmarshal([]byte(searchJSONText), &searchObj))
			require.EqualValues(t, 1, searchObj["count"])
			matches, ok := searchObj["matches"].([]any)
			require.True(t, ok)
			require.Len(t, matches, 1)

			// Explicit output:{format:"toon"} and output:{format:"gcx"} stay on TOON.
			for _, fmtName := range []string{"toon", "gcx"} {
				rRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
					"operation": "file",
					"target":    map[string]any{"file": fixturePath},
					"output":    map[string]any{"format": fmtName},
				})
				require.False(t, rRes.IsError, toolResultText(rRes))
				rText, ok := singleTextContent(rRes)
				require.True(t, ok)
				require.False(t, json.Valid([]byte(rText)), "explicit %s must not return JSON", fmtName)
				require.NotContains(t, rText, "\n---\n", "explicit %s must stay on TOON, not line-text view", fmtName)
				require.Contains(t, rText, "content:")

				sRes := callFacadeThroughMiddleware(t, srv, ctx, "search", map[string]any{
					"operation": "text",
					"query":     "<template>",
					"output":    map[string]any{"format": fmtName},
				})
				require.False(t, sRes.IsError, toolResultText(sRes))
				sText, ok := singleTextContent(sRes)
				require.True(t, ok)
				require.False(t, json.Valid([]byte(sText)), "explicit %s must not return JSON", fmtName)
				require.NotContains(t, sText, "\n---\n", "explicit %s must stay on TOON, not line-text view", fmtName)
				require.Contains(t, sText, "matches[")
			}
		})
	}

	for i, client := range []string{"some-editor", "Claude Desktop", ""} {
		name := client
		if name == "" {
			name = "unnamed"
		}
		t.Run("unknown_client_json_default_"+name, func(t *testing.T) {
			ctx := t.Context()
			var rRes, sRes *mcp.CallToolResult
			if client != "" {
				sessID := fmt.Sprintf("unknown_%d", i)
				srv.NoteSessionClient(sessID, client, "1.0")
				ctx = WithSessionID(ctx, sessID)
				rRes = callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
					"operation": "file",
					"target":    map[string]any{"file": fixturePath},
				})
				sRes = callFacadeThroughMiddleware(t, srv, ctx, "search", map[string]any{
					"operation": "text",
					"query":     "<template>",
				})
			} else {
				// Unnamed sessions stay on the legacy surface and call legacy tools directly.
				rHandler := srv.wrapToolHandler(srv.handleReadFile)
				var callErr error
				rRes, callErr = rHandler(ctx, makeReq("read_file", map[string]any{"path": fixturePath}))
				require.NoError(t, callErr)
				sHandler := srv.wrapToolHandler(srv.handleSearchText)
				sRes, callErr = sHandler(ctx, makeReq("search_text", map[string]any{"query": "<template>"}))
				require.NoError(t, callErr)
			}
			require.False(t, rRes.IsError, toolResultText(rRes))
			rText, ok := singleTextContent(rRes)
			require.True(t, ok)
			require.True(t, json.Valid([]byte(rText)), "unknown client %q read.file must stay JSON, got:\n%s", name, rText)
			var readObj map[string]any
			require.NoError(t, json.Unmarshal([]byte(rText), &readObj))
			require.Equal(t, fixtureBody, readObj["content"])

			require.False(t, sRes.IsError, toolResultText(sRes))
			sText, ok := singleTextContent(sRes)
			require.True(t, ok)
			require.True(t, json.Valid([]byte(sText)), "unknown client %q search.text must stay JSON, got:\n%s", name, sText)
			var searchObj map[string]any
			require.NoError(t, json.Unmarshal([]byte(sText), &searchObj))
			require.EqualValues(t, 1, searchObj["count"])
			_, hasMatches := searchObj["matches"].([]any)
			require.True(t, hasMatches)
		})
	}
}
