//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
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
	sourceRoot := filepath.Join(root, "source")
	git := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(ctx, "git", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	git("init", "--quiet", "--initial-branch=main", sourceRoot)
	require.NoError(t, os.WriteFile(filepath.Join(sourceRoot, "main.go"), []byte("package pending\nfunc PublishedOwner() {}\nfunc Caller() { PublishedOwner() }\n"), 0o644))
	git("-C", sourceRoot, "add", "main.go")
	git("-C", sourceRoot, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--quiet", "-m", "Seed owner")
	bare := filepath.Join(root, "pending.git")
	git("clone", "--quiet", "--bare", sourceRoot, bare)
	bare = pathkey.CanonicalExistingRoot(bare)
	targetRoot := filepath.Join(root, "target")
	git("-C", bare, "worktree", "add", "--quiet", targetRoot, "main")
	targetRoot = pathkey.CanonicalExistingRoot(targetRoot)
	targetGitDir := pathkey.CanonicalExistingRoot(filepath.Join(bare, "worktrees", "target"))
	entry := config.RepoEntry{Path: bare, Name: prefix}
	raw, err := json.Marshal(entry)
	require.NoError(t, err)
	rootID := gitstate.SamplePathEvidence(targetRoot).RootIdentity
	adminID := gitstate.SamplePathEvidence(targetGitDir).RootIdentity
	require.NotEmpty(t, rootID)
	require.NotEmpty(t, adminID)
	// Seed the durable startup journal with the real mapping witness. Recovery
	// must keep the fence until the recorded configuration is restored.
	revision := fmt.Sprintf("%x", sha256.Sum256([]byte(string(raw)+"\x00"+rootID+"\x00"+adminID)))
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
	// Configuration is absent at startup, so the recorded target cannot
	// reopen yet and the former shared rows are still present.
	target := store_sqlite.Checkout{
		CheckoutID: "recorded-target", Incarnation: "target-incarnation", FamilyID: familyID,
		RootPath: targetRoot, GitDir: targetGitDir,
		AdminName: "target", HeadRef: "refs/heads/main", State: store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
	}
	require.NoError(t, catalog.UpsertCheckout(ctx, target))
	_, err = catalog.StageBareOwnerTransition(ctx, store_sqlite.BareOwnerObservation{
		Graph: binding, PrimaryEpoch: family.PrimaryEpoch, Publication: publication,
		Source:   store_sqlite.DedicatedBaseOwner{CheckoutID: source.CheckoutID, Incarnation: source.Incarnation},
		Target:   store_sqlite.DedicatedBaseOwner{CheckoutID: target.CheckoutID, Incarnation: target.Incarnation},
		BareRoot: bare, CommonDir: bare, TargetRoot: target.RootPath, TargetGitDir: target.GitDir,
		TargetAdminName: target.AdminName, HeadRef: target.HeadRef, ConfigRevision: revision,
	})
	require.NoError(t, err)
	runtime, err := indexer.NewDedicatedBaseRuntime(f.store, f.srv.lifecycle.ViewLeases())
	require.NoError(t, err)
	require.NoError(t, f.srv.lifecycle.SetDedicatedBaseCleanupRuntime(runtime))
	publisher, err := indexer.NewInitialBasePublisher(f.srv.lifecycle)
	require.NoError(t, err)
	t.Cleanup(publisher.Close)

	pending, err := f.srv.lifecycle.RecoverPublishedBareOwners(ctx)
	require.ErrorContains(t, err, "configuration for pending is absent")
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

	t.Run("three aggregates reopen after publication", func(t *testing.T) {
		require.NoError(t, f.srv.configManager.Global().AddRepo(entry))
		require.NoError(t, f.srv.configManager.Global().Save())

		pending, err := f.srv.lifecycle.RecoverPublishedBareOwners(t.Context())
		require.NoError(t, err)
		require.Empty(t, pending)
		require.Empty(t, f.srv.lifecycle.PendingBareOwnerTransitions())
		completed, found, err := catalog.BareOwnerTransition(t.Context(), graphID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, store_sqlite.BareOwnerComplete, completed.Phase)
		require.NotEmpty(t, completed.MutableReceipt)
		require.Greater(t, completed.NewGenerationID, binding.ActiveGenerationID)
		require.Nil(t, f.store.GetNode(from.ID))
		require.NotEmpty(t, f.store.FindNodesByName("PublishedOwner"))

		want := f.store.Stats()
		contents, err := resource(t.Context(), resourceReq)
		require.NoError(t, err)
		require.Len(t, contents, 1)
		checkCounts(t, contents[0].(mcp.TextResourceContents).Text, want)
		stats, err := tool(t.Context(), makeReq("graph_stats", map[string]any{"format": "json"}))
		require.NoError(t, err)
		require.False(t, stats.IsError, "%+v", stats)
		checkCounts(t, viewResultText(t, stats), want)
		orientation, err := prompt(t.Context(), mcp.GetPromptRequest{})
		require.NoError(t, err)
		require.Contains(t, orientation.Messages[0].Content.(mcp.TextContent).Text,
			fmt.Sprintf("**%d nodes, %d edges**", want.TotalNodes, want.TotalEdges))
	})

}
