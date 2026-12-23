//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

func TestReviewDiffContextScopeSelection(t *testing.T) {
	dir, run, write := initDiffBudgetRepo(t)
	write("feature.go", "package p\n\nfunc Feature() int { return 1 }\n")
	write("guide.md", "# Published guide\n")
	run("add", ".")
	run("commit", "-m", "base")
	write("feature.go", "package p\n\nfunc Feature() int { return 2 }\n")
	run("commit", "-am", "feature")
	write("staged.go", "package p\n\nfunc Staged() {}\n")
	run("add", "staged.go")
	write("guide.md", "# Unrelated working notes\n")
	srv := indexedSiblingServer(t, dir)

	call := func(t *testing.T, scope, base string) *mcplib.CallToolResult {
		t.Helper()
		options := map[string]any{"max_tokens": 1900}
		args := map[string]any{
			"operation": "diff_context",
			"options":   options,
			"output":    map[string]any{"format": "json"},
		}
		if base != "" {
			options["base_ref"] = base
		}
		if scope != "" {
			args["source"] = map[string]any{"scope": scope}
		}
		res, err := srv.handleFacade(t.Context(), "review", makeReq("review", args))
		require.NoError(t, err)
		return res
	}

	for _, tc := range []struct {
		name, scope, base string
		wantFiles         []string
	}{
		{"implicit compare", "", "HEAD^", []string{"feature.go"}},
		{"padded ref", "", "  HEAD^\t", []string{"feature.go"}},
		{"blank ref", "", " \t ", []string{"guide.md"}},
		{"blank ref with staged scope", "staged", " ", []string{"staged.go"}},
		{"explicit compare", "compare", "HEAD^", []string{"feature.go"}},
		{"compare defaults to main at HEAD", "compare", "", nil},
		{"default", "", "", []string{"guide.md"}},
		{"unstaged", "unstaged", "", []string{"guide.md"}},
		{"staged", "staged", "", []string{"staged.go"}},
		{"all", "all", "", []string{"guide.md", "staged.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := call(t, tc.scope, tc.base)
			require.False(t, res.IsError, toolText(res))
			var got struct {
				Files []diffFileGroup `json:"files"`
			}
			require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
			var paths []string
			for _, file := range got.Files {
				paths = append(paths, file.FilePath)
			}
			require.ElementsMatch(t, tc.wantFiles, paths)
			if strings.TrimSpace(tc.base) != "" {
				require.Len(t, got.Files[0].Symbols, 1)
				require.Equal(t, "Feature", got.Files[0].Symbols[0].Name)
			}
		})
	}

	for _, scope := range []string{"unstaged", "staged", "all"} {
		res := call(t, scope, "main")
		require.True(t, res.IsError, scope)
		require.Contains(t, toolText(res), "base_ref")
		require.Contains(t, toolText(res), "compare")
	}
	require.True(t, call(t, "typo", "").IsError, "an unknown scope must not fall back to unstaged")
}

func TestDiffContextCapCountsDeclarationsAndReportsOmittedFiles(t *testing.T) {
	for _, tc := range []struct {
		name          string
		files         int
		wantReturned  int
		wantTruncated bool
	}{
		// 32 edited functions fit under the 50-row cap once parameters and
		// locals stop taking rows of their own.
		{name: "32 files fit", files: 32, wantReturned: 32},
		// Past the cap the reply still counts every changed file.
		{name: "55 files truncate", files: 55, wantReturned: 50, wantTruncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := manyEditedFunctionsRepo(t, tc.files)
			g := graph.New()
			idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
			_, err := idx.Index(dir)
			require.NoError(t, err)
			kinds := map[graph.NodeKind]bool{}
			for _, n := range g.NodesInFilesByKind([]string{"pkg/quote00.go"}, []graph.NodeKind{graph.KindParam, graph.KindLocal}) {
				kinds[n.Kind] = true
			}
			require.True(t, kinds[graph.KindParam] && kinds[graph.KindLocal], "fixture must index a parameter and a local: %v", kinds)

			srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
			req := mcplib.CallToolRequest{}
			req.Params.Name = "diff_context"
			req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "format": "json"}
			res, err := srv.handleDiffContext(t.Context(), req)
			require.NoError(t, err)
			require.False(t, res.IsError, toolText(res))

			var got struct {
				Files        []diffFileGroup `json:"files"`
				TotalFiles   int             `json:"total_files"`
				OmittedFiles int             `json:"omitted_files"`
				Truncated    bool            `json:"truncated"`
			}
			require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
			for _, f := range got.Files {
				for _, sym := range f.Symbols {
					require.NotContains(t, []string{string(graph.KindParam), string(graph.KindLocal)}, sym.Kind, "%s took a row of its own", sym.ID)
				}
			}
			require.Len(t, got.Files, tc.wantReturned)
			require.Equal(t, tc.files, got.TotalFiles, "total_files must count every changed file")
			require.Equal(t, tc.files-tc.wantReturned, got.OmittedFiles)
			require.Equal(t, tc.wantTruncated, got.Truncated)
		})
	}
}

func TestDiffContextGeneratedPages(t *testing.T) {
	dir, run, write := initDiffBudgetRepo(t)
	run("commit", "--allow-empty", "-m", "base")
	run("tag", "base-ref")
	var generatedIDs []string
	for i := range 49 {
		path := fmt.Sprintf(".sqlx/query-%03d.json", i)
		write(path, `{"db_name":"PostgreSQL","describe":{},"hash":"abc","query":"SELECT 1"}`+"\n")
		for _, key := range []string{"db_name", "describe", "hash", "query"} {
			generatedIDs = append(generatedIDs, path+"::"+key)
		}
	}
	run("add", ".")
	run("commit", "-m", "sqlx")
	run("tag", "sqlx-ref")
	write("config/query-default.json", `{"manual":true}`+"\n")
	write("src/ledger.go", "package ledger\n\nfunc Post() {}\nfunc Read() {}\n")
	run("add", ".")
	run("commit", "-m", "implementation")
	run("tag", "impl-ref")
	write("api/a.pb.go", "package api\n\nfunc Stub() {}\n")
	write("api/b.go", "// Code generated by example. DO NOT EDIT.\npackage api\n\nfunc Other() {}\n")
	run("add", ".")
	run("commit", "-m", "stubs")
	stubs := []string{"api/a.pb.go::Stub", "api/b.go::Other"}
	generatedIDs = append(generatedIDs, stubs...)
	implementation := []string{"config/query-default.json::manual", "src/ledger.go::Post", "src/ledger.go::Read"}

	srv, g, _ := indexSingleRepoServer(t, dir, config.Default().Index)
	page := func(ctx context.Context, base, cursor string, budget int) map[string]any {
		t.Helper()
		res, err := srv.handleDiffContext(ctx, makeReq("diff_context", map[string]any{
			"scope": "compare", "base_ref": base, "cursor": cursor, "format": "json", "max_bytes": budget,
		}))
		require.NoError(t, err)
		if budget > 0 {
			require.LessOrEqual(t, len(toolText(res)), budget)
		}
		return resultJSON(t, res)
	}

	first := page(t.Context(), "base-ref", "", 0)
	require.ElementsMatch(t, implementation, diffPayloadSymbolIDs(t, first))
	require.Equal(t, float64(201), first["total_symbols"])
	require.Equal(t, float64(53), first["total_files"])
	require.Equal(t, float64(51), first["omitted_files"])
	require.Equal(t, map[string]any{
		"files": float64(51), "symbols": float64(198), "max_risk": "LOW", "example_file": ".sqlx/query-000.json",
	}, first["generated_summary"])
	var seen []string
	current := first
	for range 4 {
		cursor, _ := current["next_cursor"].(string)
		require.NotEmpty(t, cursor)
		current = page(t.Context(), "base-ref", cursor, 0)
		seen = append(seen, diffPayloadSymbolIDs(t, current)...)
	}
	require.ElementsMatch(t, generatedIDs, seen)
	require.Equal(t, false, current["truncated"])
	require.Equal(t, float64(0), current["omitted_files"])
	require.NotContains(t, current, "next_cursor")

	t.Run("generated only", func(t *testing.T) {
		got := page(t.Context(), "impl-ref", "", 0)
		require.ElementsMatch(t, stubs, diffPayloadSymbolIDs(t, got))
		require.Equal(t, false, got["truncated"])
	})
	t.Run("compact", func(t *testing.T) {
		res, err := srv.handleDiffContext(t.Context(), makeReq("diff_context", map[string]any{
			"scope": "compare", "base_ref": "base-ref", "compact": true,
		}))
		require.NoError(t, err)
		text := toolText(res)
		require.Contains(t, text, "src/ledger.go::Post")
		require.Contains(t, text, "generated: 51 files, 198 symbols, max_risk=LOW")
		require.Contains(t, text, "next_cursor=")
		require.NotContains(t, text, "::db_name")
	})
	t.Run("incomplete impact then complete continuation", func(t *testing.T) {
		previousBudget := srv.diffImpactBudget
		t.Cleanup(func() { srv.diffImpactBudget = previousBudget })
		srv.diffImpactBudget = 150 * time.Millisecond
		slow := &slowImpactReader{Reader: g, stallAt: 2}
		ctx := withRequestView(t.Context(), &requestView{kind: requestViewKindWorktree, viewRoot: dir, reader: slow})
		got := page(ctx, "sqlx-ref", "", 0)
		require.Equal(t, false, got["complete"])
		require.Equal(t, "UNKNOWN", got["generated_summary"].(map[string]any)["max_risk"])
		require.Equal(t, implementation[0], diffPayloadSymbolIDs(t, got)[0])
		require.Equal(t, "LOW", got["files"].([]any)[0].(map[string]any)["risk"], "implementation must get the first impact walk")
		cursor, _ := got["next_cursor"].(string)
		require.NotEmpty(t, cursor)
		next := page(t.Context(), "sqlx-ref", cursor, 0)
		require.Equal(t, true, next["complete"])
		require.Equal(t, "LOW", next["generated_summary"].(map[string]any)["max_risk"])
		require.ElementsMatch(t, stubs, diffPayloadSymbolIDs(t, next))
	})
	t.Run("byte budget splits implementation before generated", func(t *testing.T) {
		got := page(t.Context(), "base-ref", "", 480)
		ids := diffPayloadSymbolIDs(t, got)
		require.NotEmpty(t, ids)
		require.Less(t, len(ids), len(implementation))
		cursor, _ := got["next_cursor"].(string)
		require.NotEmpty(t, cursor)
		next := page(t.Context(), "base-ref", cursor, 0)
		require.ElementsMatch(t, implementation, append(ids, diffPayloadSymbolIDs(t, next)...))
		require.NotEmpty(t, next["next_cursor"])
	})
}

func TestDiffContextGeneratedRiskAcrossImplementationPages(t *testing.T) {
	dir, run, write := initDiffBudgetRepo(t)
	run("commit", "--allow-empty", "-m", "base")
	write("pkg/a.pb.go", "package pkg\n\nfunc Cold() {}\n")
	write("pkg/z.pb.go", "package pkg\n\nfunc Hot() {}\n")

	// Five direct callers make the alphabetically last generated file HIGH.
	var src strings.Builder
	src.WriteString("package pkg\n\n")
	var implementation []string
	for i := range 51 {
		body := ""
		if i < 5 {
			body = "Hot()"
		}
		fmt.Fprintf(&src, "func Entry%02d() { %s }\n", i, body)
		implementation = append(implementation, fmt.Sprintf("pkg/main.go::Entry%02d", i))
	}
	write("pkg/main.go", src.String())
	run("add", ".")
	srv, _, _ := indexSingleRepoServer(t, dir, config.Default().Index)
	page := func(cursor string) map[string]any {
		t.Helper()
		res, err := srv.handleDiffContext(t.Context(), makeReq("diff_context", map[string]any{
			"scope": "staged", "cursor": cursor, "format": "json",
		}))
		require.NoError(t, err)
		return resultJSON(t, res)
	}

	first := page("")
	summary := first["generated_summary"].(map[string]any)
	require.Equal(t, "HIGH", summary["max_risk"])
	require.Equal(t, "pkg/z.pb.go", summary["example_file"])
	ids := diffPayloadSymbolIDs(t, first)
	require.Len(t, ids, 50)
	second := page(first["next_cursor"].(string))
	require.ElementsMatch(t, implementation, append(ids, diffPayloadSymbolIDs(t, second)...))
	third := page(second["next_cursor"].(string))
	require.Equal(t, []string{"pkg/z.pb.go::Hot", "pkg/a.pb.go::Cold"}, diffPayloadSymbolIDs(t, third))
	require.NotContains(t, third, "next_cursor")
}
