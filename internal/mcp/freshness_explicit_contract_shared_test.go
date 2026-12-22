package mcp

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

type explicitTierWatcher struct {
	watchedTierFixture
	enabled bool
}

func (w *explicitTierWatcher) TierAuthority(prefix string) bool { return w.enabled && prefix == "repo" }

func explicitFreshnessFixture(t *testing.T) (*Server, context.Context, func()) {
	t.Helper()
	stack := newViewStackWithRepos(t, false)
	require.NoError(t, stack.leases.RegisterRepositoryOwner(viewTestOwner()))
	authority := indexer.NewOutputGenerationAuthority(stack.leases)
	mutate := func() {
		t.Helper()
		receipt, err := authority.Begin(t.Context(), indexer.OutputEntryWatcherDirScan, indexer.OutputMutationTarget{
			Kind: indexer.OutputGenerationLegacy, OwnerKey: "root:" + stack.repoRoot, RepoPrefix: "repo", RootPath: stack.repoRoot,
		})
		require.NoError(t, err)
		stack.store.AddNode(viewRepoNode("repo/target.go::Target", "Target", graph.KindFunction, "repo/target.go", 1))
		require.NoError(t, receipt.Complete())
	}
	mutate()
	stack.srv.multiIndexer.CompleteStartupRelations()
	stack.srv.SetWatcher(&explicitTierWatcher{enabled: true})
	ctx := withRequestView(t.Context(), &requestView{reader: newBaseGraphReader(stack.store, "repo"), baseNarrowed: true})
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"require_fresh": true}
	ctx, release := stack.srv.captureExplicitFreshness(ctx, req)
	require.NotNil(t, release)
	t.Cleanup(release)
	return stack.srv, ctx, mutate
}
