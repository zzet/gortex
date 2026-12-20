package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

func moveCompanionInput(t *testing.T, f *contractConsumerFixture, fingerprint string) {
	t.Helper()
	old := f.states["b"]
	next := old
	next.InputFingerprint = fingerprint
	require.NoError(t, f.store.BeginContractInputMutationContext(t.Context(), &old, next, nil))
	require.NoError(t, f.store.AcceptContractInputMutationContext(t.Context(), next))
	f.states["b"] = next
}

func recoveryLinkedView(t *testing.T, f *contractConsumerFixture) *graphview.RepoView {
	t.Helper()
	graphID := indexer.GraphIDFor("repo")
	worktreeRoot := filepath.Join(f.root, "linked")
	require.NoError(t, os.MkdirAll(worktreeRoot, 0o755))
	seedViewCatalog(t, f.store, graphID, filepath.Join(f.root, "repo"), worktreeRoot)
	generation, handle, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: graphID, CheckoutID: viewTestWorktree, LayerID: "recovery-core", GenerationKind: "commit", TreeOID: "recovery-tree", CreatedAt: 1000})
	require.NoError(t, err)
	state := graph.ContractInputState{RepoPrefix: "repo", CheckoutID: viewTestWorktree, InputVersion: "boundary-v1", InputFingerprint: "linked-stable", Accepted: true}
	require.NoError(t, handle.SetContractInputStateWithWorkContext(t.Context(), nil, state, nil))
	handle.AddBatch([]*graph.Node{{ID: "repo/handler.go", Name: "handler.go", Kind: graph.KindFile, FilePath: "repo/handler.go", RepoPrefix: "repo"}, {ID: "repo/handler.go::Handle", Name: "SelectedLinkedHandler", Kind: graph.KindFunction, FilePath: "repo/handler.go", RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "project"}}, nil)
	require.NoError(t, handle.SetFileMasks([]store_sqlite.FileMask{{RepoPrefix: "repo", FilePath: "repo/handler.go", Mode: store_sqlite.OwnershipReplace}}))
	require.NoError(t, f.store.PublishPayloadGeneration(t.Context(), generation, 2000))
	dirty, payload, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: graphID, CheckoutID: viewTestWorktree, LayerID: "recovery-dirty", GenerationKind: "dirty", BaseGenerationID: generation, TreeOID: "recovery-tree", CreatedAt: 3000})
	require.NoError(t, err)
	require.NoError(t, payload.SetContractInputStateWithWorkContext(t.Context(), &state, state, nil))
	require.NoError(t, f.store.PublishPayloadGeneration(t.Context(), dirty, 4000))
	routeViewCheckout(t, f.store, graphID, generation, dirty, store_sqlite.RouteActive)
	selected, err := f.srv.materializer.MaterializeCheckout(t.Context(), viewTestWorktree)
	require.NoError(t, err)
	t.Cleanup(selected.Close)
	require.True(t, selected.ComposesBaseCorpus())
	return selected
}
