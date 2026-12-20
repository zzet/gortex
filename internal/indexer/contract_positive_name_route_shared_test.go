package indexer

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer/source"
	"go.uber.org/zap"
)

func (w *contractLinkedWorktree) positiveBuild(t *testing.T, kind string, base int64, view *graphview.RepoView, changed ...string) int64 {
	t.Helper()
	target, err := source.NewFilesystemSource(w.root)
	require.NoError(t, err)
	defer func() { require.NoError(t, target.Close()) }()
	changes := make([]LayerPathChange, len(changed))
	for i, path := range changed {
		changes[i] = LayerPathChange{Path: path, Kind: LayerPathModified}
	}
	generation, _, err := w.builder.Build(t.Context(), BuildRequest{Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: w.graphID, LayerID: "positive-route-chain", CheckoutID: contractLinkedCheckout, GenerationKind: kind, BaseGenerationID: base, TreeOID: "tree-linked", ProvenanceCommitOID: "commit-linked", CreatedAt: time.Now().UnixNano()}, Base: commitLayerBase{Reader: view.Reader, cloneSources: view.GenerationSources()}, Target: target, Changes: changes, RootPath: w.root, RepoPrefix: "fixture", WorkspaceID: "fixture", ProjectID: "fixture"})
	require.NoError(t, err)
	return generation
}
func (w *contractLinkedWorktree) cachedPositiveJob(t *testing.T, view *graphview.RepoView, cache **contractDeltaCache) ContractFollowupReport {
	t.Helper()
	ctx := t.Context()
	options := w.f.options
	inputs, err := options.Materializer.CaptureContractInputs(ctx, view, "fixture", contractLinkedCheckout)
	require.NoError(t, err)
	require.True(t, inputs.State.Accepted)
	snapshot, targets, err := NewContractFollowupCapture(options)(ctx, view, inputs, "fixture", contractLinkedCheckout)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	snapshot.Work = targets[0].Work
	session, err := newContractDeltaSession(*cache, snapshot, options.Config)
	require.NoError(t, err)
	_, payload, err := options.Store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: "positive-contract-job", LayerID: fmt.Sprint(time.Now().UnixNano()), GenerationKind: "contract_analysis", CreatedAt: time.Now().UnixNano()})
	require.NoError(t, err)
	report, err := RunContractFollowup(ctx, ContractFollowupRequest{RebuildReason: ContractFollowupUnknownInterval, Snapshot: snapshot, Payload: payload, Catalog: targets[0].Catalog, Registry: options.Registry, Config: options.Config, RepoConfigs: snapshot.RepoConfigs, Leases: options.Materializer.Leases, Logger: zap.NewNop(), Yield: options.Yield, PublishedEpoch: w.f.epoch.Load, WaitPublished: w.f.waitPublished, delta: session})
	*cache = session.cache
	require.NoError(t, err)
	require.True(t, report.Published)
	require.NotNil(t, *cache)
	require.True(t, (*cache).complete)
	return report
}
