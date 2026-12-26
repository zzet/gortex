//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	toon "github.com/toon-format/toon-go"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/respbudget"
)

// buildLargeDiffFixture creates a 4-file, 60-symbol git diff with large symbol
// bodies so the unpaginated payload exceeds respbudget.DefaultMaxBytes (40_000).
func buildLargeDiffFixture(t *testing.T, bodyRepeat int) (*Server, string, []string) {
	t.Helper()
	dir, run, write := initDiffBudgetRepo(t)

	const numFiles = 4
	const symsPerFile = 15
	padding := strings.Repeat("x", bodyRepeat)

	writeFiles := func(version string) {
		for f := 0; f < numFiles; f++ {
			var b strings.Builder
			b.WriteString("package pkg\n\n")
			for s := 0; s < symsPerFile; s++ {
				fmt.Fprintf(&b, "func File%dSym%02d() string {\n\t// %s %s\n\treturn %q\n}\n\n",
					f+1, s, version, padding, fmt.Sprintf("%s-%d-%02d", version, f+1, s))
			}
			write(fmt.Sprintf("pkg/file%d.go", f+1), b.String())
		}
	}

	writeFiles("base")
	run("add", ".")
	run("commit", "-m", "base")
	run("tag", "base-ref")

	writeFiles("head")
	run("add", ".")
	run("commit", "-m", "head")

	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)

	eng := query.NewEngine(g)
	srv := NewServer(eng, g, idx, nil, zap.NewNop(), nil)

	wantIDs := make([]string, 0, numFiles*symsPerFile)
	for f := 0; f < numFiles; f++ {
		for s := 0; s < symsPerFile; s++ {
			wantIDs = append(wantIDs, fmt.Sprintf("pkg/file%d.go::File%dSym%02d", f+1, f+1, s))
		}
	}
	return srv, dir, wantIDs
}

func makeRoutedWorktreeView(reader graph.Reader) *requestView {
	layerFiles := make([]string, 16)
	for i := range layerFiles {
		layerFiles[i] = fmt.Sprintf("internal/service/module_%02d/handler_implementation_layer.go", i)
	}
	return &requestView{
		reader: reader,
		rider: &graphview.ViewRider{
			RequestedView:   "auto",
			ActualView:      "worktree",
			Exact:           true,
			CheckoutID:      "chk-worktree-01",
			GraphID:         "graph-primary-01",
			ViewFingerprint: "vf-0123456789abcdef",
		},
		answerIdentity: &worktreeAnswerIdentity{
			routeEpoch:         7,
			commitGenerationID: 12,
			dirtyGenerationID:  19,
			incarnation:        "inc-wt-01",
			viewFingerprint:    "vf-0123456789abcdef",
			sourceFingerprint:  "sf-fedcba9876543210",
			layerFiles:         layerFiles,
			layerFileCount:     24,
		},
	}
}

func diffPayloadSymbolIDs(t *testing.T, obj map[string]any) []string {
	t.Helper()
	files, ok := obj["files"].([]any)
	require.True(t, ok, "expected files array in payload: %v", obj)
	var ids []string
	for _, rawFile := range files {
		fMap, ok := rawFile.(map[string]any)
		require.True(t, ok)
		syms, ok := fMap["symbols"].([]any)
		require.True(t, ok)
		for _, rawSym := range syms {
			sMap, ok := rawSym.(map[string]any)
			require.True(t, ok)
			id, _ := sMap["id"].(string)
			ids = append(ids, id)
		}
	}
	return ids
}

func TestDiffContextLargeDiffPaginatesWithoutEmptyFiles(t *testing.T) {
	srv, _, wantIDs := buildLargeDiffFixture(t, 900)
	require.Len(t, wantIDs, 60)

	callJSON := func(ctx context.Context, args map[string]any) (map[string]any, string) {
		t.Helper()
		req := mcplib.CallToolRequest{}
		req.Params.Name = "diff_context"
		req.Params.Arguments = args
		res, err := srv.handleDiffContext(ctx, req)
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(res))
		text := resultText(res)
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &parsed))
		return parsed, text
	}

	// 1. Default budget (DefaultMaxBytes = 40_000): non-empty files + full 60-symbol walk.
	var seen []string
	cursor := ""
	for page := 0; page < 20; page++ {
		args := map[string]any{"scope": "compare", "base_ref": "base-ref"}
		if cursor != "" {
			args["cursor"] = cursor
		}
		parsed, raw := callJSON(t.Context(), args)
		require.LessOrEqual(t, len(raw), respbudget.DefaultMaxBytes)
		require.Equal(t, float64(4), parsed["total_files"])
		require.Equal(t, float64(60), parsed["total_symbols"])
		ids := diffPayloadSymbolIDs(t, parsed)
		require.NotEmpty(t, ids, "page %d must not collapse to files: []", page)
		seen = append(seen, ids...)
		next, _ := parsed["next_cursor"].(string)
		if page == 0 {
			require.Equal(t, true, parsed["truncated"])
			require.NotEmpty(t, next)
		}
		if next == "" {
			require.Equal(t, false, parsed["truncated"])
			break
		}
		cursor = next
	}
	require.Len(t, seen, len(wantIDs))
	require.ElementsMatch(t, wantIDs, seen, "default-budget walk must visit all 60 symbols with zero gaps/duplicates")

	// 2. Tight max_bytes (2500): non-empty files + lossless 60-symbol walk.
	seen = nil
	cursor = ""
	for page := 0; page < 40; page++ {
		args := map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 2500}
		if cursor != "" {
			args["cursor"] = cursor
		}
		parsed, raw := callJSON(t.Context(), args)
		require.LessOrEqual(t, len(raw), 2500)
		ids := diffPayloadSymbolIDs(t, parsed)
		require.NotEmpty(t, ids, "tight-cap page %d must not collapse to files: []", page)
		seen = append(seen, ids...)
		next, _ := parsed["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	require.Len(t, seen, len(wantIDs))
	require.ElementsMatch(t, wantIDs, seen, "tight max_bytes walk must visit all 60 symbols with zero gaps/duplicates")

	// 3. max_tokens: preserves _truncated_by_tokens and byte cap.
	tokParsed, tokRaw := callJSON(t.Context(), map[string]any{
		"scope": "compare", "base_ref": "base-ref", "max_tokens": 700,
	})
	require.LessOrEqual(t, len(tokRaw), tokensToBytes(700))
	require.Equal(t, true, tokParsed["_truncated_by_tokens"])
	require.Equal(t, float64(700), tokParsed["_max_tokens"])
	require.NotEmpty(t, diffPayloadSymbolIDs(t, tokParsed))

	// 4. Routed worktree TOON: fits <= max_bytes without paying nonexistent JSON view-rider charge,
	// and traverses all 60 symbols cleanly.
	routedCtx := withRequestView(t.Context(), makeRoutedWorktreeView(srv.graph))
	const toonCap = 2400
	var toonSeen []string
	cursor = ""
	for page := 0; page < 40; page++ {
		args := map[string]any{
			"scope":     "compare",
			"base_ref":  "base-ref",
			"format":    "toon",
			"max_bytes": toonCap,
		}
		if cursor != "" {
			args["cursor"] = cursor
		}
		req := mcplib.CallToolRequest{}
		req.Params.Name = "diff_context"
		req.Params.Arguments = args
		res, err := srv.handleDiffContext(routedCtx, req)
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(res))
		res = srv.attachViewRider(routedCtx, res)
		text := resultText(res)
		require.LessOrEqual(t, len(text), toonCap, "routed TOON page %d exceeded cap", page)
		decoded, err := toon.Decode([]byte(text), toon.WithStrictMode(true))
		require.NoError(t, err)
		obj, ok := decoded.(map[string]any)
		require.True(t, ok)
		ids := diffPayloadSymbolIDs(t, obj)
		require.NotEmpty(t, ids, "routed TOON page %d must return symbols without JSON view charge", page)
		toonSeen = append(toonSeen, ids...)
		next, _ := obj["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	require.Len(t, toonSeen, len(wantIDs))
	require.ElementsMatch(t, wantIDs, toonSeen, "routed TOON walk must visit all 60 symbols with zero gaps/duplicates")

	// 5. fields: "file_path,risk" projection avoids unnecessary source shedding/truncation.
	projParsed, projRaw := callJSON(t.Context(), map[string]any{
		"scope": "compare", "base_ref": "base-ref", "fields": "file_path,risk", "max_bytes": 1200,
	})
	require.LessOrEqual(t, len(projRaw), 1200)
	require.NotContains(t, projParsed, "source_omitted")
	require.NotContains(t, projParsed, budgetTruncatedKey)
	projFiles := projParsed["files"].([]any)
	require.NotEmpty(t, projFiles)
	firstGroup := projFiles[0].(map[string]any)
	require.Contains(t, firstGroup, "file_path")
	require.Contains(t, firstGroup, "risk")
	require.NotContains(t, firstGroup, "symbols")

	// 6. Published schema validation (legacy + facade) for continuation args carrying
	// cursor, format, fields, max_bytes.
	legacy, ok := srv.facades.legacy("diff_context")
	require.True(t, ok)
	legacySchema := facadeSchemaMapForTest(t, legacy.tool.InputSchema)
	continuationArgs := map[string]any{
		"scope":     "compare",
		"base_ref":  "base-ref",
		"cursor":    encodeTaggedCursor(5, "0123456789abcdef"),
		"format":    "toon",
		"fields":    "file_path,risk",
		"max_bytes": float64(4000),
	}
	require.NoError(t, validateFacadeSchema(legacySchema, continuationArgs, "$"))

	spec, ok := srv.facades.operation("review", "diff_context")
	require.True(t, ok)
	capDoc := srv.facadeCapability(spec, "schema")
	facadeSchema := facadeSchemaMapForTest(t, capDoc["input_schema"])
	facadeContinuation := map[string]any{
		"operation": "diff_context",
		"source": map[string]any{
			"scope": "compare",
		},
		"output": map[string]any{
			"format":    "toon",
			"fields":    "file_path,risk",
			"max_bytes": float64(4000),
		},
		"options": map[string]any{
			"base_ref": "base-ref",
			"cursor":   encodeTaggedCursor(5, "0123456789abcdef"),
		},
	}
	require.NoError(t, validateFacadeSchema(facadeSchema, facadeContinuation, "$"))
}

func TestDiffContextSmallDiffAndOrderChangeRejection(t *testing.T) {
	dir, run, write := initDiffBudgetRepo(t)
	write("pkg/a.go", "package pkg\n\nfunc Helper() int { return 1 }\n\nfunc Target() int { return Helper() }\n")
	write("pkg/caller.go", "package pkg\n\nfunc Caller() int { return Target() }\n")
	run("add", ".")
	run("commit", "-m", "base")
	run("tag", "base-ref")

	write("pkg/a.go", "package pkg\n\nfunc Helper() int { return 2 }\n\nfunc Target() int { return Helper() + 1 }\n")
	run("add", ".")
	run("commit", "-m", "head")

	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)

	// 1. Small diff keeps full Source, Callers, Callees, truncated=false, omits next_cursor & source_omitted.
	req := mcplib.CallToolRequest{}
	req.Params.Name = "diff_context"
	req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref"}
	res, err := srv.handleDiffContext(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, resultText(res))
	parsed := resultJSON(t, res)
	require.Equal(t, false, parsed["truncated"])
	require.Equal(t, float64(1), parsed["total_files"])
	require.Equal(t, float64(2), parsed["total_symbols"])
	require.NotContains(t, parsed, "next_cursor")
	require.NotContains(t, parsed, "source_omitted")
	syms := parsed["files"].([]any)[0].(map[string]any)["symbols"].([]any)
	var targetSym map[string]any
	for _, s := range syms {
		m := s.(map[string]any)
		if m["name"] == "Target" {
			targetSym = m
		}
	}
	require.NotNil(t, targetSym)
	require.Contains(t, targetSym["source"], "func Target()")
	require.NotEmpty(t, targetSym["callers"])
	require.NotEmpty(t, targetSym["callees"])

	// 2. Real two-call timing-jitter test: Call 1 and Call 2 finish a different number of
	// files under diffImpactBudget, changing UNKNOWN vs LOW/MEDIUM risk assignments, yet
	// pagination succeeds with zero skips and zero duplicates because order is canonical path
	// order and the fingerprint binds to the changed-symbol set rather than risk order.
	t.Run("impact_budget_jitter_does_not_invalidate_cursor", func(t *testing.T) {
		jDir, _ := multiFileDiffRepo(t, 4, true)
		jg := graph.New()
		jIdx := indexer.New(jg, testRegistry(), config.Default().Index, zap.NewNop())
		_, jErr := jIdx.Index(jDir)
		require.NoError(t, jErr)
		jSrv := NewServer(query.NewEngine(jg), jg, jIdx, nil, zap.NewNop(), nil)
		jSrv.diffImpactBudget = 120 * time.Millisecond

		// Reference full symbol set (unbounded).
		refReq := mcplib.CallToolRequest{}
		refReq.Params.Name = "diff_context"
		refReq.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0}
		refRes, err := jSrv.handleDiffContext(t.Context(), refReq)
		require.NoError(t, err)
		refObj := resultJSON(t, refRes)
		var wantIDs []string
		for _, fg := range refObj["files"].([]any) {
			for _, sym := range fg.(map[string]any)["symbols"].([]any) {
				wantIDs = append(wantIDs, sym.(map[string]any)["id"].(string))
			}
		}
		require.Len(t, wantIDs, 4)

		// Call 1 stalls at file 2 (different risk cut-off), tight cap splits across pages.
		slow1 := &slowImpactReader{Reader: jg, stallAt: 2}
		ctx1 := withRequestView(t.Context(), &requestView{kind: requestViewKindWorktree, viewRoot: jDir, reader: slow1})
		p1Req := mcplib.CallToolRequest{}
		p1Req.Params.Name = "diff_context"
		p1Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 620}
		p1Res, err := jSrv.handleDiffContext(ctx1, p1Req)
		require.NoError(t, err)
		require.False(t, p1Res.IsError, resultText(p1Res))
		p1Obj := resultJSON(t, p1Res)
		require.Equal(t, true, p1Obj["truncated"])
		nextCursor, _ := p1Obj["next_cursor"].(string)
		require.NotEmpty(t, nextCursor)
		_, p1Sig := decodeTaggedCursor(nextCursor)
		require.True(t, strings.HasPrefix(p1Sig, diffCursorModePath), "incomplete walk must emit path-mode cursor, got %q", p1Sig)

		seen := map[string]bool{}
		for _, fg := range p1Obj["files"].([]any) {
			for _, sym := range fg.(map[string]any)["symbols"].([]any) {
				seen[sym.(map[string]any)["id"].(string)] = true
			}
		}
		require.NotEmpty(t, seen)
		require.Less(t, len(seen), len(wantIDs))

		// Call 2 stalls at file 4 (more files complete -> different UNKNOWN/LOW risks),
		// yet continuation succeeds and finishes the diff with zero skips/duplicates.
		slow2 := &slowImpactReader{Reader: jg, stallAt: 4}
		ctx2 := withRequestView(t.Context(), &requestView{kind: requestViewKindWorktree, viewRoot: jDir, reader: slow2})
		p2Req := mcplib.CallToolRequest{}
		p2Req.Params.Name = "diff_context"
		p2Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": nextCursor}
		p2Res, err := jSrv.handleDiffContext(ctx2, p2Req)
		require.NoError(t, err)
		require.False(t, p2Res.IsError, "timing jitter must not invalidate page-2 cursor: %s", resultText(p2Res))
		p2Obj := resultJSON(t, p2Res)
		require.Equal(t, false, p2Obj["truncated"])
		for _, fg := range p2Obj["files"].([]any) {
			for _, sym := range fg.(map[string]any)["symbols"].([]any) {
				id := sym.(map[string]any)["id"].(string)
				require.False(t, seen[id], "duplicate symbol %s across jittered pages", id)
				seen[id] = true
			}
		}
		require.Len(t, seen, len(wantIDs))
		for _, id := range wantIDs {
			require.True(t, seen[id], "missing symbol %s after jittered walk", id)
		}

		// Call 2 finishing completely (complete: false -> true) still honors the "p2:"
		// path-mode cursor without invalidation.
		ctxFast := withRequestView(t.Context(), &requestView{kind: requestViewKindWorktree, viewRoot: jDir, reader: jg})
		p2FastRes, err := jSrv.handleDiffContext(ctxFast, p2Req)
		require.NoError(t, err)
		require.False(t, p2FastRes.IsError, "p2:-mode cursor must remain valid when call 2 finishes within budget: %s", resultText(p2FastRes))
		require.Equal(t, false, resultJSON(t, p2FastRes)["truncated"])
	})

	// 2b. Complete impact walk on a large (>50 symbol) diff keeps risk-first ordering
	// ("r2:" cursor) so HIGH/MEDIUM files appear on page 1 even if alphabetically last,
	// and explicitly refuses if page 2's walk becomes incomplete.
	t.Run("complete_large_diff_preserves_risk_first_order", func(t *testing.T) {
		rDir, rRun, rWrite := initDiffBudgetRepo(t)
		writeLarge := func(ver string) {
			for f := 0; f < 3; f++ {
				var b strings.Builder
				b.WriteString("package pkg\n\n")
				for s := 0; s < 18; s++ {
					fmt.Fprintf(&b, "func Cold%dSym%02d() string { return %q }\n", f+1, s, fmt.Sprintf("%s-%d-%02d", ver, f+1, s))
				}
				rWrite(fmt.Sprintf("pkg/a_cold%d.go", f+1), b.String())
			}
			rWrite("pkg/z_hot.go", fmt.Sprintf("package pkg\n\nfunc HotTarget() string { return %q }\nfunc HotHelper() string { return HotTarget() }\n", ver))
			var callers strings.Builder
			callers.WriteString("package pkg\n\n")
			for c := 0; c < 12; c++ {
				fmt.Fprintf(&callers, "func Caller%02d() string { return HotTarget() }\n", c)
			}
			rWrite("pkg/callers.go", callers.String())
		}
		writeLarge("base")
		rRun("add", ".")
		rRun("commit", "-m", "base")
		rRun("tag", "base-ref")
		writeLarge("head")
		rRun("add", ".")
		rRun("commit", "-m", "head")

		rg := graph.New()
		rIdx := indexer.New(rg, testRegistry(), config.Default().Index, zap.NewNop())
		_, rErr := rIdx.Index(rDir)
		require.NoError(t, rErr)
		rSrv := NewServer(query.NewEngine(rg), rg, rIdx, nil, zap.NewNop(), nil)

		p1Req := mcplib.CallToolRequest{}
		p1Req.Params.Name = "diff_context"
		p1Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0}
		p1Res, err := rSrv.handleDiffContext(t.Context(), p1Req)
		require.NoError(t, err)
		require.False(t, p1Res.IsError, resultText(p1Res))
		p1Obj := resultJSON(t, p1Res)
		require.Equal(t, true, p1Obj["complete"])
		require.Equal(t, true, p1Obj["truncated"])
		p1Files := p1Obj["files"].([]any)
		require.NotEmpty(t, p1Files)
		firstFile := p1Files[0].(map[string]any)
		require.Equal(t, "pkg/z_hot.go", firstFile["file_path"], "higher-risk file must sort first on page 1 when complete==true")
		require.NotEqual(t, "LOW", firstFile["risk"])

		rCursor, _ := p1Obj["next_cursor"].(string)
		require.NotEmpty(t, rCursor)
		_, rSig := decodeTaggedCursor(rCursor)
		require.True(t, strings.HasPrefix(rSig, diffCursorModeRisk), "complete walk must emit risk-mode cursor, got %q", rSig)

		seen := map[string]bool{}
		for _, id := range diffPayloadSymbolIDs(t, p1Obj) {
			seen[id] = true
		}
		require.Len(t, seen, 50)

		p2Req := mcplib.CallToolRequest{}
		p2Req.Params.Name = "diff_context"
		p2Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": rCursor}
		p2Res, err := rSrv.handleDiffContext(t.Context(), p2Req)
		require.NoError(t, err)
		require.False(t, p2Res.IsError, resultText(p2Res))
		p2Obj := resultJSON(t, p2Res)
		require.Equal(t, false, p2Obj["truncated"])
		for _, id := range diffPayloadSymbolIDs(t, p2Obj) {
			require.False(t, seen[id], "duplicate symbol %s across risk-ordered pages", id)
			seen[id] = true
		}
		require.Len(t, seen, 55)

		// If page 2 exhausts the impact budget (complete: true -> false), the "r2:"
		// cursor must refuse cleanly instead of silently mixing orders.
		rSrv.diffImpactBudget = 120 * time.Millisecond
		stalledReader := &slowImpactReader{Reader: rg, stallAt: 1}
		stalledCtx := withRequestView(t.Context(), &requestView{kind: requestViewKindWorktree, viewRoot: rDir, reader: stalledReader})
		stalledRes, err := rSrv.handleDiffContext(stalledCtx, p2Req)
		require.NoError(t, err)
		require.True(t, stalledRes.IsError)
		require.Contains(t, resultText(stalledRes), "cursor invalidated")
	})

	// 3. Real diff change invalidates an active cursor.
	page1Req := mcplib.CallToolRequest{}
	page1Req.Params.Name = "diff_context"
	page1Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 260}
	page1Res, err := srv.handleDiffContext(t.Context(), page1Req)
	require.NoError(t, err)
	require.False(t, page1Res.IsError, resultText(page1Res))
	savedCursor, _ := resultJSON(t, page1Res)["next_cursor"].(string)
	require.NotEmpty(t, savedCursor)

	write("pkg/a.go", "package pkg\n\nfunc Helper() int { return 2 }\n\nfunc Target() int { return Helper() + 1 }\n\nfunc Added() int { return 3 }\n")
	run("add", ".")
	run("commit", "-m", "add symbol")
	_, err = idx.Index(dir)
	require.NoError(t, err)

	changedReq := mcplib.CallToolRequest{}
	changedReq.Params.Name = "diff_context"
	changedReq.Params.Arguments = map[string]any{
		"scope":    "compare",
		"base_ref": "base-ref",
		"cursor":   savedCursor,
	}
	res, err = srv.handleDiffContext(t.Context(), changedReq)
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, resultText(res), "cursor invalidated")
	require.Contains(t, resultText(res), "restart without cursor")

	// 4. Untagged and malformed cursors are rejected explicitly.
	for _, badCur := range []string{encodeCursor(1), "not-a-valid-cursor"} {
		untaggedReq := mcplib.CallToolRequest{}
		untaggedReq.Params.Name = "diff_context"
		untaggedReq.Params.Arguments = map[string]any{
			"scope":    "compare",
			"base_ref": "base-ref",
			"cursor":   badCur,
		}
		res, err = srv.handleDiffContext(t.Context(), untaggedReq)
		require.NoError(t, err)
		require.True(t, res.IsError, "cursor %q must be rejected", badCur)
		require.Contains(t, resultText(res), "cursor invalidated")
	}

	// 5. Signed cursor passed after the diff is emptied returns clear restart error.
	emptyReq := mcplib.CallToolRequest{}
	emptyReq.Params.Name = "diff_context"
	emptyReq.Params.Arguments = map[string]any{
		"scope":  "unstaged",
		"cursor": savedCursor,
	}
	res, err = srv.handleDiffContext(t.Context(), emptyReq)
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, resultText(res), "cursor invalidated")
	require.Contains(t, resultText(res), "restart without cursor")

	// 6. Compact mode emits next_cursor past 50 symbols so compact callers can paginate.
	t.Run("compact_mode_pagination", func(t *testing.T) {
		cSrv, _, _ := buildLargeDiffFixture(t, 200)
		cReq := mcplib.CallToolRequest{}
		cReq.Params.Name = "diff_context"
		cReq.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "compact": true}
		cRes, err := cSrv.handleDiffContext(t.Context(), cReq)
		require.NoError(t, err)
		require.False(t, cRes.IsError, resultText(cRes))
		p1Text := resultText(cRes)
		require.Contains(t, p1Text, "... truncated (60 total symbols, 0 of 4 files omitted, next_cursor=")
		_, after, found := strings.Cut(p1Text, "next_cursor=")
		require.True(t, found)
		cCursor, _, found := strings.Cut(after, ")")
		require.True(t, found)
		require.NotEmpty(t, cCursor)

		cReq2 := mcplib.CallToolRequest{}
		cReq2.Params.Name = "diff_context"
		cReq2.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "compact": true, "cursor": cCursor}
		cRes2, err := cSrv.handleDiffContext(t.Context(), cReq2)
		require.NoError(t, err)
		require.False(t, cRes2.IsError, resultText(cRes2))
		p2Text := resultText(cRes2)
		require.NotContains(t, p2Text, "... truncated")
		p2Lines := strings.Split(strings.TrimSpace(p2Text), "\n")
		require.Len(t, p2Lines, 10, "second compact page must return the remaining 10 symbols")
	})
}

func TestDiffContextTightCapBareStubsAndZeroFloor(t *testing.T) {
	dir, run, write := initDiffBudgetRepo(t)
	write("pkg/a.go", "package pkg\n\nfunc Alpha(a, b, c string) string { return a + b + c }\nfunc Beta(a, b, c string) string { return a + b + c }\nfunc Gamma(a, b, c string) string { return a + b + c }\n")
	run("add", ".")
	run("commit", "-m", "base")
	run("tag", "base-ref")

	write("pkg/a.go", "package pkg\n\nfunc Alpha(a, b, c string) string { return a + b + c + \"!\" }\nfunc Beta(a, b, c string) string { return a + b + c + \"!\" }\nfunc Gamma(a, b, c string) string { return a + b + c + \"!\" }\n")
	run("add", ".")
	run("commit", "-m", "head")

	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)

	// Inflate signature metadata so stripped-source symbol 1 still exceeds cap while 1 bare stub fits.
	for _, id := range []string{"pkg/a.go::Alpha", "pkg/a.go::Beta", "pkg/a.go::Gamma"} {
		n := g.GetNode(id)
		require.NotNil(t, n)
		if n.Meta == nil {
			n.Meta = map[string]any{}
		}
		n.Meta["signature"] = "func " + n.Name + "(" + strings.Repeat("arg string, ", 30) + ") string"
	}
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)

	// Extreme cap: falls back to bare symbol stub + next_cursor.
	stubReq := mcplib.CallToolRequest{}
	stubReq.Params.Name = "diff_context"
	stubReq.Params.Arguments = map[string]any{
		"scope":     "compare",
		"base_ref":  "base-ref",
		"max_bytes": 380,
	}
	res, err := srv.handleDiffContext(t.Context(), stubReq)
	require.NoError(t, err)
	require.False(t, res.IsError, resultText(res))
	raw := resultText(res)
	require.LessOrEqual(t, len(raw), 380)
	parsed := resultJSON(t, res)
	require.Equal(t, true, parsed["source_omitted"])
	require.Equal(t, true, parsed["truncated"])
	require.Equal(t, float64(0), parsed["omitted_files"])
	require.NotEmpty(t, parsed["next_cursor"])
	syms := parsed["files"].([]any)[0].(map[string]any)["symbols"].([]any)
	require.Len(t, syms, 1)
	stub := syms[0].(map[string]any)
	require.NotEmpty(t, stub["id"])
	require.NotEmpty(t, stub["name"])
	require.NotEmpty(t, stub["kind"])
	require.NotContains(t, stub, "signature")
	require.NotContains(t, stub, "source")
	require.NotContains(t, stub, "callers")
	require.NotContains(t, stub, "callees")

	// Sub-skeleton cap: returns files: [] with a bookmark next_cursor at the current offset
	// so the caller can retry with a larger budget without losing position.
	zeroReq := mcplib.CallToolRequest{}
	zeroReq.Params.Name = "diff_context"
	zeroReq.Params.Arguments = map[string]any{
		"scope":     "compare",
		"base_ref":  "base-ref",
		"max_bytes": 120,
	}
	res, err = srv.handleDiffContext(t.Context(), zeroReq)
	require.NoError(t, err)
	require.False(t, res.IsError, resultText(res))
	zeroParsed := resultJSON(t, res)
	require.Empty(t, zeroParsed["files"])
	require.Equal(t, true, zeroParsed["truncated"])
	require.Equal(t, float64(1), zeroParsed["total_files"])
	require.Equal(t, float64(1), zeroParsed["omitted_files"], "zero-row budget floor must count trimmed files as omitted")
	resumeCur, _ := zeroParsed["next_cursor"].(string)
	require.NotEmpty(t, resumeCur, "zero-row floor must emit a bookmark cursor at current offset")
	resumeOff, resumeSig := decodeTaggedCursor(resumeCur)
	require.Equal(t, 0, resumeOff)
	require.NotEmpty(t, resumeSig)

	// Retrying from that bookmark cursor with a larger budget resumes cleanly from offset 0.
	retryReq := mcplib.CallToolRequest{}
	retryReq.Params.Name = "diff_context"
	retryReq.Params.Arguments = map[string]any{
		"scope":     "compare",
		"base_ref":  "base-ref",
		"max_bytes": 0,
		"cursor":    resumeCur,
	}
	retryRes, err := srv.handleDiffContext(t.Context(), retryReq)
	require.NoError(t, err)
	require.False(t, retryRes.IsError, resultText(retryRes))
	retryParsed := resultJSON(t, retryRes)
	require.Equal(t, false, retryParsed["truncated"])
	require.Equal(t, float64(0), retryParsed["omitted_files"])
	wantTotal := int(zeroParsed["total_symbols"].(float64))
	require.Equal(t, 3, wantTotal, "#2372 declaration cap excludes parameter rows")
	require.Len(t, retryParsed["files"].([]any)[0].(map[string]any)["symbols"].([]any), wantTotal)
}

func TestDiffContextBudgetAndFreshnessOmittedFilesAgree(t *testing.T) {
	// 1. Pass-3 byte budget trimming reports omitted_files as files strictly after
	// this page's window (never counting earlier pages, and 0 on the final page).
	t.Run("budget_trim_reports_omitted_files_after_window", func(t *testing.T) {
		srv, _, wantIDs := buildLargeDiffFixture(t, 900)
		allPaths := []string{"pkg/file1.go", "pkg/file2.go", "pkg/file3.go", "pkg/file4.go"}
		var seen []string
		seenFiles := make(map[string]bool, len(allPaths))
		cursor := ""
		sawBudgetOmitted := false
		sawFinalZero := false
		prevOmitted := 4
		for page := 0; page < 50; page++ {
			args := map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 650}
			if cursor != "" {
				args["cursor"] = cursor
			}
			req := mcplib.CallToolRequest{}
			req.Params.Name = "diff_context"
			req.Params.Arguments = args
			res, err := srv.handleDiffContext(t.Context(), req)
			require.NoError(t, err)
			require.False(t, res.IsError, resultText(res))
			parsed := resultJSON(t, res)
			files := parsed["files"].([]any)
			totalFiles := int(parsed["total_files"].(float64))
			omittedFiles := int(parsed["omitted_files"].(float64))
			require.Equal(t, 4, totalFiles)
			require.LessOrEqual(t, omittedFiles, prevOmitted, "page %d omitted_files must not grow across pages", page)
			prevOmitted = omittedFiles

			require.NotEmpty(t, files)
			for _, f := range files {
				fp := f.(map[string]any)["file_path"].(string)
				seenFiles[fp] = true
			}
			wantUnseen := len(allPaths) - len(seenFiles)
			require.Equal(t, wantUnseen, omittedFiles, "page %d omitted_files must count only unseen files", page)
			if omittedFiles > 0 {
				sawBudgetOmitted = true
			}
			seen = append(seen, diffPayloadSymbolIDs(t, parsed)...)
			next, _ := parsed["next_cursor"].(string)
			if next == "" {
				require.Equal(t, false, parsed["truncated"])
				require.Equal(t, 0, omittedFiles, "final page must report omitted_files=0")
				sawFinalZero = true
				break
			}
			cursor = next
		}
		require.True(t, sawBudgetOmitted, "expected at least one budget-trimmed page with omitted_files > 0")
		require.True(t, sawFinalZero, "expected walk to reach final page with omitted_files=0")
		require.Len(t, seen, len(wantIDs))
		require.ElementsMatch(t, wantIDs, seen)

		// 55-file cap pagination: Page 1 omits 5 files; final Page 2 reports omitted_files=0.
		dir55 := manyEditedFunctionsRepo(t, 55)
		g55 := graph.New()
		idx55 := indexer.New(g55, testRegistry(), config.Default().Index, zap.NewNop())
		_, err := idx55.Index(dir55)
		require.NoError(t, err)
		srv55 := NewServer(query.NewEngine(g55), g55, idx55, nil, zap.NewNop(), nil)

		p1Req := mcplib.CallToolRequest{}
		p1Req.Params.Name = "diff_context"
		p1Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0}
		p1Res, err := srv55.handleDiffContext(t.Context(), p1Req)
		require.NoError(t, err)
		require.False(t, p1Res.IsError, resultText(p1Res))
		p1Obj := resultJSON(t, p1Res)
		require.Equal(t, float64(55), p1Obj["total_files"])
		require.Equal(t, float64(5), p1Obj["omitted_files"])
		require.Equal(t, true, p1Obj["truncated"])
		p1Cur, _ := p1Obj["next_cursor"].(string)
		require.NotEmpty(t, p1Cur)

		p2Req := mcplib.CallToolRequest{}
		p2Req.Params.Name = "diff_context"
		p2Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": p1Cur}
		p2Res, err := srv55.handleDiffContext(t.Context(), p2Req)
		require.NoError(t, err)
		require.False(t, p2Res.IsError, resultText(p2Res))
		p2Obj := resultJSON(t, p2Res)
		require.Equal(t, float64(55), p2Obj["total_files"])
		require.Len(t, p2Obj["files"].([]any), 5)
		require.Equal(t, float64(0), p2Obj["omitted_files"], "final page 2 must report omitted_files=0, not 50")
		require.Equal(t, false, p2Obj["truncated"])
		require.NotContains(t, p2Obj, "next_cursor")
	})

	// 2. Late freshness trimming increments omitted_files only by newly dropped trailing
	// file groups (never re-counting earlier pages) and never re-adds omitted_files if
	// a fields projection removed it.
	t.Run("late_freshness_trim_updates_and_preserves_omitted_files_projection", func(t *testing.T) {
		// Page 2 payload: f0 was already returned on Page 1; this page carries f1 + f2
		// with 1 file (f3) still after this window -> omitted_files=1.
		page2Sig := diffCursorModeRisk + "aabbccdd11223344"
		page2Cursor := encodeResumeCursor(5, page2Sig)
		payload := map[string]any{
			"files": []map[string]any{
				{
					"file_path": "pkg/f1.go",
					"risk":      "LOW",
					"symbols": []map[string]any{
						{"id": "pkg/f1.go::S0", "name": "S0", "kind": "function", "start_line": 1, "source": strings.Repeat("a", 200)},
					},
				},
				{
					"file_path": "pkg/f2.go",
					"risk":      "LOW",
					"symbols": []map[string]any{
						{"id": "pkg/f2.go::S1", "name": "S1", "kind": "function", "start_line": 1, "source": strings.Repeat("b", 200)},
						{"id": "pkg/f2.go::S2", "name": "S2", "kind": "function", "start_line": 10, "source": strings.Repeat("c", 200)},
					},
				},
			},
			"total_symbols": 10,
			"total_files":   4,
			"omitted_files": 1,
			"truncated":     true,
			"complete":      true,
			"next_cursor":   encodeResumeCursor(8, page2Sig),
			"freshness": map[string]any{
				"requested_view": "worktree:wt-1",
				"actual_view":    "worktree:wt-1",
				"exact":          true,
			},
		}
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		const capBytes = 430
		require.Greater(t, len(raw), capBytes)
		req := mcplib.CallToolRequest{}
		req.Params.Name = "diff_context"
		req.Params.Arguments = map[string]any{"max_bytes": capBytes, "cursor": page2Cursor}

		// Without a handler context hint, a partial/offset page must refuse to
		// trim rather than interleaving page-locally and emitting a wrong cursor.
		noHintRes := fitToolFreshnessBudget(t.Context(), req, mcplib.NewToolResultText(string(raw)))
		require.True(t, noHintRes.IsError, "no-hint offset page must refuse to trim: %s", resultText(noHintRes))
		require.Contains(t, resultText(noHintRes), "freshness exceeds max_bytes")

		// With a handler context hint supplying global slot positions, trimming
		// drops trailing groups cleanly and updates omitted_files.
		hintCtx := withDiffContextTrimHint(t.Context())
		*diffContextTrimHintFromContext(hintCtx) = diffContextTrimHint{
			populated:    true,
			orderSig:     page2Sig,
			totalSymbols: 10,
			orderedSyms: []diffWindowSymLoc{
				{groupPos: 0, upfrontOffset: 5},
				{groupPos: 1, upfrontOffset: 6},
				{groupPos: 1, upfrontOffset: 7},
			},
			nextOffset: func(keep int) int { return 5 + keep },
			omittedFiles: func(keep int) int {
				if keep <= 1 {
					return 2
				}
				return 1
			},
		}
		res := fitToolFreshnessBudget(hintCtx, req, mcplib.NewToolResultText(string(raw)))
		require.False(t, res.IsError, resultText(res))
		require.LessOrEqual(t, len(resultText(res)), capBytes)
		got := resultJSON(t, res)
		gotFiles := got["files"].([]any)
		require.Len(t, gotFiles, 1, "trailing file group must be dropped to fit cap")
		require.Equal(t, float64(4), got["total_files"])
		require.Equal(t, float64(2), got["omitted_files"], "omitted_files must be orig(1)+dropped(1)=2, not counting page 1")
		nextOff, nextSig := decodeTaggedCursor(got["next_cursor"].(string))
		require.Equal(t, 6, nextOff)
		require.Equal(t, page2Sig, nextSig)

		// When omitted_files is absent (e.g. projected out), late freshness trim must not re-add it.
		projected := maps.Clone(payload)
		delete(projected, "omitted_files")
		projRaw, err := json.Marshal(projected)
		require.NoError(t, err)
		projRes := fitToolFreshnessBudget(hintCtx, req, mcplib.NewToolResultText(string(projRaw)))
		require.False(t, projRes.IsError, resultText(projRes))
		projGot := resultJSON(t, projRes)
		require.NotContains(t, projGot, "omitted_files", "projected-out omitted_files must not be added back")
	})
}

func TestDiffContextVerificationDropsRecomputeFingerprintAndCursor(t *testing.T) {
	// 1. Upfront verification drop excludes unverified file from fingerprint, total_files,
	// and pagination window, uses p2:-mode consistently with complete=false, and reports
	// omitted_files=0 on the final page.
	t.Run("upfront_verification_drop_paginates_cleanly", func(t *testing.T) {
		srv, dir, allIDs := buildLargeDiffFixture(t, 900)
		// Externally modify pkg/file2.go on disk without re-indexing so #2350 drops it upfront.
		f2Path := filepath.Join(dir, "pkg", "file2.go")
		origBytes, err := os.ReadFile(f2Path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(f2Path, append(origBytes, []byte("\n// external unindexed edit\n")...), 0o644))

		var wantVerified []string
		for _, id := range allIDs {
			if !strings.HasPrefix(id, "pkg/file2.go::") {
				wantVerified = append(wantVerified, id)
			}
		}
		require.Len(t, wantVerified, 45)

		var seen []string
		cursor := ""
		sawFinalZero := false
		for page := 0; page < 40; page++ {
			args := map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 2500}
			if cursor != "" {
				args["cursor"] = cursor
			}
			req := mcplib.CallToolRequest{}
			req.Params.Name = "diff_context"
			req.Params.Arguments = args
			res, err := srv.handleDiffContext(t.Context(), req)
			require.NoError(t, err)
			require.False(t, res.IsError, "page %d error: %s", page, resultText(res))
			parsed := resultJSON(t, res)
			require.Equal(t, false, parsed["complete"])
			require.Equal(t, []any{"pkg/file2.go"}, parsed["unverified_files"])
			require.Equal(t, float64(3), parsed["total_files"])
			require.Equal(t, float64(45), parsed["total_symbols"])
			seen = append(seen, diffPayloadSymbolIDs(t, parsed)...)
			next, _ := parsed["next_cursor"].(string)
			if next == "" {
				require.Equal(t, float64(0), parsed["omitted_files"], "final page must report omitted_files=0")
				sawFinalZero = true
				break
			}
			_, sig := decodeTaggedCursor(next)
			require.True(t, strings.HasPrefix(sig, diffCursorModePath), "upfront incomplete diff must use p2:-mode consistently with fitDiffContextFreshnessJSON")
			cursor = next
		}
		require.True(t, sawFinalZero)
		require.Len(t, seen, len(wantVerified))
		require.ElementsMatch(t, wantVerified, seen)
	})

	// 2. Repeating late hydration drop with disk left untouched keeps the cursor in the
	// upfront coordinate space (treating dropped rows as consumed), so Page 2 succeeds
	// without cursor invalidation — both unbounded and under tight byte budgets — and
	// an actual disk edit before Page 2 triggers one honest restart.
	t.Run("late_hydration_drop_untouched_disk_pages_through_cleanly", func(t *testing.T) {
		srv, dir, allIDs := buildLargeDiffFixture(t, 200)
		// Corrupt pkg/file2.go nodes' EndLine so mapVerifiedGitDiffContext admits
		// pkg/file2.go (file bytes still match FileMetaRow) and late hydrateFromRaw
		// drops pkg/file2.go on every page it appears in.
		for s := 0; s < 15; s++ {
			corruptNode := srv.graph.GetNode(fmt.Sprintf("pkg/file2.go::File2Sym%02d", s))
			require.NotNil(t, corruptNode)
			corruptNode.EndLine = 99999
		}

		p1Ctx := withDiffContextTrimHint(t.Context())
		p1Req := mcplib.CallToolRequest{}
		p1Req.Params.Name = "diff_context"
		p1Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0}
		p1Res, err := srv.handleDiffContext(p1Ctx, p1Req)
		require.NoError(t, err)
		require.False(t, p1Res.IsError, resultText(p1Res))
		p1 := resultJSON(t, p1Res)
		require.Equal(t, false, p1["complete"])
		require.Equal(t, []any{"pkg/file2.go"}, p1["unverified_files"])
		require.Equal(t, float64(4), p1["total_files"])
		require.Equal(t, float64(60), p1["total_symbols"])
		require.Equal(t, float64(0), p1["omitted_files"])
		require.Equal(t, true, p1["truncated"])
		p1IDs := diffPayloadSymbolIDs(t, p1)
		require.Len(t, p1IDs, 37, "37 surviving symbols (file1:13 + file3:12 + file4:12)")

		nextCur, _ := p1["next_cursor"].(string)
		require.NotEmpty(t, nextCur)
		nextOff, nextSig := decodeTaggedCursor(nextCur)
		require.Equal(t, 50, nextOff, "cursor offset must stay in upfront coordinate space (50, consuming file2's 15 rows)")

		wantUpfrontGroups := []diffFingerprintGroup{
			{filePath: "pkg/file1.go", ids: allIDs[0:15]},
			{filePath: "pkg/file2.go", ids: allIDs[15:30]},
			{filePath: "pkg/file3.go", ids: allIDs[30:45]},
			{filePath: "pkg/file4.go", ids: allIDs[45:60]},
		}
		require.Equal(t, diffGroupsFingerprint(diffCursorModeRisk, wantUpfrontGroups), nextSig)

		// Leave pkg/file2.go completely UNTOUCHED on disk: Page 2 must accept nextCur
		// and return file4's remaining 10 symbols with omitted_files=0.
		p2Req := mcplib.CallToolRequest{}
		p2Req.Params.Name = "diff_context"
		p2Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": nextCur}
		p2Res, err := srv.handleDiffContext(t.Context(), p2Req)
		require.NoError(t, err)
		require.False(t, p2Res.IsError, "page 2 must succeed with untouched disk after late drop: %s", resultText(p2Res))
		p2 := resultJSON(t, p2Res)
		require.Equal(t, false, p2["truncated"])
		require.Equal(t, float64(0), p2["omitted_files"])
		require.NotContains(t, p2, "next_cursor")
		p2IDs := diffPayloadSymbolIDs(t, p2)
		require.Len(t, p2IDs, 8, "page 2 must return remaining 8 surviving symbols (file1:2 + file3:3 + file4:3)")
		var wantSurviving []string
		wantSurviving = append(wantSurviving, allIDs[0:15]...)
		wantSurviving = append(wantSurviving, allIDs[30:60]...)
		p12IDs := append(append([]string(nil), p1IDs...), p2IDs...)
		require.Len(t, p12IDs, len(wantSurviving))
		require.ElementsMatch(t, wantSurviving, p12IDs, "page 1 + page 2 must cover all surviving symbols with zero skips/duplicates")

		// Budget-trimmed walk over the same untouched-disk late-drop fixture must also
		// visit every surviving symbol (45 total) with zero skips or duplicates.
		var budgetSeen []string
		cur := ""
		for page := 0; page < 40; page++ {
			args := map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 1800}
			if cur != "" {
				args["cursor"] = cur
			}
			bReq := mcplib.CallToolRequest{}
			bReq.Params.Name = "diff_context"
			bReq.Params.Arguments = args
			bRes, err := srv.handleDiffContext(t.Context(), bReq)
			require.NoError(t, err)
			require.False(t, bRes.IsError, "budget page %d failed: %s", page, resultText(bRes))
			bObj := resultJSON(t, bRes)
			budgetSeen = append(budgetSeen, diffPayloadSymbolIDs(t, bObj)...)
			nxt, _ := bObj["next_cursor"].(string)
			if nxt == "" {
				require.Equal(t, float64(0), bObj["omitted_files"])
				break
			}
			cur = nxt
		}
		require.Len(t, budgetSeen, len(wantSurviving))
		require.ElementsMatch(t, wantSurviving, budgetSeen)

		// Late freshness trimming after a late hydration drop uses the handler context
		// hint to binary-search a partial prefix with exact upfront offsets (advancing
		// past offset 0 instead of repeating zero rows forever).
		p1Fresh := maps.Clone(p1)
		p1Fresh["freshness"] = map[string]any{"requested_view": "worktree:wt-1", "actual_view": "worktree:wt-1", "exact": true}
		p1FreshRaw, err := json.Marshal(p1Fresh)
		require.NoError(t, err)
		stripReq := mcplib.CallToolRequest{}
		stripReq.Params.Name = "diff_context"
		stripReq.Params.Arguments = map[string]any{"max_bytes": len(p1FreshRaw) - 200}
		stripRes := fitToolFreshnessBudget(p1Ctx, stripReq, mcplib.NewToolResultText(string(p1FreshRaw)))
		require.False(t, stripRes.IsError, resultText(stripRes))
		stripObj := resultJSON(t, stripRes)
		stripOff, stripSig := decodeTaggedCursor(stripObj["next_cursor"].(string))
		require.Equal(t, 50, stripOff, "source-stripped late freshness trim must preserve upfront offset 50")
		require.Equal(t, nextSig, stripSig)

		// A tighter cap keeps a round-robin prefix across gaps left by file2.
		// Require a non-empty prefix and an
		// advancing cursor whose continuation finishes all surviving rows cleanly.
		partialReq := mcplib.CallToolRequest{}
		partialReq.Params.Name = "diff_context"
		partialReq.Params.Arguments = map[string]any{"max_bytes": 3200}
		partialRes := fitToolFreshnessBudget(p1Ctx, partialReq, mcplib.NewToolResultText(string(p1FreshRaw)))
		require.False(t, partialRes.IsError, resultText(partialRes))
		require.LessOrEqual(t, len(resultText(partialRes)), 3200)
		partialObj := resultJSON(t, partialRes)
		partialIDs := diffPayloadSymbolIDs(t, partialObj)
		require.Greater(t, len(partialIDs), 15, "partial trim should span past 15 surviving symbols")
		require.Less(t, len(partialIDs), 37, "partial trim must drop trailing symbols to fit")
		partialCur, _ := partialObj["next_cursor"].(string)
		require.NotEmpty(t, partialCur)
		partialOff, partialSig := decodeTaggedCursor(partialCur)
		// Every round has four upfront slots; file2's slot is withheld. The
		// next surviving slot is 0, 2 or 3 within its round.
		survivingSlots := [...]int{0, 2, 3}
		wantPartialOff := 4*(len(partialIDs)/len(survivingSlots)) + survivingSlots[len(partialIDs)%len(survivingSlots)]
		require.Equal(t, wantPartialOff, partialOff, "cursor must point to the next surviving upfront slot")
		require.Less(t, partialOff, 50)
		require.Equal(t, nextSig, partialSig)

		// Continuation from partialCur with disk untouched must return the exact remaining
		// surviving symbols with zero skips or duplicates.
		contReq := mcplib.CallToolRequest{}
		contReq.Params.Name = "diff_context"
		contReq.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": partialCur}
		contRes, err := srv.handleDiffContext(t.Context(), contReq)
		require.NoError(t, err)
		require.False(t, contRes.IsError, "continuation from partial freshness cursor must succeed: %s", resultText(contRes))
		contObj := resultJSON(t, contRes)
		require.Equal(t, false, contObj["truncated"])
		require.Equal(t, float64(0), contObj["omitted_files"])
		combined := append(append([]string(nil), partialIDs...), diffPayloadSymbolIDs(t, contObj)...)
		require.Len(t, combined, len(wantSurviving))
		require.ElementsMatch(t, wantSurviving, combined)

		// Finally, if pkg/file2.go actually changes on disk before Page 2, upfront verification
		// drops it and returns one honest cursor-invalidated restart error.
		f2Path := filepath.Join(dir, "pkg", "file2.go")
		origBytes, err := os.ReadFile(f2Path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(f2Path, append(origBytes, []byte("\n// real disk edit\n")...), 0o644))
		driftRes, err := srv.handleDiffContext(t.Context(), p2Req)
		require.NoError(t, err)
		require.True(t, driftRes.IsError)
		require.Contains(t, resultText(driftRes), "cursor invalidated")
	})

	// 2b. With round-robin pagination, a file's declarations are spread across pages.
	// Corrupting only one declaration of pkg/file2.go drops that file and marks it
	// unverified on the page(s) whose window contains the corrupted declaration,
	// while its remaining declarations on later pages still come back verified.
	t.Run("single_declaration_late_drop_splits_verified_across_pages", func(t *testing.T) {
		srv, _, allIDs := buildLargeDiffFixture(t, 200)
		corruptNode := srv.graph.GetNode("pkg/file2.go::File2Sym05")
		require.NotNil(t, corruptNode)
		corruptNode.EndLine = 99999

		// Unbounded walk: Page 1 (slots 0..49) includes File2Sym00..12 (with File2Sym05),
		// so pkg/file2.go is dropped on Page 1; Page 2 (slots 50..59) includes only
		// File2Sym13..14, which both pass hydration and return verified.
		p1Req := mcplib.CallToolRequest{}
		p1Req.Params.Name = "diff_context"
		p1Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0}
		p1Res, err := srv.handleDiffContext(t.Context(), p1Req)
		require.NoError(t, err)
		require.False(t, p1Res.IsError, resultText(p1Res))
		p1 := resultJSON(t, p1Res)
		require.Equal(t, false, p1["complete"])
		require.Equal(t, []any{"pkg/file2.go"}, p1["unverified_files"])
		p1IDs := diffPayloadSymbolIDs(t, p1)
		require.Len(t, p1IDs, 37)
		for _, id := range p1IDs {
			require.False(t, strings.HasPrefix(id, "pkg/file2.go::"), "page 1 must drop pkg/file2.go: got %s", id)
		}
		p1Cur, _ := p1["next_cursor"].(string)
		require.NotEmpty(t, p1Cur)
		p1Off, _ := decodeTaggedCursor(p1Cur)
		require.Equal(t, 50, p1Off)

		p2Req := mcplib.CallToolRequest{}
		p2Req.Params.Name = "diff_context"
		p2Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": p1Cur}
		p2Res, err := srv.handleDiffContext(t.Context(), p2Req)
		require.NoError(t, err)
		require.False(t, p2Res.IsError, resultText(p2Res))
		p2 := resultJSON(t, p2Res)
		require.Equal(t, true, p2["complete"])
		require.NotContains(t, p2, "unverified_files")
		require.Equal(t, false, p2["truncated"])
		require.Equal(t, float64(0), p2["omitted_files"])
		p2IDs := diffPayloadSymbolIDs(t, p2)
		require.Len(t, p2IDs, 10)
		var p2File2 []string
		for _, id := range p2IDs {
			if strings.HasPrefix(id, "pkg/file2.go::") {
				p2File2 = append(p2File2, id)
			}
		}
		require.Equal(t, []string{"pkg/file2.go::File2Sym13", "pkg/file2.go::File2Sym14"}, p2File2)

		var wantSurviving []string
		wantSurviving = append(wantSurviving, allIDs[0:15]...)
		wantSurviving = append(wantSurviving, allIDs[28:30]...) // File2Sym13..14 survive on Page 2
		wantSurviving = append(wantSurviving, allIDs[30:60]...)
		combined := append(append([]string(nil), p1IDs...), p2IDs...)
		require.ElementsMatch(t, wantSurviving, combined)

		// Under tight max_bytes pagination, the page window containing File2Sym05
		// lists pkg/file2.go in unverified_files and omits it, while later page
		// windows that do not contain File2Sym05 return pkg/file2.go verified.
		var sawUnverifiedPage, sawVerifiedFile2After bool
		var budgetSeen []string
		seen := make(map[string]bool)
		cur := ""
		for page := 0; page < 40; page++ {
			args := map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 1800}
			if cur != "" {
				args["cursor"] = cur
			}
			bReq := mcplib.CallToolRequest{}
			bReq.Params.Name = "diff_context"
			bReq.Params.Arguments = args
			bRes, err := srv.handleDiffContext(t.Context(), bReq)
			require.NoError(t, err)
			require.False(t, bRes.IsError, "budget page %d failed: %s", page, resultText(bRes))
			bObj := resultJSON(t, bRes)
			ids := diffPayloadSymbolIDs(t, bObj)
			for _, id := range ids {
				require.False(t, seen[id], "duplicate declaration across pages: %s", id)
				seen[id] = true
				if !strings.HasPrefix(id, "pkg/file2.go::") {
					budgetSeen = append(budgetSeen, id)
				}
			}
			if uv, ok := bObj["unverified_files"].([]any); ok && len(uv) > 0 {
				sawUnverifiedPage = true
				require.Equal(t, []any{"pkg/file2.go"}, uv)
				require.Equal(t, false, bObj["complete"])
				for _, id := range ids {
					require.False(t, strings.HasPrefix(id, "pkg/file2.go::"), "unverified file must be withheld from this page")
				}
			} else if sawUnverifiedPage {
				for _, id := range ids {
					if strings.HasPrefix(id, "pkg/file2.go::") {
						sawVerifiedFile2After = true
					}
				}
			}
			cur, _ = bObj["next_cursor"].(string)
			if cur == "" {
				break
			}
		}
		require.Empty(t, cur, "budgeted walk must finish")
		require.False(t, seen[corruptNode.ID], "corrupted declaration must never be returned")
		wantOtherFiles := append(append([]string(nil), allIDs[:15]...), allIDs[30:]...)
		require.ElementsMatch(t, wantOtherFiles, budgetSeen, "all unaffected declarations must be returned exactly once")
		require.True(t, sawUnverifiedPage, "expected a page containing File2Sym05 to mark pkg/file2.go unverified")
		require.True(t, sawVerifiedFile2After, "expected a later page without File2Sym05 to return pkg/file2.go verified")
	})

	// 3. Single-page diff (<=50 symbols) with a late hydration drop + late freshness trim
	// must emit a usable cursor (via handler context hint) whose Page 2 finishes cleanly.
	t.Run("single_page_late_drop_freshness_trim_emits_usable_cursor", func(t *testing.T) {
		sDir, sRun, sWrite := initDiffBudgetRepo(t)
		write4 := func(ver string) {
			pad := strings.Repeat("v", 120)
			for f := 1; f <= 4; f++ {
				var b strings.Builder
				b.WriteString("package pkg\n\n")
				for s := 0; s < 4; s++ {
					fmt.Fprintf(&b, "func Single%dSym%02d() string {\n\t// %s %s\n\treturn %q\n}\n\n",
						f, s, ver, pad, fmt.Sprintf("%s-%d-%02d", ver, f, s))
				}
				sWrite(fmt.Sprintf("pkg/s%d.go", f), b.String())
			}
		}
		write4("base")
		sRun("add", ".")
		sRun("commit", "-m", "base")
		sRun("tag", "base-ref")
		write4("head")
		sRun("add", ".")
		sRun("commit", "-m", "head")

		sg := graph.New()
		sIdx := indexer.New(sg, testRegistry(), config.Default().Index, zap.NewNop())
		_, err := sIdx.Index(sDir)
		require.NoError(t, err)
		sSrv := NewServer(query.NewEngine(sg), sg, sIdx, nil, zap.NewNop(), nil)

		// Corrupt pkg/s2.go nodes so it passes upfront verification and fails only
		// late hydration on every page.
		for s := 0; s < 4; s++ {
			corrupt := sg.GetNode(fmt.Sprintf("pkg/s2.go::Single2Sym%02d", s))
			require.NotNil(t, corrupt)
			corrupt.EndLine = 99999
		}

		var wantSurviving []string
		for _, f := range []int{1, 3, 4} {
			for s := 0; s < 4; s++ {
				wantSurviving = append(wantSurviving, fmt.Sprintf("pkg/s%d.go::Single%dSym%02d", f, f, s))
			}
		}

		// Run through wrapToolHandler with a routed worktree view and tight max_bytes
		// where the single-page unpaginated result overflows after late freshness attachment
		// (exercising the real handler -> context hint -> fitDiffContextFreshnessJSON pipeline).
		sCtx := withDiffContextTrimHint(t.Context())
		p1Req := mcplib.CallToolRequest{}
		p1Req.Params.Name = "diff_context"
		p1Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0}
		p1Res, err := sSrv.handleDiffContext(sCtx, p1Req)
		require.NoError(t, err)
		require.False(t, p1Res.IsError, resultText(p1Res))
		p1Obj := resultJSON(t, p1Res)
		require.Equal(t, false, p1Obj["truncated"])
		require.Equal(t, false, p1Obj["complete"])
		require.Equal(t, float64(16), p1Obj["total_symbols"])
		require.Equal(t, float64(4), p1Obj["total_files"])
		require.NotContains(t, p1Obj, "next_cursor")
		require.Len(t, diffPayloadSymbolIDs(t, p1Obj), 12)

		p1Obj["freshness"] = map[string]any{"requested_view": "worktree:wt-1", "actual_view": "worktree:wt-1", "exact": true}
		p1Raw, err := json.Marshal(p1Obj)
		require.NoError(t, err)
		trimReq := mcplib.CallToolRequest{}
		trimReq.Params.Name = "diff_context"
		trimReq.Params.Arguments = map[string]any{"max_bytes": 1400}
		trimRes := fitToolFreshnessBudget(sCtx, trimReq, mcplib.NewToolResultText(string(p1Raw)))
		require.False(t, trimRes.IsError, resultText(trimRes))
		require.LessOrEqual(t, len(resultText(trimRes)), 1400)
		trimObj := resultJSON(t, trimRes)
		require.Equal(t, true, trimObj["truncated"])
		trimIDs := diffPayloadSymbolIDs(t, trimObj)
		require.NotEmpty(t, trimIDs)
		require.Less(t, len(trimIDs), 12)
		trimCur, _ := trimObj["next_cursor"].(string)
		require.NotEmpty(t, trimCur, "single-page diff with late drop + freshness trim must emit usable cursor")

		// Page 2 with trimCur (disk untouched) must succeed and return every remaining surviving symbol.
		p2Req := mcplib.CallToolRequest{}
		p2Req.Params.Name = "diff_context"
		p2Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": trimCur}
		p2Res, err := sSrv.handleDiffContext(t.Context(), p2Req)
		require.NoError(t, err)
		require.False(t, p2Res.IsError, "page 2 from single-page late-drop cursor must succeed: %s", resultText(p2Res))
		p2Obj := resultJSON(t, p2Res)
		require.Equal(t, false, p2Obj["truncated"])
		require.Equal(t, float64(0), p2Obj["omitted_files"])
		require.NotContains(t, p2Obj, "next_cursor")
		combined := append(append([]string(nil), trimIDs...), diffPayloadSymbolIDs(t, p2Obj)...)
		require.Len(t, combined, len(wantSurviving))
		require.ElementsMatch(t, wantSurviving, combined)
	})

	// 4. Empty non-truncated final page (all remaining rows on that page failed late hydration)
	// keeps upfront total_symbols and total_files consistent with earlier pages of the walk.
	t.Run("empty_final_page_keeps_upfront_totals", func(t *testing.T) {
		srv, _, _ := buildLargeDiffFixture(t, 200)
		// Corrupt one node in each file whose round-robin occurrences reach Page 2 [50..60)
		// (file1[13..14], file2[13..14], file3[12..14], file4[12..14]) so Page 1 (0..50)
		// succeeds and Page 2 (offset=50) fails late hydration on all 4 files and is empty.
		for _, id := range []string{
			"pkg/file1.go::File1Sym13",
			"pkg/file2.go::File2Sym13",
			"pkg/file3.go::File3Sym12",
			"pkg/file4.go::File4Sym12",
		} {
			corruptNode := srv.graph.GetNode(id)
			require.NotNil(t, corruptNode)
			corruptNode.EndLine = 99999
		}

		p1Req := mcplib.CallToolRequest{}
		p1Req.Params.Name = "diff_context"
		p1Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0}
		p1Res, err := srv.handleDiffContext(t.Context(), p1Req)
		require.NoError(t, err)
		require.False(t, p1Res.IsError, resultText(p1Res))
		p1 := resultJSON(t, p1Res)
		require.Equal(t, float64(60), p1["total_symbols"])
		require.Equal(t, float64(4), p1["total_files"])
		p1Cur, _ := p1["next_cursor"].(string)
		require.NotEmpty(t, p1Cur)

		p2Req := mcplib.CallToolRequest{}
		p2Req.Params.Name = "diff_context"
		p2Req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": p1Cur}
		p2Res, err := srv.handleDiffContext(t.Context(), p2Req)
		require.NoError(t, err)
		require.False(t, p2Res.IsError, resultText(p2Res))
		p2 := resultJSON(t, p2Res)
		require.Empty(t, p2["files"])
		require.Equal(t, false, p2["truncated"])
		require.Equal(t, false, p2["complete"])
		require.Equal(t, float64(0), p2["omitted_files"])
		require.Equal(t, float64(60), p2["total_symbols"], "empty final page must agree with earlier pages' total_symbols")
		require.Equal(t, float64(4), p2["total_files"], "empty final page must agree with earlier pages' total_files")
		require.ElementsMatch(t, []any{"pkg/file1.go", "pkg/file2.go", "pkg/file3.go", "pkg/file4.go"}, p2["unverified_files"])
	})
}

func TestFreshnessBudgetReserveAndShedPendingFilesBeforeResults(t *testing.T) {
	// Part A: get_callers on a seed with 16 distinct in-scope pending caller files.
	s, root := newRelationFixture(t)
	seed := targetID(t, s)
	pendingPaths := make(map[string]indexer.MutationTierState, 16)
	for i := 0; i < 16; i++ {
		rel := fmt.Sprintf("pkg/sub_%02d/very_long_caller_module_path_%02d.go", i, i)
		id := fmt.Sprintf("%s::CallerFn%02d", rel, i)
		s.graph.AddNode(&graph.Node{
			ID: id, Name: fmt.Sprintf("CallerFn%02d", i),
			Kind: graph.KindFunction, FilePath: rel, StartLine: 10, EndLine: 20, Language: "go",
		})
		s.graph.AddEdge(&graph.Edge{
			From: id, To: seed, Kind: graph.EdgeCalls,
			FilePath: rel, Line: 12, Origin: graph.OriginASTResolved, Confidence: 1,
		})
		pendingPaths[filepath.Join(root, filepath.FromSlash(rel))] = indexer.MutationTierState{
			Generation: 1, AckAt: time.Now(),
		}
	}
	s.SetWatcher(&watchedTierFixture{paths: pendingPaths})

	// Check reserveToolFreshnessBudget keeps >= 75% of budget for results and preserves max_tokens source.
	// Pick tightBudget where 2*len(fullFreshnessJSON)+64 > tightBudget (so the old code starved max_bytes to 1),
	// while the 75% result share leaves room for non-empty caller nodes and edges.
	const tightBudget = 2400
	probeReq := mcplib.CallToolRequest{}
	probeReq.Params.Name = "get_callers"
	probeReq.Params.Arguments = map[string]any{"id": seed, "format": "json", "max_bytes": tightBudget}
	reservedCtx, reservedReq := s.reserveToolFreshnessBudget(t.Context(), "get_callers", probeReq)
	innerMaxBytes, ok := numArgInt(reservedReq.GetArguments(), "max_bytes")
	require.True(t, ok)
	require.GreaterOrEqual(t, innerMaxBytes, tightBudget-tightBudget/4, "watcher reserve must keep >= 75% of budget for results")
	tb, ok := reservedCtx.Value(toolFreshnessBudgetKey{}).(toolFreshnessBudget)
	require.True(t, ok)
	require.Equal(t, tightBudget, tb.cap)

	// Full wrapToolHandler call under tight max_bytes sheds freshness.pending_files first while keeping results.
	callReq := mcplib.CallToolRequest{}
	callReq.Params.Name = "get_callers"
	callReq.Params.Arguments = map[string]any{"id": seed, "format": "json", "max_bytes": tightBudget}
	res, err := s.wrapToolHandler(s.handleGetCallers)(t.Context(), callReq)
	require.NoError(t, err)
	require.False(t, res.IsError, resultText(res))
	raw := resultText(res)
	require.LessOrEqual(t, len(raw), tightBudget)
	parsed := resultJSON(t, res)
	freshness, ok := parsed["freshness"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "pending", freshness["graph_freshness"])
	require.Equal(t, "relations", freshness["freshness_scope"])
	require.Equal(t, float64(16), freshness["pending_file_count"])
	require.NotContains(t, freshness, "pending_files", "bulky pending_files must be shed before emptying results")
	nodes, _ := parsed["nodes"].([]any)
	edges, _ := parsed["edges"].([]any)
	require.True(t, len(nodes) > 0 || len(edges) > 0, "results must remain non-empty after shedding pending_files")
	require.NotEmpty(t, edges, "caller edges must remain non-empty after shedding pending_files")

	// Under max_tokens, reserveToolFreshnessBudget preserves _truncated_by_tokens: true.
	tokReq := mcplib.CallToolRequest{}
	tokReq.Params.Name = "get_callers"
	tokReq.Params.Arguments = map[string]any{"id": seed, "format": "json", "max_tokens": 450}
	tokRes, err := s.wrapToolHandler(s.handleGetCallers)(t.Context(), tokReq)
	require.NoError(t, err)
	require.False(t, tokRes.IsError, resultText(tokRes))
	require.LessOrEqual(t, len(resultText(tokRes)), tokensToBytes(450))
	tokParsed := resultJSON(t, tokRes)
	require.Equal(t, true, tokParsed["_truncated_by_tokens"])
	require.Equal(t, float64(450), tokParsed["_max_tokens"])

	// Part B: get_edit_plan with 16 pending files + >16 edit steps, including the
	// max_tokens boundary between fitCap and innerBudget.
	for i := 16; i < 18; i++ {
		rel := fmt.Sprintf("pkg/extra_%02d/extra_caller_%02d.go", i, i)
		id := fmt.Sprintf("%s::ExtraCaller%02d", rel, i)
		s.graph.AddNode(&graph.Node{
			ID: id, Name: fmt.Sprintf("ExtraCaller%02d", i),
			Kind: graph.KindFunction, FilePath: rel, StartLine: 10, EndLine: 20, Language: "go",
		})
		s.graph.AddEdge(&graph.Edge{
			From: id, To: seed, Kind: graph.EdgeCalls,
			FilePath: rel, Line: 12, Origin: graph.OriginASTResolved, Confidence: 1,
		})
	}
	unboundedReq := mcplib.CallToolRequest{}
	unboundedReq.Params.Name = "get_edit_plan"
	unboundedReq.Params.Arguments = map[string]any{"ids": seed, "format": "json", "max_bytes": 0}
	unboundedRes, err := s.handleGetEditPlan(t.Context(), unboundedReq)
	require.NoError(t, err)
	require.False(t, unboundedRes.IsError, resultText(unboundedRes))
	fullLen := len(resultText(unboundedRes))
	fullObj := resultJSON(t, unboundedRes)
	require.Greater(t, len(fullObj["edit_order"].([]any)), 16)
	require.Equal(t, float64(16), fullObj["pending_file_count"])
	require.Contains(t, fullObj, "pending_files")

	// Choose max_tokens so fitCap > fullLen > innerBudget (fullLen sits inside the token decoration reserve window).
	boundaryTokens := bytesToTokens(fullLen + 20)
	for tokensToBytes(boundaryTokens) <= fullLen || tokensToBytes(boundaryTokens)-tokenBudgetDecorationReserve(mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{"max_tokens": boundaryTokens}},
	}) >= fullLen {
		boundaryTokens++
	}
	boundaryReq := mcplib.CallToolRequest{}
	boundaryReq.Params.Name = "get_edit_plan"
	boundaryReq.Params.Arguments = map[string]any{"ids": seed, "format": "json", "max_tokens": boundaryTokens}
	boundaryRes, err := s.handleGetEditPlan(t.Context(), boundaryReq)
	require.NoError(t, err)
	require.False(t, boundaryRes.IsError, resultText(boundaryRes))
	boundaryRaw := resultText(boundaryRes)
	require.LessOrEqual(t, len(boundaryRaw), tokensToBytes(boundaryTokens))
	boundaryObj := resultJSON(t, boundaryRes)
	require.NotContains(t, boundaryObj, "pending_files", "top-level pending_files must shed at innerBudget boundary")
	require.Equal(t, "pending", boundaryObj["graph_freshness"])
	require.Equal(t, "relations", boundaryObj["freshness_scope"])
	require.Equal(t, float64(16), boundaryObj["pending_file_count"])
	require.Len(t, boundaryObj["edit_order"].([]any), len(fullObj["edit_order"].([]any)),
		"shedding top-level pending_files must keep all edit_order steps intact")
}

func TestRoutedWorktreeRiderHonorsByteBudgetWithoutRegression(t *testing.T) {
	// (a) diff_context / review(operation:"diff_context") at realistic 4 KB cap (JSON and TOON).
	diffSrv, _, _ := buildLargeDiffFixture(t, 600)
	diffView := makeRoutedWorktreeView(diffSrv.graph)
	diffCtx := withRequestView(t.Context(), diffView)

	for _, tc := range []struct {
		name   string
		format string
		facade bool
	}{
		{name: "legacy_json", format: "json", facade: false},
		{name: "legacy_toon", format: "toon", facade: false},
		{name: "facade_json", format: "json", facade: true},
	} {
		t.Run("diff_"+tc.name, func(t *testing.T) {
			const capBytes = 4096
			req := mcplib.CallToolRequest{}
			var handler func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error)
			if tc.facade {
				req.Params.Name = "review"
				req.Params.Arguments = map[string]any{
					"operation": "diff_context",
					"scope":     "compare",
					"base_ref":  "base-ref",
					"output":    map[string]any{"format": tc.format, "max_bytes": capBytes},
				}
				handler = func(ctx context.Context, r mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
					return diffSrv.handleFacade(ctx, "review", r)
				}
			} else {
				req.Params.Name = "diff_context"
				req.Params.Arguments = map[string]any{
					"scope":     "compare",
					"base_ref":  "base-ref",
					"format":    tc.format,
					"max_bytes": capBytes,
				}
				handler = diffSrv.handleDiffContext
			}
			res, err := diffSrv.wrapToolHandler(handler)(diffCtx, req)
			require.NoError(t, err)
			require.False(t, res.IsError, resultText(res))
			text := resultText(res)
			require.LessOrEqual(t, len(text), capBytes)
			if tc.format == "json" {
				parsed := resultJSON(t, res)
				require.NotEmpty(t, diffPayloadSymbolIDs(t, parsed))
				fresh, ok := parsed["freshness"].(map[string]any)
				require.True(t, ok)
				require.Contains(t, fresh, "layer_files")
				require.Contains(t, fresh, "layer_note")
			} else {
				decoded, err := toon.Decode([]byte(text), toon.WithStrictMode(true))
				require.NoError(t, err)
				require.NotEmpty(t, diffPayloadSymbolIDs(t, decoded.(map[string]any)))
			}
		})
	}

	// (b) Routed v:2 search_symbols exhaustive walk:
	// - projected fields:"id,name" under tight cap (no "budget cannot fit a row", truncated == (next_cursor != ""))
	// - unprojected near-cap final page with BOTH stale and missing files (symbolPageIdentity stability +
	//   Stage 2 omits hints while preserving stale/missing flags + pending_file_count, final <= cap)
	// - facade search terminal-page call with options:{max_bytes: 0} + stale files
	t.Run("search_v2_routed_projected_and_stale_final", func(t *testing.T) {
		root := t.TempDir()
		staleFile := filepath.Join(root, "stale.go")
		missingFile := filepath.Join(root, "missing.go")
		require.NoError(t, os.WriteFile(staleFile, []byte("package pkg\nfunc StaleSym() {}\n"), 0o644))
		require.NoError(t, os.WriteFile(missingFile, []byte("package pkg\nfunc MissingSym() {}\n"), 0o644))

		g := graph.New()
		idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
		_, err := idx.Index(root)
		require.NoError(t, err)

		backend := newOrderedBackend()
		wantIDs := make([]string, 0, 12)
		for i := 0; i < 12; i++ {
			file := "stale.go"
			if i >= 10 {
				file = "missing.go"
			}
			id := fmt.Sprintf("%s::AlphaItem%02d", file, i)
			g.AddNode(&graph.Node{
				ID: id, Name: fmt.Sprintf("AlphaItem%02d", i), Kind: graph.KindFunction,
				FilePath: file, Language: "go", StartLine: i + 1, EndLine: i + 2,
			})
			backend.put("alpha", id)
			wantIDs = append(wantIDs, id)
		}
		eng := query.NewEngine(g)
		eng.SetSearch(backend)
		eng.SetRerank(nil)
		srv := NewServer(eng, g, idx, nil, zap.NewNop(), nil)

		// 1. Projected fields:"id,name" exhaustive walk under tight cap.
		// Build a fresh routed request view per call (matching real MCP requests) and size projCap
		// for rider + ~2-3 projected rows, smaller than a full 6-row page.
		probeCtx := WithSessionID(withRequestView(t.Context(), makeRoutedWorktreeView(srv.graph)), "routed-v2-session")
		riderReserve := routedViewJSONReserve(probeCtx, false)
		projCap := riderReserve + 620
		var seen []string
		seenSet := map[string]bool{}
		cursor := ""
		sawBudgetShortenedNominalFinal := false
		for page := 0; page < 15; page++ {
			callCtx := WithSessionID(withRequestView(t.Context(), makeRoutedWorktreeView(srv.graph)), "routed-v2-session")
			req := mcplib.CallToolRequest{}
			req.Params.Name = "search_symbols"
			args := map[string]any{
				"query":        "alpha",
				"fields":       "id,name",
				"limit":        6,
				"max_per_file": 20,
				"max_bytes":    projCap,
			}
			if cursor != "" {
				args["cursor"] = cursor
			}
			req.Params.Arguments = args
			res, err := srv.wrapToolHandler(srv.handleSearchSymbols)(callCtx, req)
			require.NoError(t, err)
			require.False(t, res.IsError, "page %d failed: %s", page, resultText(res))
			text := resultText(res)
			require.LessOrEqual(t, len(text), projCap)
			obj := resultJSON(t, res)
			next, _ := obj["next_cursor"].(string)
			require.Equal(t, next != "", obj["truncated"], "truncated must match next_cursor presence")
			rows := obj["results"].([]any)
			require.NotEmpty(t, rows)
			if len(seen)+len(rows) < len(wantIDs) && len(rows) < 6 && next != "" {
				sawBudgetShortenedNominalFinal = true
			}
			for _, raw := range rows {
				id := raw.(map[string]any)["id"].(string)
				require.False(t, seenSet[id], "duplicate ID %s", id)
				seenSet[id] = true
				seen = append(seen, id)
			}
			if next == "" {
				break
			}
			cursor = next
		}
		require.True(t, sawBudgetShortenedNominalFinal, "expected at least one budget-shortened page")
		require.ElementsMatch(t, wantIDs, seen)

		// 2. Introduce BOTH disk drift (stale.go modified with future mtime) AND deletion (missing.go removed)
		// on a 4-symbol sequence (limit=2) so final page 2 contains BOTH a stale.go row and a missing.go row!
		require.NoError(t, os.WriteFile(staleFile, []byte("package pkg\nfunc StaleSym() { println(1) }\n"), 0o644))
		future := time.Now().Add(5 * time.Second)
		require.NoError(t, os.Chtimes(staleFile, future, future))
		require.NoError(t, os.Remove(missingFile))
		require.Equal(t, indexer.FileStale, idx.TrackedFileState("stale.go"))
		require.Equal(t, indexer.FileMissing, idx.TrackedFileState("missing.go"))

		driftBackend := newOrderedBackend()
		driftIDs := []struct {
			file, name string
		}{
			{"stale.go", "DriftItem00"},
			{"stale.go", "DriftItem01"},
			{"stale.go", "DriftItem02"},
			{"missing.go", "DriftItem03"},
		}
		for i, d := range driftIDs {
			id := fmt.Sprintf("%s::%s", d.file, d.name)
			g.AddNode(&graph.Node{
				ID: id, Name: d.name, Kind: graph.KindFunction,
				FilePath: d.file, Language: "go", StartLine: 60 + i, EndLine: 61 + i,
			})
			driftBackend.put("drift", id)
		}
		eng.SetSearch(driftBackend)

		ctxFinal := func() context.Context {
			return WithSessionID(withRequestView(t.Context(), makeRoutedWorktreeView(srv.graph)), "routed-v2-stale-final")
		}
		// Measure page 2 (2 rows: 1 stale.go + 1 missing.go) with generous cap to pick exact Stage 2 boundary.
		p1Req := mcplib.CallToolRequest{}
		p1Req.Params.Name = "search_symbols"
		p1Req.Params.Arguments = map[string]any{"query": "drift", "limit": 2, "max_per_file": 20, "max_bytes": 16000}
		p1Res, err := srv.wrapToolHandler(srv.handleSearchSymbols)(ctxFinal(), p1Req)
		require.NoError(t, err)
		require.False(t, p1Res.IsError, resultText(p1Res))
		p1Cursor, _ := resultJSON(t, p1Res)["next_cursor"].(string)
		require.NotEmpty(t, p1Cursor)
		_, isV2 := parseSymbolCursor(p1Cursor)
		require.True(t, isV2)

		p2ProbeReq := mcplib.CallToolRequest{}
		p2ProbeReq.Params.Name = "search_symbols"
		p2ProbeReq.Params.Arguments = map[string]any{"query": "drift", "limit": 2, "max_per_file": 20, "max_bytes": 16000, "cursor": p1Cursor}
		p2ProbeRes, err := srv.wrapToolHandler(srv.handleSearchSymbols)(ctxFinal(), p2ProbeReq)
		require.NoError(t, err)
		require.False(t, p2ProbeRes.IsError, resultText(p2ProbeRes))
		fullFinalLen := len(resultText(p2ProbeRes))
		fullFinalObj := resultJSON(t, p2ProbeRes)
		require.NotContains(t, fullFinalObj, "next_cursor", "page 2 must be the final page")
		require.Len(t, fullFinalObj["results"].([]any), 2)

		// Now run a fresh sequence with max_bytes tightly below fullFinalLen
		// (leaving room for both rows + worktree rider + 104B base_changed headroom in
		// respondJSONOrTOON on both pages, while page 2 overflows once late stale_files/missing_files + hints
		// land — forcing Stage 2 drift compaction while preserving both committed rows and CLI drift flags).
		tightFinalCap := fullFinalLen - 50
		ctxStage2 := func() context.Context {
			return WithSessionID(withRequestView(t.Context(), makeRoutedWorktreeView(srv.graph)), "routed-v2-stage2")
		}
		p1Stage2Req := mcplib.CallToolRequest{}
		p1Stage2Req.Params.Name = "search_symbols"
		p1Stage2Req.Params.Arguments = map[string]any{"query": "drift", "limit": 2, "max_per_file": 20, "max_bytes": tightFinalCap}
		p1Stage2Res, err := srv.wrapToolHandler(srv.handleSearchSymbols)(ctxStage2(), p1Stage2Req)
		require.NoError(t, err)
		require.False(t, p1Stage2Res.IsError, resultText(p1Stage2Res))
		cur := resultJSON(t, p1Stage2Res)["next_cursor"].(string)
		require.NotEmpty(t, cur)

		p2Stage2Req := mcplib.CallToolRequest{}
		p2Stage2Req.Params.Name = "search_symbols"
		p2Stage2Req.Params.Arguments = map[string]any{"query": "drift", "limit": 2, "max_per_file": 20, "max_bytes": tightFinalCap, "cursor": cur}
		p2Stage2Res, err := srv.wrapToolHandler(srv.handleSearchSymbols)(ctxStage2(), p2Stage2Req)
		require.NoError(t, err)
		require.False(t, p2Stage2Res.IsError, resultText(p2Stage2Res))
		finalRaw := resultText(p2Stage2Res)
		require.LessOrEqual(t, len(finalRaw), tightFinalCap)
		finalObj := resultJSON(t, p2Stage2Res)
		require.NotContains(t, finalObj, "next_cursor", "page 2 must remain the final page")
		require.Len(t, finalObj["results"].([]any), 2, "both committed final-page rows must survive")
		fresh, ok := finalObj["freshness"].(map[string]any)
		require.True(t, ok)
		require.NotContains(t, fresh, "stale_hint", "Stage 2 must omit bulky stale_hint prose")
		require.NotContains(t, fresh, "missing_hint", "Stage 2 must omit bulky missing_hint prose")
		require.Equal(t, true, fresh["stale"], "Stage 2 must preserve CLI-recognized stale flag")
		require.Equal(t, true, fresh["missing"], "Stage 2 must preserve CLI-recognized missing flag")
		require.Equal(t, float64(2), fresh["pending_file_count"])

		// 3. Facade search terminal-page call with options: {max_bytes: 0} + stale files
		// verifies pre-view facade normalization preserves opt-out and committed rows.
		const facadeSession = "routed-v2-facade-optout"
		srv.NoteSessionToolPolicy(facadeSession, FacadeSurfaceVersion, "hide")
		ctxFacade := func() context.Context {
			return WithSessionID(withRequestView(t.Context(), makeRoutedWorktreeView(srv.graph)), facadeSession)
		}
		facadeHandler := func(ctx context.Context, r mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			return srv.handleFacade(ctx, "search", r)
		}
		facP1 := mcplib.CallToolRequest{}
		facP1.Params.Name = "search"
		facP1.Params.Arguments = map[string]any{
			"operation": "symbols",
			"query":     "drift",
			"options":   map[string]any{"limit": 2, "max_per_file": 20, "max_bytes": 0},
		}
		facP1Res, err := srv.wrapToolHandler(facadeHandler)(ctxFacade(), facP1)
		require.NoError(t, err)
		require.False(t, facP1Res.IsError, resultText(facP1Res))
		facCursor := resultJSON(t, facP1Res)["next_cursor"].(string)
		require.NotEmpty(t, facCursor)

		facP2 := mcplib.CallToolRequest{}
		facP2.Params.Name = "search"
		facP2.Params.Arguments = map[string]any{
			"operation": "symbols",
			"query":     "drift",
			"options":   map[string]any{"limit": 2, "max_per_file": 20, "max_bytes": 0, "cursor": facCursor},
		}
		facP2Res, err := srv.wrapToolHandler(facadeHandler)(ctxFacade(), facP2)
		require.NoError(t, err)
		require.False(t, facP2Res.IsError, resultText(facP2Res))
		facP2Obj := resultJSON(t, facP2Res)
		require.Len(t, facP2Obj["results"].([]any), 2, "options:{max_bytes:0} must preserve all committed final-page rows")
		require.NotContains(t, facP2Obj, "next_cursor")
	})

	// (c) Routed max_tokens call verifies _truncated_by_tokens: true and byte cap.
	t.Run("routed_max_tokens", func(t *testing.T) {
		const maxTok = 1100
		req := mcplib.CallToolRequest{}
		req.Params.Name = "diff_context"
		req.Params.Arguments = map[string]any{
			"scope":      "compare",
			"base_ref":   "base-ref",
			"format":     "json",
			"max_tokens": maxTok,
		}
		res, err := diffSrv.wrapToolHandler(diffSrv.handleDiffContext)(diffCtx, req)
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(res))
		text := resultText(res)
		require.LessOrEqual(t, len(text), tokensToBytes(maxTok))
		obj := resultJSON(t, res)
		require.Equal(t, true, obj["_truncated_by_tokens"])
		require.Equal(t, float64(maxTok), obj["_max_tokens"])
	})

	// (c2) Mid-request base_changed expansion and late freshness trimming on diff_context
	// must never replace results with a hard "freshness exceeds max_bytes" error.
	t.Run("base_changed_and_late_diff_freshness_trim", func(t *testing.T) {
		// Simulate base_changed flipping mid-request after diff_context computes
		// routedViewJSONReserve (+104 B) and before attachViewRider serializes the rider.
		const tightCap = 4096
		bcView := makeRoutedWorktreeView(diffSrv.graph)
		bcCtx := withRequestView(t.Context(), bcView)
		bcReq := mcplib.CallToolRequest{}
		bcReq.Params.Name = "diff_context"
		bcReq.Params.Arguments = map[string]any{
			"scope":     "compare",
			"base_ref":  "base-ref",
			"format":    "json",
			"max_bytes": tightCap,
		}
		midFlipHandler := func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			res, err := diffSrv.handleDiffContext(ctx, req)
			if err == nil {
				bcView.mu.Lock()
				bcView.baseChanged = true
				bcView.mu.Unlock()
				_ = bcView.rider.MarkFallback(bcView.rider.ActualView, baseChangedFallbackReason)
			}
			return res, err
		}
		bcRes, err := diffSrv.wrapToolHandler(midFlipHandler)(bcCtx, bcReq)
		require.NoError(t, err)
		require.False(t, bcRes.IsError, "base_changed expansion must not error: %s", resultText(bcRes))
		require.LessOrEqual(t, len(resultText(bcRes)), tightCap)
		bcObj := resultJSON(t, bcRes)
		require.NotEmpty(t, bcObj["files"])
		bcFresh := bcObj["freshness"].(map[string]any)
		require.Equal(t, true, bcFresh["base_changed"])
		require.Equal(t, "base_changed", bcFresh["fallback_reason"])

		// Late freshness overflow on diff_context trims trailing symbols with adjusted next_cursor
		// instead of returning "freshness exceeds max_bytes".
		lateSig := diffCursorModeRisk + "aabbccdd11223344"
		latePayload := map[string]any{
			"files": []map[string]any{
				{
					"file_path": "pkg/f0.go",
					"risk":      "LOW",
					"symbols": []map[string]any{
						{"id": "pkg/f0.go::S0", "name": "S0", "kind": "function", "start_line": 1, "source": strings.Repeat("x", 300)},
						{"id": "pkg/f0.go::S1", "name": "S1", "kind": "function", "start_line": 10, "source": strings.Repeat("y", 300)},
						{"id": "pkg/f0.go::S2", "name": "S2", "kind": "function", "start_line": 20, "source": strings.Repeat("z", 300)},
					},
				},
			},
			"total_symbols": 10,
			"total_files":   2,
			"truncated":     true,
			"complete":      true,
			"next_cursor":   encodeResumeCursor(3, lateSig),
			"freshness": map[string]any{
				"requested_view": "worktree:wt-1",
				"actual_view":    "worktree:wt-1",
				"exact":          true,
			},
		}
		lateRaw, err := json.Marshal(latePayload)
		require.NoError(t, err)
		// Cap below stripped 3-symbol payload so fitDiffContextFreshnessJSON must trim trailing symbols.
		const lateCap = 460
		require.Greater(t, len(lateRaw), lateCap)
		lateReq := mcplib.CallToolRequest{}
		lateReq.Params.Name = "diff_context"
		lateReq.Params.Arguments = map[string]any{"max_bytes": lateCap}
		lateCtx := withDiffContextTrimHint(t.Context())
		*diffContextTrimHintFromContext(lateCtx) = diffContextTrimHint{
			populated:    true,
			orderSig:     lateSig,
			totalSymbols: 10,
			orderedSyms: []diffWindowSymLoc{
				{groupPos: 0, upfrontOffset: 0},
				{groupPos: 0, upfrontOffset: 1},
				{groupPos: 0, upfrontOffset: 2},
			},
			nextOffset: func(keep int) int { return keep },
		}
		lateRes := fitToolFreshnessBudget(lateCtx, lateReq, mcplib.NewToolResultText(string(lateRaw)))
		require.False(t, lateRes.IsError, "diff_context must trim instead of failing: %s", resultText(lateRes))
		require.LessOrEqual(t, len(resultText(lateRes)), lateCap)
		lateObj := resultJSON(t, lateRes)
		require.Equal(t, true, lateObj["truncated"])
		require.Equal(t, true, lateObj["source_omitted"])
		keptSyms := lateObj["files"].([]any)[0].(map[string]any)["symbols"].([]any)
		require.NotEmpty(t, keptSyms)
		require.Less(t, len(keptSyms), 3)
		nextOff, nextSig := decodeTaggedCursor(lateObj["next_cursor"].(string))
		require.Equal(t, len(keptSyms), nextOff)
		require.Equal(t, lateSig, nextSig)

		// Single-page late split computes the shared fingerprint in "r2:" mode when complete==true
		// (preserving risk order) and in "p2:" mode when complete==false (switching to path order).
		for _, tc := range []struct {
			name       string
			complete   bool
			wantMode   string
			wantFirst  string
			wantGroups []diffFingerprintGroup
		}{
			{
				name:      "complete_keeps_risk_order",
				complete:  true,
				wantMode:  diffCursorModeRisk,
				wantFirst: "pkg/z_hot.go",
				wantGroups: []diffFingerprintGroup{
					{filePath: "pkg/z_hot.go", ids: []string{"pkg/z_hot.go::Hot"}},
					{filePath: "pkg/a_cold.go", ids: []string{"pkg/a_cold.go::Cold1", "pkg/a_cold.go::Cold2"}},
				},
			},
			{
				name:      "incomplete_switches_to_path_order",
				complete:  false,
				wantMode:  diffCursorModePath,
				wantFirst: "pkg/a_cold.go",
				wantGroups: []diffFingerprintGroup{
					{filePath: "pkg/a_cold.go", ids: []string{"pkg/a_cold.go::Cold1", "pkg/a_cold.go::Cold2"}},
					{filePath: "pkg/z_hot.go", ids: []string{"pkg/z_hot.go::Hot"}},
				},
			},
		} {
			singlePayload := map[string]any{
				"files": []map[string]any{
					{
						"file_path": "pkg/z_hot.go",
						"risk":      "HIGH",
						"symbols":   []map[string]any{{"id": "pkg/z_hot.go::Hot", "name": "Hot", "kind": "function", "start_line": 1, "source": strings.Repeat("h", 200)}},
					},
					{
						"file_path": "pkg/a_cold.go",
						"risk":      "LOW",
						"symbols": []map[string]any{
							{"id": "pkg/a_cold.go::Cold1", "name": "Cold1", "kind": "function", "start_line": 1, "source": strings.Repeat("c", 200)},
							{"id": "pkg/a_cold.go::Cold2", "name": "Cold2", "kind": "function", "start_line": 10, "source": strings.Repeat("c", 200)},
						},
					},
				},
				"total_symbols": 3,
				"total_files":   2,
				"truncated":     false,
				"complete":      tc.complete,
				"freshness": map[string]any{
					"requested_view": "worktree:wt-1",
					"actual_view":    "worktree:wt-1",
					"exact":          true,
				},
			}
			sRaw, err := json.Marshal(singlePayload)
			require.NoError(t, err)
			sReq := mcplib.CallToolRequest{}
			sReq.Params.Name = "diff_context"
			sReq.Params.Arguments = map[string]any{"max_bytes": 460}
			sRes := fitToolFreshnessBudget(t.Context(), sReq, mcplib.NewToolResultText(string(sRaw)))
			require.False(t, sRes.IsError, "%s: %s", tc.name, resultText(sRes))
			sObj := resultJSON(t, sRes)
			require.Equal(t, tc.wantFirst, sObj["files"].([]any)[0].(map[string]any)["file_path"], tc.name)
			_, gotSig := decodeTaggedCursor(sObj["next_cursor"].(string))
			require.Equal(t, diffGroupsFingerprint(tc.wantMode, tc.wantGroups), gotSig, tc.name)
			if !tc.complete {
				ctx := withDiffContextTrimHint(t.Context())
				hint := diffContextTrimHintFromContext(ctx)
				hint.populated = true
				hint.orderSig = gotSig
				hint.totalSymbols = 3
				hint.resortsToPathOnSplit = true
				hint.orderedSyms = []diffWindowSymLoc{{0, 0}, {1, 1}, {1, 2}}
				hint.pathOrderedSyms = []diffWindowSymLoc{{0, 0}, {1, 1}, {0, 2}}
				hint.nextOffset = func(keep int) int { return keep }
				hint.pathNextOffset = hint.nextOffset
				hint.omittedFiles = func(keep int) int { return max(0, 2-keep) }
				singlePayload["omitted_files"] = 0
				raw, err := json.Marshal(singlePayload)
				require.NoError(t, err)
				trim := func() *mcplib.CallToolResult {
					return fitToolFreshnessBudget(ctx, sReq, mcplib.NewToolResultText(string(raw)))
				}
				require.True(t, trim().IsError, "a path split must never reuse the risk-order omitted count")
				hint.pathOmittedFiles = hint.omittedFiles
				require.False(t, trim().IsError)
			}
		}
	})

	// (d) Near-cap routed read_file with list metadata (omissions + dependents):
	// verifies neither scalar content nor list metadata is dropped.
	t.Run("routed_read_file_untouched", func(t *testing.T) {
		srv, root := setupTestServer(t)
		var lines strings.Builder
		lines.WriteString("package main\n\n")
		for i := 0; i < 40; i++ {
			fmt.Fprintf(&lines, "func Line%02d() int { return %d }\n", i, i)
		}
		require.NoError(t, os.WriteFile(filepath.Join(root, "target.go"), []byte(lines.String()), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "dep.go"), []byte("package main\nfunc UseTarget() int { return Line00() }\n"), 0o644))
		_, err := srv.indexer.Index(root)
		require.NoError(t, err)

		// Measure unrouted read_file response with omissions (windowed) + dependents.
		baseReq := mcplib.CallToolRequest{}
		baseReq.Params.Name = "read_file"
		baseReq.Params.Arguments = map[string]any{
			"path": "target.go", "offset": 1, "limit": 10, "format": "json", "max_bytes": 0,
		}
		baseRes, err := srv.handleReadFile(t.Context(), baseReq)
		require.NoError(t, err)
		require.False(t, baseRes.IsError, resultText(baseRes))
		baseObj := resultJSON(t, baseRes)
		baseLen := len(resultText(baseRes))
		require.NotEmpty(t, baseObj["content"])
		require.NotEmpty(t, baseObj["omissions"], "fixture must emit windowed omission list metadata")

		// Now call through wrapToolHandler on a routed worktree view with max_bytes = baseLen + 50
		// (smaller than baseLen + worktree rider!). Because read_file is NOT a routed paginated tool,
		// respondJSONOrTOON must NOT shrink its cap by the worktree rider, preserving content and omissions.
		wtCtx := withRequestView(t.Context(), makeRoutedWorktreeView(srv.graph))
		routedReq := mcplib.CallToolRequest{}
		routedReq.Params.Name = "read_file"
		routedReq.Params.Arguments = map[string]any{
			"path": "target.go", "offset": 1, "limit": 10, "format": "json", "max_bytes": baseLen + 50,
		}
		routedRes, err := srv.wrapToolHandler(srv.handleReadFile)(wtCtx, routedReq)
		require.NoError(t, err)
		require.False(t, routedRes.IsError, resultText(routedRes))
		routedObj := resultJSON(t, routedRes)
		require.Equal(t, baseObj["content"], routedObj["content"])
		require.Equal(t, baseObj["omissions"], routedObj["omissions"])
		if deps, ok := baseObj["dependents"]; ok {
			require.Equal(t, deps, routedObj["dependents"])
		}
	})
}

func TestOffsetPaginationExhaustiveWalkUnderBudget(t *testing.T) {
	// 1. handleWinnowSymbols: mixed param/function kinds, fields:"id,name", doc meta-strip boundary,
	// and unprojected TOON with nested contributions maps.
	t.Run("winnow_symbols", func(t *testing.T) {
		g := graph.New()
		for i := 0; i < 10; i++ {
			kind := graph.KindFunction
			if i%2 == 1 {
				kind = graph.KindParam
			}
			file := fmt.Sprintf("pkg/mod%02d.go", i)
			id := fmt.Sprintf("%s::Sym%02d", file, i)
			g.AddNode(&graph.Node{
				ID: id, Name: fmt.Sprintf("Sym%02d", i), Kind: kind,
				FilePath: file, Language: "go", StartLine: i + 1, EndLine: i + 5,
				Meta: map[string]any{"doc": strings.Repeat("documentation text ", 6)},
			})
			if i > 0 {
				g.AddEdge(&graph.Edge{
					From: fmt.Sprintf("pkg/mod%02d.go::Sym%02d", i-1, i-1),
					To:   id, Kind: graph.EdgeCalls,
				})
			}
		}
		srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)

		refReq := mcplib.CallToolRequest{}
		refReq.Params.Name = "winnow_symbols"
		refReq.Params.Arguments = map[string]any{"kind": "function,param", "limit": 50, "max_bytes": 0}
		refRes, err := srv.handleWinnowSymbols(t.Context(), refReq)
		require.NoError(t, err)
		refRows := resultJSON(t, refRes)["results"].([]any)
		require.Len(t, refRows, 10)
		wantIDs := make([]string, len(refRows))
		for i, r := range refRows {
			wantIDs[i] = r.(map[string]any)["id"].(string)
		}

		// (a) Mixed param/function JSON walk under tight cap: zero interior param drops!
		walkWinnow := func(extraArgs map[string]any, asTOON bool, capBytes int) []string {
			t.Helper()
			var got []string
			cursor := ""
			for page := 0; page < 20; page++ {
				args := map[string]any{"kind": "function,param", "limit": 10, "max_bytes": capBytes}
				for k, v := range extraArgs {
					args[k] = v
				}
				if cursor != "" {
					args["cursor"] = cursor
				}
				req := mcplib.CallToolRequest{}
				req.Params.Name = "winnow_symbols"
				req.Params.Arguments = args
				res, err := srv.handleWinnowSymbols(t.Context(), req)
				require.NoError(t, err)
				require.False(t, res.IsError, resultText(res))
				text := resultText(res)
				require.LessOrEqual(t, len(text), capBytes, "page %d exceeded cap %d (len=%d)", page, capBytes, len(text))
				var obj map[string]any
				if asTOON {
					decoded, err := toon.Decode([]byte(text), toon.WithStrictMode(true))
					require.NoError(t, err)
					obj = decoded.(map[string]any)
				} else {
					require.NoError(t, json.Unmarshal([]byte(text), &obj))
				}
				rows := obj["results"].([]any)
				require.NotEmpty(t, rows)
				for _, r := range rows {
					got = append(got, r.(map[string]any)["id"].(string))
				}
				next, _ := obj["next_cursor"].(string)
				if next == "" {
					break
				}
				cursor = next
			}
			return got
		}

		require.Equal(t, wantIDs, walkWinnow(map[string]any{"format": "json"}, false, 1200),
			"JSON walk with mixed param/function kinds must match reference 1-to-1")
		require.Equal(t, wantIDs, walkWinnow(map[string]any{"format": "json", "fields": "id,name"}, false, 400),
			"projected fields:id,name walk must match reference 1-to-1")
		require.Equal(t, wantIDs, walkWinnow(map[string]any{"format": "toon"}, true, 1200),
			"unprojected TOON walk with nested contributions maps must honor max_bytes and match reference 1-to-1")

		// (b) doc meta-strip boundary: cap smaller than full JSON with doc, larger than stripped JSON without doc.
		fullJSONLen := len(resultText(refRes))
		strippedCap := fullJSONLen - 400
		metaReq := mcplib.CallToolRequest{}
		metaReq.Params.Name = "winnow_symbols"
		metaReq.Params.Arguments = map[string]any{"kind": "function,param", "limit": 10, "format": "json", "max_bytes": strippedCap}
		metaRes, err := srv.handleWinnowSymbols(t.Context(), metaReq)
		require.NoError(t, err)
		require.LessOrEqual(t, len(resultText(metaRes)), strippedCap)
		metaObj := resultJSON(t, metaRes)
		require.Equal(t, true, metaObj[budgetTruncatedKey])
		require.NotEmpty(t, metaObj["_meta_stripped"])
		require.Len(t, metaObj["results"].([]any), 10, "meta-strip alone must keep all 10 rows without dropping rows")
	})

	// 2. handlePrefetchContext: equal-confidence ties, tabular TOON fitting without JSON-induced truncation,
	// tight TOON/JSON exhaustive walk, and oversized include_source fallback.
	t.Run("prefetch_context", func(t *testing.T) {
		root := t.TempDir()
		g := graph.New()
		seedID := "pkg/seed.go::Seed"
		require.NoError(t, os.MkdirAll(filepath.Join(root, "pkg"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "pkg/seed.go"), []byte("package pkg\nfunc Seed() {}\n"), 0o644))

		for i := 0; i < 8; i++ {
			rel := fmt.Sprintf("pkg/cand%02d.go", i)
			body := fmt.Sprintf("package pkg\nfunc Cand%02d() string {\n\treturn %q\n}\n", i, strings.Repeat("S", 1200))
			require.NoError(t, os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(body), 0o644))
		}
		idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
		_, err := idx.Index(root)
		require.NoError(t, err)
		// Add identical 1-hop edges from Seed so every candidate shares the same confidence score (equal-confidence ties).
		for i := 0; i < 8; i++ {
			id := fmt.Sprintf("pkg/cand%02d.go::Cand%02d", i, i)
			g.AddEdge(&graph.Edge{From: seedID, To: id, Kind: graph.EdgeCalls})
		}
		srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)

		refReq := mcplib.CallToolRequest{}
		refReq.Params.Name = "prefetch_context"
		refReq.Params.Arguments = map[string]any{"recent_symbols": seedID, "limit": 20, "format": "json", "max_bytes": 0}
		refRes, err := srv.handlePrefetchContext(t.Context(), refReq)
		require.NoError(t, err)
		refJSONLen := len(resultText(refRes))
		refCands := resultJSON(t, refRes)["candidates"].([]any)
		require.Len(t, refCands, 8)
		wantIDs := make([]string, len(refCands))
		for i, c := range refCands {
			wantIDs[i] = c.(map[string]any)["id"].(string)
		}
		// Repeated calls must produce identical deterministic tie order.
		refRes2, err := srv.handlePrefetchContext(t.Context(), refReq)
		require.NoError(t, err)
		got2 := make([]string, 0, 8)
		for _, c := range resultJSON(t, refRes2)["candidates"].([]any) {
			got2 = append(got2, c.(map[string]any)["id"].(string))
		}
		require.Equal(t, wantIDs, got2, "equal-confidence candidates must sort deterministically")

		// Tabular TOON fits untrimmed when JSON > cap >= TOON!
		toonRefReq := mcplib.CallToolRequest{}
		toonRefReq.Params.Name = "prefetch_context"
		toonRefReq.Params.Arguments = map[string]any{"recent_symbols": seedID, "limit": 20, "format": "toon", "max_bytes": 0}
		toonRefRes, err := srv.handlePrefetchContext(t.Context(), toonRefReq)
		require.NoError(t, err)
		toonRefLen := len(resultText(toonRefRes))
		require.Less(t, toonRefLen, refJSONLen, "tabular TOON should be smaller than JSON")
		midCap := toonRefLen + (refJSONLen-toonRefLen)/2
		toonFitReq := mcplib.CallToolRequest{}
		toonFitReq.Params.Name = "prefetch_context"
		toonFitReq.Params.Arguments = map[string]any{"recent_symbols": seedID, "limit": 20, "format": "toon", "max_bytes": midCap}
		toonFitRes, err := srv.handlePrefetchContext(t.Context(), toonFitReq)
		require.NoError(t, err)
		toonFitText := resultText(toonFitRes)
		require.LessOrEqual(t, len(toonFitText), midCap)
		decoded, err := toon.Decode([]byte(toonFitText), toon.WithStrictMode(true))
		require.NoError(t, err)
		toonFitObj := decoded.(map[string]any)
		require.Len(t, toonFitObj["candidates"].([]any), 8, "fitting tabular TOON must not be truncated due to JSON size")
		require.NotContains(t, toonFitObj, budgetTruncatedKey)

		// Exhaustive JSON and TOON walks under tight max_bytes match reference 1-to-1.
		for _, format := range []string{"json", "toon"} {
			var got []string
			cursor := ""
			const tightCap = 520
			for page := 0; page < 20; page++ {
				args := map[string]any{"recent_symbols": seedID, "limit": 8, "format": format, "max_bytes": tightCap}
				if cursor != "" {
					args["cursor"] = cursor
				}
				req := mcplib.CallToolRequest{}
				req.Params.Name = "prefetch_context"
				req.Params.Arguments = args
				res, err := srv.handlePrefetchContext(t.Context(), req)
				require.NoError(t, err)
				text := resultText(res)
				require.LessOrEqual(t, len(text), tightCap)
				var obj map[string]any
				if format == "toon" {
					dec, err := toon.Decode([]byte(text), toon.WithStrictMode(true))
					require.NoError(t, err)
					obj = dec.(map[string]any)
				} else {
					require.NoError(t, json.Unmarshal([]byte(text), &obj))
				}
				cands := obj["candidates"].([]any)
				require.NotEmpty(t, cands)
				for _, c := range cands {
					got = append(got, c.(map[string]any)["id"].(string))
				}
				next, _ := obj["next_cursor"].(string)
				if next == "" {
					break
				}
				cursor = next
			}
			require.Equal(t, wantIDs, got, "prefetch_context %s walk must match reference 1-to-1", format)
		}

		// Oversized leading include_source: true body:
		// (i) when cap is below row 0's source body (~1250 bytes), source is omitted before zero-row floor
		//     while returning candidates + advancing next_cursor.
		omitReq := mcplib.CallToolRequest{}
		omitReq.Params.Name = "prefetch_context"
		omitReq.Params.Arguments = map[string]any{
			"recent_symbols": seedID, "limit": 8, "include_source": true, "format": "json", "max_bytes": 650,
		}
		omitRes, err := srv.handlePrefetchContext(t.Context(), omitReq)
		require.NoError(t, err)
		require.LessOrEqual(t, len(resultText(omitRes)), 650)
		omitObj := resultJSON(t, omitRes)
		require.Equal(t, true, omitObj["source_omitted"])
		require.NotEmpty(t, omitObj["candidates"].([]any))
		require.NotEmpty(t, omitObj["next_cursor"])
		for _, c := range omitObj["candidates"].([]any) {
			require.NotContains(t, c.(map[string]any), "source")
		}

		// (ii) when cap allows at least 1 candidate WITH source, source is preserved.
		keepReq := mcplib.CallToolRequest{}
		keepReq.Params.Name = "prefetch_context"
		keepReq.Params.Arguments = map[string]any{
			"recent_symbols": seedID, "limit": 8, "include_source": true, "format": "json", "max_bytes": 2200,
		}
		keepRes, err := srv.handlePrefetchContext(t.Context(), keepReq)
		require.NoError(t, err)
		require.LessOrEqual(t, len(resultText(keepRes)), 2200)
		keepObj := resultJSON(t, keepRes)
		require.NotContains(t, keepObj, "source_omitted")
		keepCands := keepObj["candidates"].([]any)
		require.NotEmpty(t, keepCands)
		require.NotEmpty(t, keepCands[0].(map[string]any)["source"])
	})

	// 3. handleSourceSearchSymbols: late-disk-drift offset page trimmed in fitToolFreshnessBudget
	// with max_tokens, tight one-row late-drift Step 1b compaction boundary, and pending-to-ready
	// publication transition refusing "source"-tagged cursor.
	t.Run("source_search_symbols_drift_and_origin_guard", func(t *testing.T) {
		stack := newViewStack(t)
		for i := 0; i < 6; i++ {
			file := filepath.Join(stack.worktreeRoot, fmt.Sprintf("src_%02d.go", i))
			require.NoError(t, os.WriteFile(file, []byte(fmt.Sprintf("package repo\nfunc SourceMatch%02d() {}\n", i)), 0o644))
		}
		routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
		stack.srv.freshnessWaiter = &fakeFreshnessWaiter{answer: func(int, string, string) (*indexer.CheckoutRefreshTicket, error) {
			return nil, nil
		}}

		// Reference sequence via source search.
		refRes, err := stack.callHandler(t, stack.worktreeRoot, "search_symbols", freshArgs(map[string]any{
			"query": "SourceMatch", "query_class": "symbol", "limit": 20, "max_bytes": 0, requireExactArgName: true,
		}, time.Second), stack.srv.handleSearchSymbols)
		require.NoError(t, err)
		require.False(t, refRes.IsError, resultText(refRes))
		refObj := resultJSON(t, refRes)
		refRows := refObj["results"].([]any)
		require.Len(t, refRows, 6)
		wantIDs := make([]string, len(refRows))
		for i, r := range refRows {
			wantIDs[i] = r.(map[string]any)["id"].(string)
		}

		// Exhaustive walk with max_tokens under source search — every page carries "source"-tagged cursor.
		// Pick maxTok below the full 6-row response size so pagination splits into multiple pages regardless of temp path length.
		var got []string
		cursor := ""
		var savedSourceCursor string
		maxTok := bytesToTokens(len(resultText(refRes)) - 450)
		for page := 0; page < 15; page++ {
			args := freshArgs(map[string]any{
				"query": "SourceMatch", "query_class": "symbol", "limit": 6, "max_tokens": maxTok, requireExactArgName: true,
			}, time.Second)
			if cursor != "" {
				args["cursor"] = cursor
			}
			res, err := stack.callHandler(t, stack.worktreeRoot, "search_symbols", args, stack.srv.handleSearchSymbols)
			require.NoError(t, err)
			require.False(t, res.IsError, resultText(res))
			text := resultText(res)
			require.LessOrEqual(t, len(text), tokensToBytes(maxTok))
			obj := resultJSON(t, res)
			rows := obj["results"].([]any)
			require.NotEmpty(t, rows)
			for _, r := range rows {
				got = append(got, r.(map[string]any)["id"].(string))
			}
			next, _ := obj["next_cursor"].(string)
			if next != "" {
				_, tag := decodeTaggedCursor(next)
				require.Equal(t, "source", tag)
				if savedSourceCursor == "" {
					savedSourceCursor = next
				}
				require.Equal(t, true, obj["_truncated_by_tokens"])
			}
			if next == "" {
				break
			}
			cursor = next
		}
		require.Equal(t, wantIDs, got)
		require.NotEmpty(t, savedSourceCursor)

		// Direct fitToolFreshnessBudget test:
		// (a) Late-disk-drift offset page trimmed in fitToolFreshnessBudget with max_tokens preserves
		//     _truncated_by_tokens: true and advances next_cursor accurately.
		driftPayload := map[string]any{
			"results":         refRows,
			"total":           len(refRows),
			"truncated":       false,
			"ranking":         "lexical_name",
			"query_class":     "symbol",
			"source_evidence": map[string]any{"verified": true},
			"freshness": map[string]any{
				"stale_files": []map[string]any{
					{"repo": "repo", "file": "src_00.go", "indexed_sha": "0123456789ab", "working_tree_dirty": true},
					{"repo": "repo", "file": "src_01.go", "indexed_sha": "0123456789ab", "working_tree_dirty": true},
				},
				"stale_hint": "some result files changed on disk since indexing; re-read them before acting on the graph view",
			},
		}
		driftRaw, err := json.Marshal(driftPayload)
		require.NoError(t, err)
		// Pick max_tokens large enough for 2 rows + compact freshness + next_cursor + token meta, smaller than all 6 rows.
		twoRowProbe, err := json.Marshal(map[string]any{
			"results":                 refRows[:2],
			"total":                   len(refRows),
			"truncated":               true,
			"next_cursor":             encodeTaggedCursor(2, "source"),
			"ranking":                 "lexical_name",
			"query_class":             "symbol",
			"source_evidence":         map[string]any{"verified": true},
			"freshness":               map[string]any{"stale": true, "pending_file_count": 2},
			"_truncated_by_budget":    true,
			"_truncated_by_tokens":    true,
			"_max_tokens":             999,
			"_max_returned_results":   2,
			"_original_count_results": len(refRows),
		})
		require.NoError(t, err)
		fitTokens := bytesToTokens(len(twoRowProbe)+64) + 1
		require.Less(t, tokensToBytes(fitTokens), len(driftRaw))
		fitReq := mcplib.CallToolRequest{}
		fitReq.Params.Name = "search_symbols"
		fitReq.Params.Arguments = map[string]any{"query": "SourceMatch", "max_tokens": fitTokens}
		fitRes := fitToolFreshnessBudget(t.Context(), fitReq, mcplib.NewToolResultText(string(driftRaw)))
		require.False(t, fitRes.IsError, resultText(fitRes))
		require.LessOrEqual(t, len(resultText(fitRes)), tokensToBytes(fitTokens))
		fitObj := resultJSON(t, fitRes)
		keptRows := fitObj["results"].([]any)
		require.NotEmpty(t, keptRows)
		require.Less(t, len(keptRows), len(refRows))
		require.Equal(t, true, fitObj["_truncated_by_tokens"])
		nextOff, nextTag := decodeTaggedCursor(fitObj["next_cursor"].(string))
		require.Equal(t, len(keptRows), nextOff)
		require.Equal(t, "source", nextTag)

		// (b) Tight one-row late-drift boundary: Step 1b drift compaction keeps the row + advancing next_cursor
		// instead of dropping the row to [].
		oneRowPayload := map[string]any{
			"results":         refRows[:1],
			"total":           len(refRows),
			"truncated":       true,
			"next_cursor":     encodeTaggedCursor(1, "source"),
			"ranking":         "lexical_name",
			"query_class":     "symbol",
			"source_evidence": map[string]any{"verified": true},
			"freshness": map[string]any{
				"stale_files": []map[string]any{
					{"repo": "repo", "file": "src_00.go", "indexed_sha": "0123456789ab", "working_tree_dirty": true},
				},
				"stale_hint": "some result files changed on disk since indexing; re-read them before acting on the graph view",
			},
		}
		oneRowFull, err := json.Marshal(oneRowPayload)
		require.NoError(t, err)
		// Cap below full one-row+hint payload so Step 1b Stage 2 compacts hints, keeping row 0 + next_cursor intact.
		oneRowCap := len(oneRowFull) - 100
		oneRowReq := mcplib.CallToolRequest{}
		oneRowReq.Params.Name = "search_symbols"
		oneRowReq.Params.Arguments = map[string]any{"query": "SourceMatch", "max_bytes": oneRowCap}
		oneRowRes := fitToolFreshnessBudget(t.Context(), oneRowReq, mcplib.NewToolResultText(string(oneRowFull)))
		require.False(t, oneRowRes.IsError, resultText(oneRowRes))
		require.LessOrEqual(t, len(resultText(oneRowRes)), oneRowCap)
		oneRowObj := resultJSON(t, oneRowRes)
		require.Len(t, oneRowObj["results"].([]any), 1, "Step 1b compaction must preserve the single row")
		require.Equal(t, encodeTaggedCursor(1, "source"), oneRowObj["next_cursor"])
		oneRowFresh := oneRowObj["freshness"].(map[string]any)
		require.Equal(t, true, oneRowFresh["stale"])
		require.NotContains(t, oneRowFresh, "stale_hint")

		// (c) Pending-to-ready publication transition: passing the "source"-tagged cursor to graph-ranked
		// handleSearchSymbols refuses cleanly instead of silently applying to graph ranking.
		readyReq := mcplib.CallToolRequest{}
		readyReq.Params.Name = "search_symbols"
		readyReq.Params.Arguments = map[string]any{
			"query":  "SourceMatch",
			"cursor": savedSourceCursor,
		}
		readyRes, err := stack.srv.handleSearchSymbols(t.Context(), readyReq)
		require.NoError(t, err)
		require.True(t, readyRes.IsError)
		require.Contains(t, resultText(readyRes), "cursor invalidated")
		require.Contains(t, resultText(readyRes), "restart without cursor")
	})
}

func TestOffsetPaginationZeroRowFloor(t *testing.T) {
	srv := buildWinnowGraph(t)
	// Test both offset=0 and offset=2: zero-row floor emits a bookmark cursor at the
	// current offset so callers can retry with a larger cap without losing position.
	for _, startOffset := range []int{0, 2} {
		req := mcplib.CallToolRequest{}
		req.Params.Name = "winnow_symbols"
		args := map[string]any{
			"kind":      "function",
			"limit":     2,
			"format":    "json",
			"max_bytes": 180, // below skeleton + row 1
		}
		if startOffset > 0 {
			args["cursor"] = encodeCursor(startOffset)
		}
		req.Params.Arguments = args
		res, err := srv.handleWinnowSymbols(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(res))
		obj := resultJSON(t, res)
		require.Empty(t, obj["results"])
		require.Equal(t, true, obj["truncated"])
		require.Equal(t, true, obj[budgetTruncatedKey])
		resumeCur, _ := obj["next_cursor"].(string)
		require.NotEmpty(t, resumeCur, "zero-row floor must emit bookmark next_cursor at current offset %d", startOffset)
		require.Equal(t, startOffset, decodeCursor(resumeCur))

		// Retrying from that bookmark cursor with a larger budget returns rows from startOffset.
		retryReq := mcplib.CallToolRequest{}
		retryReq.Params.Name = "winnow_symbols"
		retryReq.Params.Arguments = map[string]any{
			"kind":      "function",
			"limit":     2,
			"format":    "json",
			"max_bytes": 0,
			"cursor":    resumeCur,
		}
		retryRes, err := srv.handleWinnowSymbols(t.Context(), retryReq)
		require.NoError(t, err)
		require.False(t, retryRes.IsError, resultText(retryRes))
		require.NotEmpty(t, resultJSON(t, retryRes)["results"].([]any))
	}
}
