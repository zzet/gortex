package mcp

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/testutil/bareowner"
)

func TestSharedAggregatesRefusePendingBareOwner(t *testing.T) {
	f := newViewStackWithRepos(t, false)
	ctx := t.Context()
	catalog := f.store.Catalog()
	const prefix = "pending"
	root := t.TempDir()
	bare := filepath.Join(root, "pending.git")
	out, err := exec.CommandContext(ctx, "git", "init", "--bare", "--quiet", bare).CombinedOutput()
	require.NoError(t, err, "%s", out)
	bare = pathkey.CanonicalExistingRoot(bare)
	familyID, graphID := indexer.FamilyIDFor(bare), indexer.GraphIDFor(prefix)
	bareowner.SeedPublished(t, f.store, bare, bare, familyID, graphID, prefix)

	before := f.store.Stats()
	from := &graph.Node{ID: "pending/a.go::A", RepoPrefix: prefix, FilePath: "pending/a.go", Name: "A", Kind: graph.KindFunction}
	to := &graph.Node{ID: "pending/a.go::B", RepoPrefix: prefix, FilePath: "pending/a.go", Name: "B", Kind: graph.KindFunction}
	require.NoError(t, f.store.AddBatchChecked([]*graph.Node{from, to}, []*graph.Edge{
		{From: from.ID, To: to.ID, Kind: graph.EdgeCalls, FilePath: from.FilePath, Line: 1},
	}))
	shared := f.store.Stats()
	require.Equal(t, before.TotalNodes+2, shared.TotalNodes)
	require.Equal(t, before.TotalEdges+1, shared.TotalEdges)
	primary := f.store.RepoStats()["repo"]
	require.Positive(t, primary.TotalNodes)
	require.Less(t, primary.TotalNodes, shared.TotalNodes)
	require.Less(t, primary.TotalEdges, shared.TotalEdges)

	const uri = "gortex://stats"
	resource := f.srv.boundResourceHandler(uri, f.srv.handleResourceStats)
	resourceReq := mcp.ReadResourceRequest{}
	resourceReq.Params.URI = uri
	prompt := f.srv.boundPromptHandler("orientation", f.srv.handlePromptOrientation)
	tool := f.srv.wrapToolHandler(f.srv.handleGraphStats)
	checkCounts := func(t *testing.T, data string, want graph.GraphStats) {
		t.Helper()
		var totals struct {
			Nodes int `json:"total_nodes"`
			Edges int `json:"total_edges"`
		}
		require.NoError(t, json.Unmarshal([]byte(data), &totals))
		require.Equal(t, want.TotalNodes, totals.Nodes)
		require.Equal(t, want.TotalEdges, totals.Edges)
	}

	contents, err := resource(ctx, resourceReq)
	require.NoError(t, err)
	require.Len(t, contents, 1)
	checkCounts(t, contents[0].(mcp.TextResourceContents).Text, shared)
	graphStats, err := tool(ctx, makeReq("graph_stats", map[string]any{"format": "json"}))
	require.NoError(t, err)
	require.False(t, graphStats.IsError, "%+v", graphStats)
	checkCounts(t, viewResultText(t, graphStats), shared)
	orientation, err := prompt(ctx, mcp.GetPromptRequest{})
	require.NoError(t, err)
	require.Contains(t, orientation.Messages[0].Content.(mcp.TextContent).Text,
		fmt.Sprintf("**%d nodes, %d edges**", shared.TotalNodes, shared.TotalEdges))

	family, found, err := catalog.GetRepositoryFamily(ctx, familyID)
	require.NoError(t, err)
	require.True(t, found)
	binding, found, err := catalog.GetDedicatedGraph(ctx, graphID)
	require.NoError(t, err)
	require.True(t, found)
	source, found, err := catalog.GetCheckout(ctx, binding.OwnerCheckoutID)
	require.NoError(t, err)
	require.True(t, found)
	publication, found, err := catalog.DedicatedBasePublication(ctx, graphID)
	require.NoError(t, err)
	require.True(t, found)
	// The catalog records a missing HEAD worktree. Recovery keeps the
	// durable fence in place, including the stale graph's shared rows.
	target := store_sqlite.Checkout{
		CheckoutID: "recorded-target", Incarnation: "target-incarnation", FamilyID: familyID,
		RootPath: filepath.Join(root, "target"), GitDir: filepath.Join(bare, "worktrees", "target"),
		AdminName: "target", HeadRef: "refs/heads/main", State: store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
	}
	require.NoError(t, catalog.UpsertCheckout(ctx, target))
	_, err = catalog.StageBareOwnerTransition(ctx, store_sqlite.BareOwnerObservation{
		Graph: binding, PrimaryEpoch: family.PrimaryEpoch, Publication: publication,
		Source:   store_sqlite.DedicatedBaseOwner{CheckoutID: source.CheckoutID, Incarnation: source.Incarnation},
		Target:   store_sqlite.DedicatedBaseOwner{CheckoutID: target.CheckoutID, Incarnation: target.Incarnation},
		BareRoot: bare, CommonDir: bare, TargetRoot: target.RootPath, TargetGitDir: target.GitDir,
		TargetAdminName: target.AdminName, HeadRef: target.HeadRef, ConfigRevision: "previous-configuration",
	})
	require.NoError(t, err)
	pending, err := f.srv.lifecycle.RecoverPublishedBareOwners(ctx)
	require.Error(t, err)
	require.True(t, pending[prefix])
	fences := f.srv.lifecycle.PendingBareOwnerTransitions()
	require.Len(t, fences, 1)
	require.Equal(t, graphID, fences[0].Graph.GraphID)
	require.Equal(t, shared.TotalNodes, f.store.Stats().TotalNodes)
	require.Equal(t, shared.TotalEdges, f.store.Stats().TotalEdges)

	assertPending := func(t *testing.T, message string) {
		t.Helper()
		require.True(t, strings.Contains(message, string(graphview.CodeViewBuilding)) ||
			strings.Contains(message, string(graphview.CodeCheckoutInaccessible)), "%s", message)
	}
	t.Run("native stats", func(t *testing.T) {
		got, err := resource(t.Context(), resourceReq)
		require.Error(t, err, "shared stats returned fenced counts: %v", got)
		assertPending(t, err.Error())
		require.Empty(t, got)
	})
	t.Run("graph stats", func(t *testing.T) {
		got, err := tool(t.Context(), makeReq("graph_stats", map[string]any{"format": "json"}))
		require.NoError(t, err)
		require.True(t, got.IsError, "shared stats returned fenced counts: %+v", got)
		assertPending(t, viewResultText(t, got))
	})
	t.Run("orientation", func(t *testing.T) {
		got, err := prompt(t.Context(), mcp.GetPromptRequest{})
		require.Error(t, err, "orientation returned fenced counts: %v", got)
		assertPending(t, err.Error())
		require.Nil(t, got)
	})
	t.Run("independent dedicated base", func(t *testing.T) {
		got, err := tool(t.Context(), makeReq("graph_stats", map[string]any{
			"format": "json",
			"view":   map[string]any{"kind": "base", "graph_id": f.graphID},
		}))
		require.NoError(t, err)
		require.False(t, got.IsError, "%+v", got)
		checkCounts(t, viewResultText(t, got), primary)
	})
}
