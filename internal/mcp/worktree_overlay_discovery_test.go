//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

func TestAutomaticWorktreeReadAndDiscoveryShareTheReadyView(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	const (
		repo      = "repo"
		relPath   = "probe/overlay_only_813.go"
		graphPath = repo + "/" + relPath
		name      = "OverlayOnlyAmber813"
		source    = "package probe\n\nfunc " + name + "() string { return \"only in the linked checkout\" }\n"
	)
	f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(_ *indexer.CheckoutLifecycle, root string) {
		target := filepath.Join(root, filepath.FromSlash(relPath))
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte(source), 0o644))
		checkoutMutationGit(t, root, "add", "--", relPath)
		require.Equal(t, "A\t"+relPath, checkoutMutationGit(t, root, "diff", "--cached", "--name-status", "--", relPath))
	})
	_, err := os.Stat(filepath.Join(f.primary, filepath.FromSlash(relPath)))
	require.ErrorIs(t, err, fs.ErrNotExist)

	linked := WithSessionCWD(guardE2ESession(t, f.srv, "overlay-discovery-linked"), f.worktree)
	primary := WithSessionCWD(guardE2ESession(t, f.srv, "overlay-discovery-primary"), f.primary)
	rpcID := 1
	call := func(t *testing.T, ctx context.Context, tool string, args map[string]any) *mcplib.CallToolResult {
		t.Helper()
		rpcID++
		args["format"] = "json"
		result := guardE2ECall(t, f.srv, ctx, rpcID, tool, args)
		require.False(t, result.IsError, "%s: %s", tool, toolResultText(result))
		return result
	}
	explain := func(ctx context.Context, root string) indexer.ViewBinding {
		t.Helper()
		result := call(t, ctx, "explain_view", map[string]any{"path": root})
		var binding indexer.ViewBinding
		require.NoError(t, json.Unmarshal([]byte(toolResultText(result)), &binding))
		require.True(t, binding.Matched)
		require.True(t, pathkey.EqualPaths(root, binding.RootPath), "explained root: %q", binding.RootPath)
		require.Equal(t, repo, binding.RepoPrefix)
		require.NotEmpty(t, binding.GraphID)
		return binding
	}

	before := explain(linked, f.worktree)
	require.Equal(t, f.checkoutID, before.CheckoutID)
	require.Equal(t, string(store_sqlite.CheckoutModeAutomatic), before.EffectiveMode)
	require.True(t, before.Composed, "%+v", before)
	require.NotNil(t, before.Route)
	require.True(t, before.Route.Ready)
	require.Positive(t, before.Route.CommitGenerationID)
	require.Positive(t, before.Route.DirtyGenerationID)

	strictCall := func(t *testing.T, tool string, args map[string]any) *mcplib.CallToolResult {
		t.Helper()
		args["require_exact"] = true
		args["require_fresh"] = true
		args["wait_deadline"] = time.Now().Add(10 * time.Second).UTC().Format(time.RFC3339)
		result := call(t, linked, tool, args)
		rider := metaFreshness(t, result)
		require.Equal(t, true, rider["exact"], "%s: %+v", tool, rider)
		require.Equal(t, true, rider["fresh"], "%s: %+v", tool, rider)
		require.Equal(t, before.CheckoutID, rider["checkout_id"])
		require.Equal(t, before.GraphID, rider["graph_id"])
		require.NotContains(t, rider, "fallback_reason")
		return result
	}

	// The ordinary read proves the current bytes directly. It does not pin a
	// graph generation, even when the automatic checkout is ready.
	raw := strictCall(t, "read_file", map[string]any{"path": graphPath})
	require.Equal(t, source, readFileContent(t, raw))
	require.Equal(t, "file", metaFreshness(t, raw)["freshness_scope"])

	// Requiring the syntax graph selects the existing graph-bound read path.
	// Compare its pinned generation with the two discovery replies.
	bound := strictCall(t, "read_file", map[string]any{
		"path": graphPath, "required_capabilities": []string{string(graphview.CapSyntaxGraph)},
	})
	require.Equal(t, source, readFileContent(t, bound))
	boundRider := metaFreshness(t, bound)
	require.NotEmpty(t, boundRider["view_fingerprint"])
	checkStack := func(t *testing.T, result *mcplib.CallToolResult) {
		t.Helper()
		rider := metaFreshness(t, result)
		require.Equal(t, float64(before.Route.RouteEpoch), rider["route_epoch"])
		require.Equal(t, float64(before.Route.CommitGenerationID), rider["commit_generation_id"])
		require.Equal(t, float64(before.Route.DirtyGenerationID), rider["dirty_generation_id"])
		require.Equal(t, boundRider["view_fingerprint"], rider["view_fingerprint"])
	}
	checkStack(t, bound)

	type symbolHit struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		FilePath   string `json:"file_path"`
		RepoPrefix string `json:"repo_prefix"`
	}
	decodeSymbols := func(t *testing.T, result *mcplib.CallToolResult) []symbolHit {
		t.Helper()
		var payload struct {
			Results   []symbolHit `json:"results"`
			Truncated *bool       `json:"truncated"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolResultText(result)), &payload))
		require.NotNil(t, payload.Truncated)
		require.False(t, *payload.Truncated)
		return payload.Results
	}
	wantedSymbol := symbolHit{ID: graphPath + "::" + name, Name: name, FilePath: graphPath, RepoPrefix: repo}
	t.Run("symbol_discovery", func(t *testing.T) {
		result := strictCall(t, "search_symbols", map[string]any{
			"query": name, "repo": repo, "assist": "off", "limit": 8,
		})
		checkStack(t, result)
		require.Contains(t, decodeSymbols(t, result), wantedSymbol, "expected the typed linked declaration")
	})
	t.Run("file_discovery", func(t *testing.T) {
		result := strictCall(t, "find_files", map[string]any{"glob": relPath, "repo": repo, "limit": 8})
		checkStack(t, result)
		var payload struct {
			Files     []fileHit `json:"files"`
			Truncated *bool     `json:"truncated"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolResultText(result)), &payload))
		require.NotNil(t, payload.Truncated)
		require.False(t, *payload.Truncated)
		require.Len(t, payload.Files, 1, "expected the exact linked file")
		file := payload.Files[0]
		require.Equal(t, repo, file.Repo)
		require.Equal(t, graphPath, file.ID)
		require.True(t, pathkey.EqualPaths(relPath, file.Path), "file path: %q", file.Path)
	})

	after := explain(linked, f.worktree)
	require.Equal(t, before.CheckoutID, after.CheckoutID)
	require.Equal(t, before.Route, after.Route, "the discovery sequence must have one stable route")

	canonical := explain(primary, f.primary)
	require.False(t, canonical.Composed)
	require.Equal(t, before.FamilyID, canonical.FamilyID)
	require.Equal(t, before.PrimaryGraphID, canonical.GraphID)
	baseCall := func(tool string, args map[string]any) *mcplib.CallToolResult {
		t.Helper()
		// The dedicated base supports exact selection without a fresh-view wait.
		args["view"] = map[string]any{"kind": "base", "graph_id": canonical.GraphID}
		args["require_exact"] = true
		args["repo"] = repo
		result := call(t, primary, tool, args)
		rider := metaFreshness(t, result)
		require.Equal(t, true, rider["exact"])
		require.Equal(t, canonical.GraphID, rider["graph_id"])
		return result
	}
	old := baseCall("search_symbols", map[string]any{"query": "Old", "assist": "off", "limit": 8})
	require.Contains(t, decodeSymbols(t, old), symbolHit{
		ID: "repo/edit.go::Old", Name: "Old", FilePath: "repo/edit.go", RepoPrefix: repo,
	})
	missing := baseCall("search_symbols", map[string]any{"query": name, "assist": "off", "limit": 8})
	require.False(t, slices.ContainsFunc(decodeSymbols(t, missing), func(hit symbolHit) bool {
		return hit.ID == wantedSymbol.ID || hit.Name == name || hit.FilePath == graphPath
	}), "linked declaration escaped into the primary view")
	missingFile := decodeJSONResult(t, baseCall("find_files", map[string]any{"glob": relPath, "limit": 8}))
	require.Equal(t, false, missingFile["truncated"])
	require.Equal(t, float64(0), missingFile["count"])
}
