//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReviewPatchSelectsExactIDsFromPackAndDiffContext(t *testing.T) {
	// Identical additions in three functions with the same name. Neither
	// matching names nor deduplicating fragment text can select the right two.
	dir, run, write := initDiffBudgetRepo(t)
	for _, pkg := range []string{"a", "b", "c"} {
		write(pkg+"/log.go", "package "+pkg+"\n\nfunc Log() {\n}\n")
	}
	run("add", ".")
	run("commit", "-m", "base")
	for _, pkg := range []string{"a", "b", "c"} {
		write(pkg+"/log.go", "package "+pkg+"\n\nfunc Log() {\n\tprintln(1)\n}\n")
	}
	srv := indexedSiblingServer(t, dir)
	t.Cleanup(srv.indexer.Close)
	ctx := guardE2ESession(t, srv, "patch-navigation")
	call := func(id int, args map[string]any) map[string]any {
		t.Helper()
		args["output"] = map[string]any{"format": "json"}
		return extractTextResult(t, guardE2ECall(t, srv, ctx, id, "review", args))
	}

	pack := call(2, map[string]any{"operation": "pack", "options": map[string]any{"include_pack": true}})
	var a, b string
	for _, raw := range pack["pack"].(map[string]any)["changed"].([]any) {
		entry := raw.(map[string]any)
		if entry["file"] == "a/log.go" {
			a = entry["id"].(string)
		}
	}
	context := call(3, map[string]any{"operation": "diff_context"})
	for _, raw := range context["files"].([]any) {
		file := raw.(map[string]any)
		if file["file_path"] == "b/log.go" {
			b = file["symbols"].([]any)[0].(map[string]any)["id"].(string)
		}
	}
	require.NotEmpty(t, a)
	require.NotEmpty(t, b)
	page := call(4, map[string]any{
		"operation": "patch",
		"source":    map[string]any{"symbols": []string{b, a, b}},
		"options":   map[string]any{"include_symbols": true},
	})
	patch := page["patch"].(map[string]any)
	require.Equal(t, true, patch["complete"])
	files := patch["files"].([]any)
	require.Len(t, files, 2)
	for i, path := range []string{"a/log.go", "b/log.go"} {
		file := files[i].(map[string]any)
		require.Equal(t, path, file["file"])
		hunks := file["hunks"].([]any)
		require.Len(t, hunks, 1)
		hunk := hunks[0].(map[string]any)
		require.Contains(t, hunk["symbols"], []string{a, b}[i])
		require.Contains(t, hunk["diff"], "+\tprintln(1)")
	}
}
