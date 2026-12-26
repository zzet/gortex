//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	wire "github.com/gortexhq/gcx-go"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	toon "github.com/toon-format/toon-go"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func patchSymbolNode(g *graph.Graph, file, name string, first, last int) string {
	id := file + "::" + name
	kind := graph.KindFunction
	if strings.Contains(name, "#param:") {
		kind = graph.KindParam
	}
	g.AddNode(&graph.Node{ID: id, FilePath: file, Kind: kind, Name: name, StartLine: first, EndLine: last})
	return id
}

func decodeSymbolPatch(t *testing.T, res *mcp.CallToolResult) patchPage {
	t.Helper()
	require.False(t, res.IsError, toolText(res))
	var page patchPage
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &page))
	return page
}

func TestReviewPatchSymbolsFacade(t *testing.T) {
	const (
		first  = "@@ -1,3 +1,3 @@\n fn untouched() {}\n-fn apply(x) {\n+fn apply(a, b, c) {\n     before();\n"
		second = "@@ -4,2 +4,2 @@\n-    old();\n+    new();\n }\n"
		third  = "@@ -6 +6 @@\n-// old\n+// doc\n"
		diff   = "--- a/core.rs\n+++ b/core.rs\n" + first + second + third + "--- a/skip.rs\n+++ b/skip.rs\n@@ -1 +1 @@\n-old\n+unindexed\n"
	)
	g := graph.New()
	seedTestFileMeta(t, g, "", "core.rs", "fn untouched() {}\nfn apply(a, b, c) {\n    before();\n    new();\n}\n// doc\n")
	neighbor := patchSymbolNode(g, "core.rs", "untouched", 1, 1)
	fn := patchSymbolNode(g, "core.rs", "apply", 2, 5)
	c := patchSymbolNode(g, "core.rs", "apply#param:c", 2, 2)
	a := patchSymbolNode(g, "core.rs", "apply#param:a", 2, 2)
	b := patchSymbolNode(g, "core.rs", "apply#param:b", 2, 2)
	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
	ctx := guardE2ESession(t, srv, "patch-symbols")
	capability := extractTextResult(t, guardE2ECall(t, srv, ctx, 2, "capabilities", map[string]any{
		"domain": "review", "operation": "patch", "detail": "schema",
	}))
	schema := capability["input_schema"].(map[string]any)
	source := map[string]any{"diff": diff}
	options := map[string]any{"paths": []string{"*.rs"}, "exclude_paths": []string{"skip.rs"}, "include_symbols": true}
	args := map[string]any{"operation": "patch", "source": source, "options": options, "output": map[string]any{"format": "json"}}
	call := func(id int) patchPage {
		t.Helper()
		require.NoError(t, validateFacadeSchema(schema, args, "$"))
		return decodeSymbolPatch(t, guardE2ECall(t, srv, ctx, id, "review", args))
	}
	all := call(3)
	require.True(t, all.Patch.Complete)
	require.True(t, *all.Graph.Complete)
	require.Len(t, all.Patch.Files, 1)
	hunks := all.Patch.Files[0].Hunks
	require.Len(t, hunks, 3)
	require.Equal(t, []string{fn, a, b, c}, hunks[0].Symbols)
	require.Equal(t, []string{fn}, hunks[1].Symbols)
	require.Equal(t, []string{}, hunks[2].Symbols)
	for i, body := range []string{first, second, third} {
		require.Equal(t, body, hunks[i].Diff)
	}

	source["symbols"] = []string{c, fn, a, fn}
	union := call(4)
	require.Equal(t, all.ChangesetID, union.ChangesetID)
	require.Equal(t, 2, union.Patch.TotalHunks)
	require.Equal(t, hunks[:2], union.Patch.Files[0].Hunks)
	options["hunk_ids"] = []string{hunks[1].ID, hunks[2].ID}
	delete(options, "include_symbols")
	one := call(5)
	require.Equal(t, 1, one.Patch.TotalHunks)
	require.Equal(t, hunks[1].ID, one.Patch.Files[0].Hunks[0].ID)
	require.Nil(t, one.Patch.Files[0].Hunks[0].Symbols)
	delete(options, "hunk_ids")
	source["symbols"] = []string{neighbor}
	empty := call(6)
	require.True(t, empty.Patch.Complete)
	require.True(t, *empty.Graph.Complete)
	require.Zero(t, empty.Patch.TotalFiles, "a context-only neighbor is not an edit")

	source["symbols"] = []string{"apply"} // No name search, not even a unique name.
	refused := guardE2ECall(t, srv, ctx, 7, "review", args)
	require.True(t, refused.IsError)
	var failure StructuredError
	require.NoError(t, json.Unmarshal([]byte(guardResultText(refused)), &failure))
	require.Contains(t, failure.Message, "source.symbols")
	retry := failure.Data["path_only_request"].(map[string]any)
	require.NoError(t, validateFacadeSchema(schema, retry, "$"))
	retry["output"] = args["output"]
	page := decodeSymbolPatch(t, guardE2ECall(t, srv, ctx, 8, "review", retry))
	require.Equal(t, all.ChangesetID, page.ChangesetID)
	require.Equal(t, 3, page.Patch.TotalHunks)
	require.Equal(t, "not_requested", page.Graph.Status)
}

func callSymbolPatch(t *testing.T, ctx context.Context, srv *Server, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := srv.handleReviewPatch(ctx, makeReq("review_patch", args))
	require.NoError(t, err)
	return res
}

func TestReviewPatchSymbolsGraphCoverage(t *testing.T) {
	const body = "@@ -1 +1 @@\n-old\n+new\n"
	const diff = "--- a/x.go\n+++ b/x.go\n" + body
	g := graph.New()
	id := patchSymbolNode(g, "x.go", "X", 1, 1)
	srv := &Server{graph: g}
	check := func(ctx context.Context, srv *Server, text, reason string, complete bool) {
		t.Helper()
		args := map[string]any{"diff": text, "format": "json", "include_symbols": true}
		page := decodeSymbolPatch(t, callSymbolPatch(t, ctx, srv, args))
		require.Equal(t, complete, page.Patch.Complete)
		require.False(t, *page.Graph.Complete)
		require.Contains(t, page.Graph.Reasons, reason)
		require.Empty(t, page.NextCursor)
		require.Equal(t, body, page.Patch.Files[0].Hunks[0].Diff)
		if reason != "unavailable_file" {
			require.Empty(t, page.Patch.Files[0].Hunks[0].Symbols)
		}
		args["symbols"] = []string{id}
		refused := callSymbolPatch(t, ctx, srv, args)
		require.True(t, refused.IsError)
		require.Contains(t, toolText(refused), reason)
		require.Contains(t, toolText(refused), "path_only_request")
	}
	ctx := t.Context()
	check(ctx, &Server{}, diff, "missing_graph", true)
	check(ctx, srv, diff, "unindexed", true)
	seedTestFileMeta(t, g, "", "x.go", "new\n")
	check(withRequestView(ctx, &requestView{sourceGraphPending: true}), srv, diff, "pending", true)
	check(ctx, srv, diff+"--- a/bad\n+++ b/bad\n@@ -1 +1 @@\n-lost\n", "unavailable_file", false)
	// A pasted index header is not evidence that this hunk matches the indexed coordinates.
	fake := "diff --git a/x.go b/x.go\nindex " + gitBlobSHA([]byte("old\n")) + ".." + gitBlobSHA([]byte("prefix\nnew\n")) + " 100644\n"
	seedTestFileMeta(t, g, "", "x.go", "prefix\nnew\n")
	check(ctx, srv, fake+diff, "unverified_paste", true)
}

func TestReviewPatchSymbolsGitProof(t *testing.T) {
	const old = "package p\n\nfunc Value() int { return 1 }\n"
	const current = "package p\n\nfunc Value() int { return 2 }\n"
	dir := initReviewDiffGitRepo(t, map[string]string{"a.go": old})
	file := filepath.Join(dir, "a.go")
	require.NoError(t, os.WriteFile(file, []byte(current), 0o644))
	runGitT(t, dir, "add", "a.go")
	srv, _, _ := indexSingleRepoServer(t, dir, config.Default().Index)
	ctx := t.Context()
	args := map[string]any{"scope": "staged", "context_lines": 0, "format": "json"}
	plain := decodeSymbolPatch(t, callSymbolPatch(t, ctx, srv, args))
	args["include_symbols"] = true
	page := decodeSymbolPatch(t, callSymbolPatch(t, ctx, srv, args))
	require.Equal(t, plain.ChangesetID, page.ChangesetID)
	require.True(t, *page.Graph.Complete)
	hunk := page.Patch.Files[0].Hunks[0]
	require.Equal(t, plain.Patch.Files[0].Hunks[0].ID, hunk.ID)
	require.Contains(t, hunk.Symbols, "a.go::Value")
	require.Contains(t, hunk.Diff, "-func Value() int { return 1 }\n+func Value() int { return 2 }\n")
	// Disk and the graph can both be ahead of an unchanged staged patch.
	later := strings.Replace(current, "return 2", "return 3", 1)
	require.NoError(t, os.WriteFile(file, []byte(later), 0o644))
	seedTestFileMeta(t, srv.graph, "", "a.go", later)
	stale := decodeSymbolPatch(t, callSymbolPatch(t, ctx, srv, args))
	require.True(t, stale.Patch.Complete)
	require.Contains(t, stale.Graph.Reasons, "stale")
	require.Empty(t, stale.Patch.Files[0].Hunks[0].Symbols)
	require.Equal(t, hunk.Diff, stale.Patch.Files[0].Hunks[0].Diff)
	args["symbols"] = []string{"a.go::Value"}
	require.True(t, callSymbolPatch(t, ctx, srv, args).IsError)
}

func TestReviewPatchSymbolsEditSides(t *testing.T) {
	g := graph.New()
	srv := &Server{graph: g}
	ctx := t.Context()
	const removal = "--- a/x.go\n+++ b/x.go\n@@ -1,3 +1,2 @@\n before\n-gone\n after\n"
	current := patchSymbolNode(g, "x.go", "Current", 1, 2)
	seedTestFileMeta(t, g, "", "x.go", "before\nafter\n")
	args := map[string]any{"diff": removal, "format": "json", "include_symbols": true}
	page := decodeSymbolPatch(t, callSymbolPatch(t, ctx, srv, args))
	require.True(t, page.Patch.Complete)
	require.Contains(t, page.Graph.Reasons, "unverified_old")
	require.Empty(t, page.Patch.Files[0].Hunks[0].Symbols, "the current declaration encloses a gap, not the removed line")
	args["symbols"] = []string{current}
	require.True(t, callSymbolPatch(t, ctx, srv, args).IsError)
	delete(args, "symbols")

	const renamed = "diff --git a/before.go b/after.go\nsimilarity index 50%\nrename from before.go\nrename to after.go\n--- a/before.go\n+++ b/after.go\n@@ -1,2 +1,2 @@\n same\n-old\n+new\n"
	const deleted = "--- a/deleted.go\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-before\n-gone\n"
	old := patchSymbolNode(g, "deleted.go", "Gone", 2, 2)
	newID := patchSymbolNode(g, "after.go", "New", 2, 2)
	patchSymbolNode(g, "before.go", "Other", 2, 2)
	seedTestFileMeta(t, g, "", "deleted.go", "before\ngone\n")
	seedTestFileMeta(t, g, "", "before.go", "same\nold\n")
	seedTestFileMeta(t, g, "", "after.go", "same\nnew\n")
	args["diff"] = renamed + deleted
	args["symbols"] = []string{old, newID}
	args["paths"] = []string{"before.go", "deleted.go"}
	page = decodeSymbolPatch(t, callSymbolPatch(t, ctx, srv, args))
	require.True(t, *page.Graph.Complete)
	require.Equal(t, 2, page.Patch.TotalFiles)
	require.Equal(t, "after.go", page.Patch.Files[0].File)
	require.Equal(t, []string{newID}, page.Patch.Files[0].Hunks[0].Symbols)
	require.Equal(t, []string{old}, page.Patch.Files[1].Hunks[0].Symbols)

	// A pure deletion before line one has no new gap span. The following
	// replacement can still be attributed, but it does not prove the old side.
	args["diff"] = "--- a/after.go\n+++ b/after.go\n@@ -1,3 +1,2 @@\n-gone\n same\n-old\n+new\n"
	delete(args, "paths")
	delete(args, "symbols")
	page = decodeSymbolPatch(t, callSymbolPatch(t, ctx, srv, args))
	require.Contains(t, page.Graph.Reasons, "unverified_old")
	require.Equal(t, []string{newID}, page.Patch.Files[0].Hunks[0].Symbols)
}

func TestReviewPatchSymbolsCursorMembership(t *testing.T) {
	g := graph.New()
	srv := &Server{graph: g}
	ctx := t.Context()
	line := strings.Repeat("x", 500) + "\n"
	seedTestFileMeta(t, g, "", "x.go", strings.Repeat(line, 3))
	wide := patchSymbolNode(g, "x.go", "Wide", 1, 3)
	narrow := patchSymbolNode(g, "x.go", "Narrow", 1, 1)
	diff := "--- a/x.go\n+++ b/x.go\n"
	for i := 1; i <= 3; i++ {
		diff += fmt.Sprintf("@@ -%d +%d @@\n-old\n+%s", i, i, line)
	}
	args := map[string]any{"diff": diff, "format": "json", "max_bytes": 1400, "include_symbols": true}
	plain := decodeSymbolPatch(t, callSymbolPatch(t, ctx, srv, args))
	args["symbols"] = []string{narrow, wide, narrow}
	first := decodeSymbolPatch(t, callSymbolPatch(t, ctx, srv, args))
	require.NotEmpty(t, first.NextCursor)
	require.Equal(t, 1, first.Patch.ReturnedHunks)
	require.Equal(t, 3, first.Patch.TotalHunks)
	args["cursor"] = first.NextCursor
	args["symbols"] = []string{wide, narrow}
	args["max_bytes"] = 4096
	delete(args, "include_symbols")
	rest := decodeSymbolPatch(t, callSymbolPatch(t, ctx, srv, args))
	require.True(t, rest.Patch.Complete)
	require.Equal(t, 2, rest.Patch.ReturnedHunks)
	args["symbols"] = []string{wide}
	require.True(t, callSymbolPatch(t, ctx, srv, args).IsError, "same union, different selectors")
	args["symbols"] = []string{wide, narrow}
	patchSymbolNode(g, "x.go", "Narrow", 3, 3)
	stale := callSymbolPatch(t, ctx, srv, args)
	require.True(t, stale.IsError, "same union and file content, different ID membership")
	require.Contains(t, toolText(stale), "restart")
	delete(args, "symbols")
	args["cursor"] = plain.NextCursor
	args["include_symbols"] = true
	rest = decodeSymbolPatch(t, callSymbolPatch(t, ctx, srv, args))
	require.True(t, rest.Patch.Complete)
	require.Equal(t, []string{narrow, wide}, rest.Patch.Files[0].Hunks[1].Symbols)
}

func TestReviewPatchSymbolsWireBudget(t *testing.T) {
	const diff = "--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-old\n+new\n"
	g := graph.New()
	seedTestFileMeta(t, g, "", "x.go", "new\n")
	id := patchSymbolNode(g, "x.go", "A, B "+strings.Repeat("x", 1800), 1, 1)
	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
	ctx := guardE2ESession(t, srv, "patch-symbol-wire")
	for i, format := range []string{"json", "gcx", "toon"} {
		t.Run(format, func(t *testing.T) {
			options := map[string]any{"include_symbols": true}
			out := map[string]any{"format": format}
			args := map[string]any{"operation": "patch", "source": map[string]any{"diff": diff}, "options": options, "output": out}
			for j, cap := range []int{8192, 1300} {
				out["max_bytes"] = cap
				res := guardE2ECall(t, srv, ctx, 2+i*2+j, "review", args)
				body := guardResultText(res)
				require.False(t, res.IsError, body)
				require.LessOrEqual(t, len(body), cap)
				require.NotContains(t, body, "next_cursor")
				require.Contains(t, body, "-old")
				require.Contains(t, body, "+new")
				if format == "gcx" {
					meta, err := wire.NewDecoder(strings.NewReader(body)).Header()
					require.NoError(t, err)
					require.Equal(t, "true", meta.Meta["complete"])
					if j == 0 {
						require.Equal(t, "true", meta.Meta["graph_complete"])
						_, section, ok := strings.Cut(body, "\nGCX1 tool=review_patch.symbols ")
						require.True(t, ok, body)
						rows, err := wire.NewDecoder(strings.NewReader("GCX1 tool=review_patch.symbols " + section)).All()
						require.NoError(t, err)
						require.Equal(t, id, rows[0]["symbol"])
						require.Contains(t, body, "hunk_id="+rows[0]["hunk_id"])
					} else {
						require.Equal(t, "false", meta.Meta["graph_complete"])
						require.Contains(t, meta.Meta["graph_reasons"], "annotations_omitted")
						require.NotContains(t, body, "review_patch.symbols")
					}
					continue
				}
				data := []byte(body)
				if format == "toon" {
					doc, err := toon.Decode(data, toon.WithStrictMode(true))
					require.NoError(t, err)
					data, err = json.Marshal(doc)
					require.NoError(t, err)
				}
				var page patchPage
				require.NoError(t, json.Unmarshal(data, &page))
				require.True(t, page.Patch.Complete)
				hunk := page.Patch.Files[0].Hunks[0]
				require.Equal(t, diff, page.Patch.Files[0].Header+hunk.Diff)
				if j == 0 {
					require.True(t, *page.Graph.Complete)
					require.Equal(t, []string{id}, hunk.Symbols)
				} else {
					require.False(t, *page.Graph.Complete)
					require.Contains(t, page.Graph.Reasons, "annotations_omitted")
					require.Nil(t, hunk.Symbols)
				}
			}
		})
	}
}
