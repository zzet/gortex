//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

func TestDedicatedFreshRelationCanonicalTargets(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	stack, _ := dedicatedRelationFixture(t)
	ctx := WithSessionCWD(t.Context(), stack.repoRoot)
	require.NoError(t, os.WriteFile(filepath.Join(stack.repoRoot, "keep.go"), []byte("package repo\nfunc Keeper() { Old() }\nfunc OtherCaller() { CommaDef() }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(stack.repoRoot, "two,defs.go"), []byte("package repo\nfunc CommaDef() {}\n"), 0o644))
	call := func(tool, operation string, target map[string]any) *mcp.CallToolResult {
		t.Helper()
		args := map[string]any{
			"operation": operation, "target": target,
			"options": strictRelationArgs(5 * time.Second), "output": map[string]any{"format": "json"},
		}
		res, err := stack.srv.mcpServer.GetTool(tool).Handler(ctx, makeReq(tool, args))
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(res))
		for _, fields := range []map[string]any{resultFreshness(t, res), res.Meta.AdditionalFields["freshness"].(map[string]any)} {
			require.Equal(t, true, fields["fresh"], resultText(res))
			require.Equal(t, "fresh", fields["graph_freshness"])
			require.NotEqual(t, false, fields["complete"])
		}
		return res
	}
	refs := call("relations", "references", map[string]any{"symbol": "Old"})
	body := resultJSON(t, refs)
	require.Equal(t, "repo/edit.go::Old", body["symbol_id"])
	require.Equal(t, true, body["referenced"])
	require.Contains(t, resultText(refs), "repo/keep.go::Keeper")

	for _, tc := range []struct {
		field string
		value any
		want  []string
	}{
		{"symbol", "Old", []string{"Keeper"}},
		{"symbol", "edit.go::Old", []string{"Keeper"}},
		{"symbols", []any{"Old", "two,defs.go::CommaDef"}, []string{"Keeper", "OtherCaller"}},
		{"file", "repo/two,defs.go", []string{"OtherCaller"}},
	} {
		res := call("change", "impact", map[string]any{tc.field: tc.value})
		require.Equal(t, true, resultJSON(t, res)["complete"], resultText(res))
		for _, caller := range tc.want {
			require.Contains(t, resultText(res), "repo/keep.go::"+caller)
		}
	}
}

func TestDedicatedFreshDirectBindingOwnsArguments(t *testing.T) {
	stack, _ := dedicatedRelationFixture(t)
	ctx := WithSessionCWD(t.Context(), stack.repoRoot)
	handler := stack.srv.wrapToolHandler(stack.srv.handleCheckReferences)
	args := strictRelationArgs(5 * time.Second)
	args["view"] = map[string]any{"kind": "base", "graph_id": stack.graphID}
	args["symbol_id"], args["format"] = "Old", "json"
	req := makeReq("check_references", args)
	// Reusing the same request must resolve the name anew, not retain the
	// previous attempt's ID or lose the caller's BASE selector.
	for _, file := range []string{"edit.go", "moved.go"} {
		if file == "moved.go" {
			require.NoError(t, os.Rename(filepath.Join(stack.repoRoot, "edit.go"), filepath.Join(stack.repoRoot, file)))
		}
		res, err := handler(ctx, req)
		require.NoError(t, err)
		require.Equal(t, "repo/"+file+"::Old", resultJSON(t, res)["symbol_id"])
		require.Equal(t, stack.graphID, resultFreshness(t, res)["graph_id"])
		require.Equal(t, "Old", args["symbol_id"])
		require.Contains(t, args, "view")
	}
}

func TestDedicatedFreshImpactNarrowedWait(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	stack, sibling := multiOwnerRelationFixture(t)
	require.NoError(t, stack.leases.RegisterRepositoryOwner(sibling))
	path := filepath.Join(stack.siblingRoot, "sibling.go")
	require.NoError(t, os.WriteFile(path, []byte("package sibling\n// Old is unrelated here.\nfunc Sibling() {}\n"), 0o644))
	watcher := &multiOwnerRelationWatcher{}
	watcher.paths = map[string]indexer.MutationTierState{path: {Generation: 1, Failed: true}}
	stack.srv.SetWatcher(watcher)
	ctx := markRequestStoreBusy(WithSessionCWD(t.Context(), stack.repoRoot), "sibling/sibling.go")
	markRequestProjectionDeferred(ctx, "sibling/sibling.go", "watcher_unavailable")
	call := func(base bool) *mcp.CallToolResult {
		t.Helper()
		args := map[string]any{
			"operation": "impact", "target": map[string]any{"symbol": "repo/edit.go::Old"},
			"options": strictRelationArgs(5 * time.Second), "output": map[string]any{"format": "json"},
		}
		if base {
			args["view"] = map[string]any{"kind": "base", "graph_id": stack.graphID}
		}
		res, err := stack.srv.mcpServer.GetTool("change").Handler(ctx, makeReq("change", args))
		require.NoError(t, err)
		return res
	}
	base := call(true)
	require.EqualValues(t, 0, resultJSON(t, base)["total_affected"])
	require.Equal(t, true, resultFreshness(t, base)["fresh"])
	require.NotContains(t, resultText(base), "sibling")
	auto := call(false)
	assertToolError(t, auto, graphview.CodeViewBuilding)
	require.Contains(t, resultText(auto), freshReasonPublicationFailed)
}

func TestDedicatedFreshDirectLookupReplacement(t *testing.T) {
	stack, _ := dedicatedRelationFixture(t)
	ctx := WithSessionCWD(t.Context(), stack.repoRoot)
	handler := stack.srv.wrapToolHandler(stack.srv.handleGetCallers)
	call := func(id string) *mcp.CallToolResult {
		t.Helper()
		args := strictRelationArgs(5 * time.Second)
		args["id"], args["format"] = id, "json"
		res, err := handler(ctx, makeReq("get_callers", args))
		require.NoError(t, err)
		return res
	}
	missing := call("Missing")
	require.Equal(t, string(ErrCodeSymbolNotFound), resultJSON(t, missing)["condition"])
	require.NotContains(t, resultJSON(t, missing), "freshness")
	require.NoError(t, os.Mkdir(filepath.Join(stack.repoRoot, "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stack.repoRoot, "nested", "duplicate.go"), []byte("package nested\nfunc Old() {}\n"), 0o644))
	ambiguous := call("Old")
	require.Equal(t, true, resultJSON(t, ambiguous)["ambiguous"])
	require.Contains(t, resultText(ambiguous), "repo/nested/duplicate.go::Old")
	require.NotContains(t, resultJSON(t, ambiguous), "freshness")

	// Even a target still absent after eviction and re-add cannot be
	// reported missing by the attempt that overlapped the rebuild.
	var writeErr error
	freshReadReplaceProbe = sync.OnceFunc(func() { _, writeErr = stack.srv.multiIndexer.IndexRepo("repo") })
	t.Cleanup(func() { freshReadReplaceProbe = nil })
	overlapped := call("Missing")
	require.NoError(t, writeErr)
	assertToolError(t, overlapped, "reindex_in_flight")
	require.NotContains(t, resultText(overlapped), string(ErrCodeSymbolNotFound))
}

// A strict dedicated impact over a lower bound (51 distinct callers over
// the per-tier cap) is current but incomplete: graph freshness stays
// "fresh" while the final fresh bool is false in body and _meta.
func TestDedicatedFreshImpactLowerBoundIsNeverFresh(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	stack, _ := dedicatedRelationFixture(t)
	for i := range 51 {
		name := fmt.Sprintf("caller%02d.go", i)
		body := fmt.Sprintf("package repo\n\nfunc Caller%02d() { Old() }\n", i)
		require.NoError(t, os.WriteFile(filepath.Join(stack.repoRoot, name), []byte(body), 0o644))
	}
	ctx := WithSessionCWD(t.Context(), stack.repoRoot)
	args := map[string]any{
		"operation": "impact", "target": map[string]any{"symbol": "repo/edit.go::Old"},
		"options": strictRelationArgs(5 * time.Second), "output": map[string]any{"format": "json"},
	}
	res, err := stack.srv.mcpServer.GetTool("change").Handler(ctx, makeReq("change", args))
	require.NoError(t, err)
	require.False(t, res.IsError, resultText(res))
	payload := resultJSON(t, res)
	require.Equal(t, false, payload["complete"], resultText(res))
	require.Equal(t, true, payload["lower_bound"], resultText(res))
	freshness, _ := payload["freshness"].(map[string]any)
	require.Equal(t, false, freshness["fresh"], "%v", freshness)
	require.Equal(t, "fresh", freshness["graph_freshness"], "%v", freshness)
	meta, _ := res.Meta.AdditionalFields["freshness"].(map[string]any)
	require.NotNil(t, meta, resultText(res))
	require.Equal(t, false, meta["fresh"], "%v", meta)
}
