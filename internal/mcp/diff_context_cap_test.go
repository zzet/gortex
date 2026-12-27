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

func TestDiffContextInterleavesFilesRoundRobin(t *testing.T) {
	type diffReply struct {
		Files        []diffFileGroup `json:"files"`
		TotalFiles   int             `json:"total_files"`
		TotalSymbols int             `json:"total_symbols"`
		OmittedFiles int             `json:"omitted_files"`
		Truncated    bool            `json:"truncated"`
		NextCursor   string          `json:"next_cursor"`
	}
	callDiff := func(t *testing.T, srv *Server, args map[string]any) diffReply {
		t.Helper()
		req := mcplib.CallToolRequest{}
		req.Params.Name = "diff_context"
		req.Params.Arguments = args
		res, err := srv.handleDiffContext(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))
		var out diffReply
		require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out))
		return out
	}

	t.Run("unequal_files_every_changed_file_appears_on_page_1", func(t *testing.T) {
		dir, run, write := initDiffBudgetRepo(t)
		writeMany := func(ver string) {
			var big strings.Builder
			big.WriteString("package pkg\n\n")
			for i := 0; i < 40; i++ {
				fmt.Fprintf(&big, "func Big%02d() string { return %q }\n", i, fmt.Sprintf("%s-big-%02d", ver, i))
			}
			write("pkg/a_big.go", big.String())
			for f := 0; f < 20; f++ {
				write(fmt.Sprintf("pkg/b_%02d.go", f), fmt.Sprintf("package pkg\n\nfunc Small%02d() string { return %q }\n", f, fmt.Sprintf("%s-small-%02d", ver, f)))
			}
		}
		writeMany("base")
		run("add", ".")
		run("commit", "-m", "base")
		run("tag", "base-ref")
		writeMany("head")
		run("add", ".")
		run("commit", "-m", "head")

		g := graph.New()
		idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
		_, err := idx.Index(dir)
		require.NoError(t, err)
		srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)

		p1 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0})
		require.Equal(t, 21, p1.TotalFiles)
		require.Equal(t, 60, p1.TotalSymbols)
		require.Equal(t, 0, p1.OmittedFiles)
		require.True(t, p1.Truncated)
		require.NotEmpty(t, p1.NextCursor)
		require.Len(t, p1.Files, 21, "all 21 files must appear on page 1")
		require.Equal(t, "pkg/a_big.go", p1.Files[0].FilePath)
		require.Len(t, p1.Files[0].Symbols, 30)
		for f := 0; f < 20; f++ {
			require.Equal(t, fmt.Sprintf("pkg/b_%02d.go", f), p1.Files[f+1].FilePath)
			require.Len(t, p1.Files[f+1].Symbols, 1)
		}

		p2 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": p1.NextCursor})
		require.False(t, p2.Truncated)
		require.Equal(t, 0, p2.OmittedFiles)
		require.Empty(t, p2.NextCursor)
		require.Len(t, p2.Files, 1)
		require.Equal(t, "pkg/a_big.go", p2.Files[0].FilePath)
		require.Len(t, p2.Files[0].Symbols, 10)

		seen := make(map[string]bool, 60)
		for _, f := range append(p1.Files, p2.Files...) {
			for _, sym := range f.Symbols {
				require.False(t, seen[sym.ID], "duplicate symbol %s", sym.ID)
				seen[sym.ID] = true
			}
		}
		require.Len(t, seen, 60)
	})

	t.Run("equal_multi_symbol_files_round_robin_and_compact", func(t *testing.T) {
		srv, _, wantIDs := buildLargeDiffFixture(t, 120)

		p1 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0})
		require.Equal(t, 4, p1.TotalFiles)
		require.Equal(t, 60, p1.TotalSymbols)
		require.Equal(t, 0, p1.OmittedFiles)
		require.True(t, p1.Truncated)
		require.Len(t, p1.Files, 4)
		require.Len(t, p1.Files[0].Symbols, 13)
		require.Len(t, p1.Files[1].Symbols, 13)
		require.Len(t, p1.Files[2].Symbols, 12)
		require.Len(t, p1.Files[3].Symbols, 12)

		p2 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": p1.NextCursor})
		require.False(t, p2.Truncated)
		require.Equal(t, 0, p2.OmittedFiles)
		require.Len(t, p2.Files, 4)
		require.Len(t, p2.Files[0].Symbols, 2)
		require.Len(t, p2.Files[1].Symbols, 2)
		require.Len(t, p2.Files[2].Symbols, 3)
		require.Len(t, p2.Files[3].Symbols, 3)

		// Compact mode also distributes the 50-row cap across all 4 files and pages cleanly.
		cReq1 := mcplib.CallToolRequest{}
		cReq1.Params.Name = "diff_context"
		cReq1.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "compact": true}
		cRes1, err := srv.handleDiffContext(t.Context(), cReq1)
		require.NoError(t, err)
		require.False(t, cRes1.IsError, toolText(cRes1))
		cText1 := toolText(cRes1)
		require.Contains(t, cText1, "... truncated (60 total symbols, 0 of 4 files omitted, next_cursor=")
		for _, fp := range []string{"pkg/file1.go", "pkg/file2.go", "pkg/file3.go", "pkg/file4.go"} {
			require.Contains(t, cText1, fp+"::")
		}
		_, after, ok := strings.Cut(cText1, "next_cursor=")
		require.True(t, ok)
		cCur, _, ok := strings.Cut(after, ")")
		require.True(t, ok)

		cReq2 := mcplib.CallToolRequest{}
		cReq2.Params.Name = "diff_context"
		cReq2.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "compact": true, "cursor": cCur}
		cRes2, err := srv.handleDiffContext(t.Context(), cReq2)
		require.NoError(t, err)
		require.False(t, cRes2.IsError, toolText(cRes2))
		cLines1 := strings.Split(strings.TrimSpace(cText1), "\n")
		cLines2 := strings.Split(strings.TrimSpace(toolText(cRes2)), "\n")
		require.Len(t, cLines1, 51) // 50 symbol lines + 1 truncation line
		require.Len(t, cLines2, 10)
		var compactIDs []string
		for _, ln := range append(cLines1[:50], cLines2...) {
			id, _, _ := strings.Cut(ln, " ")
			compactIDs = append(compactIDs, id)
		}
		require.ElementsMatch(t, wantIDs, compactIDs)
	})

	t.Run("more_than_50_files_keeps_risk_then_path_priority", func(t *testing.T) {
		dir, run, write := initDiffBudgetRepo(t)
		writeRepo := func(ver string) {
			for f := 0; f < 54; f++ {
				write(fmt.Sprintf("pkg/a_low%02d.go", f), fmt.Sprintf(
					"package pkg\n\nfunc Low%02dA() string { return %q }\nfunc Low%02dB() string { return %q }\n",
					f, fmt.Sprintf("%s-%02d-a", ver, f), f, fmt.Sprintf("%s-%02d-b", ver, f),
				))
			}
			write("pkg/z_hot.go", fmt.Sprintf(
				"package pkg\n\nfunc HotA() string { return %q }\nfunc HotB() string { return HotA() + %q }\n",
				ver, ver,
			))
			var callers strings.Builder
			callers.WriteString("package pkg\n\n")
			for c := 0; c < 12; c++ {
				fmt.Fprintf(&callers, "func Caller%02d() string { return HotA() }\n", c)
			}
			write("pkg/callers.go", callers.String())
		}
		writeRepo("base")
		run("add", ".")
		run("commit", "-m", "base")
		run("tag", "base-ref")
		writeRepo("head")
		run("add", ".")
		run("commit", "-m", "head")

		g := graph.New()
		idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
		_, err := idx.Index(dir)
		require.NoError(t, err)
		srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)

		p1 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0})
		require.Equal(t, 55, p1.TotalFiles)
		require.Equal(t, 110, p1.TotalSymbols)
		require.Equal(t, 5, p1.OmittedFiles)
		require.True(t, p1.Truncated)
		require.Len(t, p1.Files, 50)
		require.Equal(t, "pkg/z_hot.go", p1.Files[0].FilePath, "higher-risk file must sort first even when alphabetically last")
		for _, f := range p1.Files {
			require.Len(t, f.Symbols, 1, "page 1 must take 1 declaration per file across the top 50 files")
		}

		var seen []string
		for _, f := range p1.Files {
			for _, sym := range f.Symbols {
				seen = append(seen, sym.ID)
			}
		}
		cur := p1.NextCursor
		for page := 1; cur != "" && page < 10; page++ {
			next := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": cur})
			require.Equal(t, 0, next.OmittedFiles, "page %d must report 0 unseen files once remaining 5 files are returned", page+1)
			for _, f := range next.Files {
				for _, sym := range f.Symbols {
					seen = append(seen, sym.ID)
				}
			}
			cur = next.NextCursor
		}
		require.Empty(t, cur)
		require.Len(t, seen, 110)
		uniq := make(map[string]bool, len(seen))
		for _, id := range seen {
			require.False(t, uniq[id], "duplicate symbol %s", id)
			uniq[id] = true
		}
	})

	t.Run("tight_max_bytes_interleaves_files", func(t *testing.T) {
		srv, _, wantIDs := buildLargeDiffFixture(t, 200)
		p1 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 2000})
		require.True(t, p1.Truncated)
		require.Equal(t, 0, p1.OmittedFiles)
		require.Len(t, p1.Files, 4, "tight budget page 1 must include symbols from all 4 files rather than starving later files")

		var seen []string
		for _, f := range p1.Files {
			for _, sym := range f.Symbols {
				seen = append(seen, sym.ID)
			}
		}
		cur := p1.NextCursor
		for page := 1; cur != "" && page < 40; page++ {
			next := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 2000, "cursor": cur})
			for _, f := range next.Files {
				for _, sym := range f.Symbols {
					seen = append(seen, sym.ID)
				}
			}
			cur = next.NextCursor
		}
		require.Empty(t, cur)
		require.Len(t, seen, len(wantIDs))
		require.ElementsMatch(t, wantIDs, seen)
	})

	t.Run("legacy_cursor_prefixes_rejected", func(t *testing.T) {
		srv, _, _ := buildLargeDiffFixture(t, 120)
		p1 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0})
		require.NotEmpty(t, p1.NextCursor)
		off, sig := decodeTaggedCursor(p1.NextCursor)
		require.True(t, strings.HasPrefix(sig, diffCursorModeRisk))
		hash := strings.TrimPrefix(sig, diffCursorModeRisk)

		for _, legacyPrefix := range []string{"r:", "p:"} {
			req := mcplib.CallToolRequest{}
			req.Params.Name = "diff_context"
			req.Params.Arguments = map[string]any{
				"scope":     "compare",
				"base_ref":  "base-ref",
				"max_bytes": 0,
				"cursor":    encodeResumeCursor(off, legacyPrefix+hash),
			}
			res, err := srv.handleDiffContext(t.Context(), req)
			require.NoError(t, err)
			require.True(t, res.IsError, "legacy %q cursor must be invalidated", legacyPrefix)
			require.Contains(t, toolText(res), "cursor invalidated")
		}
	})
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
		if len(seen) == 0 {
			require.Len(t, current["files"], 50, "first generated page takes one declaration per file")
		}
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
