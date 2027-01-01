//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReviewPatchFacadeDiscoveryAndCompare(t *testing.T) {
	dir, fileA, fileB, fileC := siblingDiffGitRepo(t)
	srv := indexedSiblingServer(t, dir)
	t.Cleanup(srv.indexer.Close)
	ctx := guardE2ESession(t, srv, "patch-compare")
	capability := extractTextResult(t, guardE2ECall(t, srv, ctx, 2, "capabilities", map[string]any{
		"domain": "review", "operation": "patch", "detail": "schema",
	}))
	require.Equal(t, "read", capability["effect"])
	schema := capability["input_schema"].(map[string]any)
	example := capability["request_shape"].(map[string]any)
	require.NoError(t, validateFacadeSchema(schema, example, "$"))
	result := guardE2ECall(t, srv, ctx, 3, "review", example)
	text := guardResultText(result)
	require.False(t, result.IsError, text)
	for _, want := range []string{"GCX1", fileA, fileB, "@@", "x := 1", "y := 2"} {
		require.Contains(t, text, want)
	}

	// A second compare spelling exercises the public base_ref envelope and
	// explicit zero. Losing either one returns the wrong diff on this clean HEAD.
	args := map[string]any{
		"operation": "patch",
		"source":    map[string]any{"scope": "compare", "head": "HEAD"},
		"options": map[string]any{
			"base_ref": "base-ref", "paths": []string{"**/*.go"}, "exclude_paths": []string{fileC}, "context_lines": 0,
		},
		"output": map[string]any{"format": "json", "max_bytes": 10000},
	}
	require.NoError(t, validateFacadeSchema(schema, args, "$"))
	page := extractTextResult(t, guardE2ECall(t, srv, ctx, 4, "review", args))
	files := page["patch"].(map[string]any)["files"].([]any)
	require.Len(t, files, 2)
	for i, path := range []string{fileA, fileB} {
		file := files[i].(map[string]any)
		require.Equal(t, path, file["file"])
		hunk := file["hunks"].([]any)[0].(map[string]any)
		require.Contains(t, hunk["diff"], "@@ -4 +4,2 @@")
	}
	for _, field := range []string{"paths", "exclude_paths", "hunk_ids"} {
		args["options"] = map[string]any{field: []any{1}}
		require.Error(t, validateFacadeSchema(schema, args, "$"), "%s must describe string items", field)
	}
}

func TestReviewPatchFacadePastedDiff(t *testing.T) {
	srv, _ := setupTestServer(t) // No Git repository; neither selected file exists on disk.
	ctx := guardE2ESession(t, srv, "patch-paste")
	srv.NoteSessionClient("patch-paste", "claude-code", "1.0")
	const (
		anchors   = "src/semantic/anchors.rs"
		interpret = "src/semantic/interpret.rs"
		first     = "@@ -72,2 +72,2 @@ fn anchors()\n-    validate(answer)?;\n+    check(answer)?;  \n     Ok(answer)\n"
		second    = "@@ -48 +48 @@ fn interpret()\n-    read(input)\n+    parse(input)\n"
	)
	header := func(file string) string {
		return "diff --git a/" + file + " b/" + file + "\n--- a/" + file + "\n+++ b/" + file + "\n"
	}
	diff := header(anchors) + first + header("other.txt") + "@@ -1 +1 @@\n-omit me\n+unrelated\n" + header(interpret) + second
	options := map[string]any{"paths": []string{"**/semantic/anchors.rs", "**/semantic/interpret.rs"}, "max_tokens": 5000}
	args := map[string]any{"operation": "patch", "source": map[string]any{"diff": diff}, "options": options}
	result := guardE2ECall(t, srv, ctx, 2, "review", args)
	compact := guardResultText(result)
	require.False(t, result.IsError, compact)
	for _, want := range []string{"GCX1", "complete=true", anchors, interpret, "@@ -72,2 +72,2 @@", "@@ -48 +48 @@", "-    validate(answer)?;", "+    check(answer)?;", "-    read(input)", "+    parse(input)"} {
		require.Contains(t, compact, want)
	}
	require.NotContains(t, compact, "other.txt")
	require.NotContains(t, compact, "unrelated")
	require.NotContains(t, compact, "next_cursor=")

	args["output"] = map[string]any{"format": "json"}
	page := extractTextResult(t, guardE2ECall(t, srv, ctx, 3, "review", args))
	require.NotEmpty(t, page["changeset_id"])
	require.Contains(t, compact, page["changeset_id"])
	require.Equal(t, "not_requested", page["graph"].(map[string]any)["status"])
	require.NotContains(t, page, "verdict")
	require.NotContains(t, page, "next_cursor")
	patch := page["patch"].(map[string]any)
	require.Equal(t, true, patch["complete"])
	for _, count := range []string{"total_files", "returned_files", "total_hunks", "returned_hunks"} {
		require.Equal(t, float64(2), patch[count], count)
	}
	files := patch["files"].([]any)
	require.Len(t, files, 2)
	var selectedID string
	for i, want := range []struct {
		file, diff   string
		start, count int
	}{{anchors, first, 72, 2}, {interpret, second, 48, 1}} {
		file := files[i].(map[string]any)
		require.Equal(t, want.file, file["file"])
		require.Equal(t, header(want.file), file["header"])
		hunks := file["hunks"].([]any)
		require.Len(t, hunks, 1)
		hunk := hunks[0].(map[string]any)
		require.Equal(t, want.diff, hunk["diff"])
		for _, side := range []string{"old", "new"} {
			require.Equal(t, map[string]any{"start": float64(want.start), "count": float64(want.count)}, hunk[side])
		}
		selectedID = hunk["hunk_id"].(string)
		require.NotEmpty(t, selectedID)
		require.Contains(t, compact, selectedID)
	}

	options["hunk_ids"] = []string{selectedID}
	replay := extractTextResult(t, guardE2ECall(t, srv, ctx, 4, "review", args))
	require.Equal(t, page["changeset_id"], replay["changeset_id"])
	require.Equal(t, files[1:], replay["patch"].(map[string]any)["files"])

	options["context_lines"] = 0
	invalid := guardE2ECall(t, srv, ctx, 5, "review", args)
	require.True(t, invalid.IsError, "explicit zero is still a context override on a pasted diff")
	require.Contains(t, strings.ToLower(guardResultText(invalid)), "context")
}
