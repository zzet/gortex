//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// Given a startup that has parsed repo-a but resolved no reference yet, and
// repo-b, which calls repo-a, still to be loaded, when a symbol is deleted or its
// usages are asked for, then no answer takes it for unused: the real delete is a
// retriable refusal that writes nothing, a dry run says that its count is not
// final, and the empty usage and caller lists are coverage_incomplete. Once the
// references are resolved, and without waiting for semantic enrichment, the used
// symbols are kept for their references and the unused one can be deleted.
func TestStartupWithUnresolvedReferencesTakesNoSymbolForUnused(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "repo-a", "types.go")
	for path, body := range map[string]string{
		"repo-a/go.mod":   "module example.com/a\n\ngo 1.22\n",
		"repo-a/types.go": "package a\n\ntype Used struct{ N int }\n\nfunc Shared() int { return 1 }\n\ntype Unused struct{ N int }\n",
		"repo-a/make.go":  "package a\n\nfunc Make() int { return Used{N: 1}.N }\n",
		"repo-b/go.mod":   "module example.com/b\n\ngo 1.22\n\nrequire example.com/a v1.0.0\n",
		"repo-b/share.go": "package b\n\nimport \"example.com/a\"\n\nfunc Share() int { return a.Shared() }\n",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755))
		writeGapFile(t, filepath.Join(root, path), body)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	// One workspace, so repo-b's import of example.com/a binds to repo-a.
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{
		{Path: filepath.Join(root, "repo-a"), Name: "repo-a", Workspace: "shared"},
		{Path: filepath.Join(root, "repo-b"), Name: "repo-b", Workspace: "shared"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, testRegistry(), search.NewNull(), cm, zap.NewNop())
	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{MultiIndexer: mi, ConfigManager: cm})
	track := func(entry config.RepoEntry) {
		t.Helper()
		_, err := mi.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)
	}
	remove := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{"id": "repo-a/types.go::" + name}
		for key, value := range args {
			req.Params.Arguments.(map[string]any)[key] = value
		}
		res, err := srv.handleSafeDeleteSymbol(t.Context(), req)
		require.NoError(t, err)
		return res
	}
	caveat := func(tool, name string) map[string]any {
		t.Helper()
		out, _ := decodeJSONResult(t, callTool(t, srv, tool, map[string]any{"id": "repo-a/types.go::" + name}))["caveat"].(map[string]any)
		return out
	}
	before, err := os.ReadFile(source)
	require.NoError(t, err)
	unchanged := func() {
		t.Helper()
		now, err := os.ReadFile(source)
		require.NoError(t, err)
		require.Equal(t, string(before), string(now), "nothing may be deleted")
	}
	refused := func(name string, args map[string]any) {
		t.Helper()
		res := remove(name, args)
		unchanged()
		require.True(t, res.IsError)
		text, _ := singleTextContent(res)
		assert.Contains(t, text, `"error_code":"file_view_pending"`)
		assert.Contains(t, text, `"retriable":true`)
		assert.Contains(t, text, `"reason":"references_unresolved"`)
		assert.Contains(t, text, `"phase":"resolve"`)
	}

	entries := cm.Global().ReposSnapshot()
	mi.BeginParallelBatch()
	track(entries[0])
	srv.PublishReadiness("resolve", false, nil)

	for _, name := range []string{"Used", "Shared", "Unused"} {
		refused(name, map[string]any{"dry_run": false})
	}
	refused("Used", map[string]any{"dry_run": false, "propagate": true})
	refused("Used", map[string]any{"dry_run": false, "force": true, "cascade": "apply"})
	plan := decodeJSONResult(t, remove("Used", nil))
	assert.Equal(t, "preview", plan["status"], "no reference is bound yet, or this test shows nothing")
	assert.Equal(t, false, plan["complete"])
	assert.Contains(t, plan["reference_count_note"], "not final")
	for _, tool := range []string{"find_usages", "get_callers"} {
		got := caveat(tool, "Used")
		assert.Equal(t, string(graph.ZeroEdgeCoverageIncomplete), got["class"], tool)
		assert.Contains(t, got["message"], `phase "resolve"`, tool)
	}

	track(entries[1])
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, mi.RunPreEnrichResolve(canceled, nil, nil))
	refused("Shared", map[string]any{"dry_run": false})

	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
	mi.EndBatch()
	srv.PublishReadiness("ready", true, nil)
	require.True(t, mi.RelationsPending(), "semantic enrichment is still open")
	for _, name := range []string{"Used", "Shared"} {
		assert.Equal(t, "rejected_has_references", decodeJSONResult(t, remove(name, map[string]any{"dry_run": false}))["status"], name)
	}
	unchanged()
	assert.NotContains(t, decodeJSONResult(t, remove("Unused", nil)), "reference_count_note")
	assert.Equal(t, string(graph.ZeroEdgeCoverageIncomplete), caveat("find_usages", "Unused")["class"], "the answer is still labelled incomplete")

	mi.CompleteStartupRelations()
	assert.Equal(t, string(graph.ZeroEdgeLikelyUnused), caveat("find_usages", "Unused")["class"])
	require.False(t, remove("Unused", map[string]any{"dry_run": false}).IsError)
	after, err := os.ReadFile(source)
	require.NoError(t, err)
	assert.Equal(t, "package a\n\ntype Used struct{ N int }\n\nfunc Shared() int { return 1 }\n", strings.TrimRight(string(after), "\n")+"\n")
}

func TestStartupWithUnresolvedReferencesRefusesRenameMoveAndInline(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"repo-a/go.mod":   "module example.com/a\n\ngo 1.22\n",
		"repo-a/types.go": "package a\n\nfunc Shared() int { return 1 }\n",
		"repo-b/go.mod":   "module example.com/b\n\ngo 1.22\n\nrequire example.com/a v1.0.0\n",
		"repo-b/share.go": "package b\n\nimport \"example.com/a\"\n\nfunc Share() int { return a.Shared() }\n",
		"repo-a/twice.go": "package a\n\nfunc Twice(n int) int { return n * 2 }\n\nfunc Four() int { return Twice(Twice(1)) }\n",
	}
	for path, body := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755))
		writeGapFile(t, filepath.Join(root, path), body)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{
		{Path: filepath.Join(root, "repo-a"), Name: "repo-a", Workspace: "shared"},
		{Path: filepath.Join(root, "repo-b"), Name: "repo-b", Workspace: "shared"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, testRegistry(), search.NewNull(), cm, zap.NewNop())
	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{MultiIndexer: mi, ConfigManager: cm})
	mi.BeginParallelBatch()
	for _, entry := range cm.Global().ReposSnapshot() {
		_, err := mi.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)
	}
	srv.PublishReadiness("resolve", false, nil)

	calls := []struct {
		tool string
		args map[string]any
	}{
		{"rename_symbol", map[string]any{"new_name": "Renamed"}},
		{"move_symbol", map[string]any{"target_file": "repo-a/sub/moved.go", "target_package": "sub"}},
		{"inline_symbol", map[string]any{}},
		{"inline_symbol", map[string]any{"delete_after": false}},
		{"inline_symbol", map[string]any{"id": "repo-a/twice.go::Twice"}},
	}
	run := func(tool string, args map[string]any, dryRun bool) *mcp.CallToolResult {
		t.Helper()
		full := map[string]any{"id": "repo-a/types.go::Shared", "dry_run": dryRun}
		for key, value := range args {
			full[key] = value
		}
		return callTool(t, srv, tool, full)
	}
	unchanged := func() {
		t.Helper()
		for path, body := range files {
			now, err := os.ReadFile(filepath.Join(root, path))
			require.NoError(t, err)
			require.Equal(t, body, string(now), path)
		}
		require.NoFileExists(t, filepath.Join(root, "repo-a", "sub", "moved.go"))
	}
	for _, call := range calls {
		res := run(call.tool, call.args, false)
		unchanged()
		require.True(t, res.IsError, call.tool)
		text, _ := singleTextContent(res)
		assert.Contains(t, text, `"error_code":"file_view_pending"`, call.tool)
		assert.Contains(t, text, `"reason":"references_unresolved"`, call.tool)
		assert.Contains(t, text, `"phase":"resolve"`, call.tool)
		assert.Contains(t, text, "nothing was changed", call.tool)

		preview := decodeJSONResult(t, run(call.tool, call.args, true))
		assert.Equal(t, false, preview["complete"], call.tool)
		assert.Contains(t, preview["reference_count_note"], "not final", call.tool)
	}
	assert.Equal(t, "refused", decodeJSONResult(t, run("inline_symbol", calls[len(calls)-1].args, true))["status"])

	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
	mi.EndBatch()
	srv.PublishReadiness("ready", true, nil)
	require.True(t, mi.RelationsPending(), "semantic enrichment is still open")

	applied := decodeJSONResult(t, run("rename_symbol", calls[0].args, false))
	assert.Equal(t, "applied", applied["status"], applied)
	assert.NotContains(t, applied, "reference_count_note")
	for path, want := range map[string]string{"repo-a/types.go": "func Renamed()", "repo-b/share.go": "a.Renamed()"} {
		now, err := os.ReadFile(filepath.Join(root, path))
		require.NoError(t, err)
		assert.Contains(t, string(now), want, path)
	}
}
