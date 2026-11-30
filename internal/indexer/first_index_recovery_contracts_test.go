package indexer

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"go.uber.org/zap"
)

func completedColdContractSnapshot(t *testing.T, mi *MultiIndexer, store *store_sqlite.Store, root string) map[string]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	leases := graphview.NewLeaseManager()
	registration, err := leases.RegisterRawRepositoryOwnerPrepared(graphview.RawRepositoryOwner{RepoPrefix: "repo", RootIdentity: root, Incarnation: t.Name()}, nil)
	require.NoError(t, err)
	_, err = leases.CaptureInitialRawRepositorySource(ctx, registration, "recovered-source")
	require.NoError(t, err)
	mi.SetOutputGenerationAuthority(NewOutputGenerationAuthority(leases))
	idx := mi.indexers["repo"]
	materializer := &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases}
	var admission sync.Mutex
	var jobs sync.WaitGroup
	options := ContractFollowupCaptureOptions{Context: ctx, Store: store, Materializer: materializer, MultiIndexer: mi, Registry: idx.registry, Config: idx.config, Logger: zap.NewNop(), Yield: func(ctx context.Context) error { return ctx.Err() }, BaselineAdmissionMu: &admission, BaselineJobs: &jobs}
	coordinator, err := NewContractAnalysisCoordinator(ContractAnalysisCoordinatorOptions{Store: store, Leases: leases, Registry: idx.registry, Config: idx.config, Capture: NewContractFollowupSourceCapture(options), Inputs: NewContractPrimaryInputCapture(materializer), ReconcileBaseline: NewContractBaselineReconciler(options), Yield: options.Yield})
	require.NoError(t, err)
	defer coordinator.Close()
	inputs := scheduleUntilAttached(t, ctx, coordinator, materializer, []string{"repo"}, "repo")
	analysis, err := materializer.OpenContractAnalysisForInputs(ctx, nil, inputs)
	require.NoError(t, err)
	defer analysis.Close()
	nodes, err := analysis.NodesByKindsContext(ctx, []graph.NodeKind{graph.KindContract})
	require.NoError(t, err)
	require.NotEmpty(t, nodes, "the resumed async worker must materialize actual contracts")
	snapshot := make(map[string]string, len(nodes))
	for _, node := range nodes {
		encoded, err := json.Marshal(node)
		require.NoError(t, err)
		snapshot[node.ID] = string(encoded)
	}
	require.NoError(t, analysis.Validate(ctx))
	if extractor, ok := idx.registry.GetByLanguage("python"); ok {
		if spy, ok := extractor.(*diskBulkCountingExtractor); ok {
			spy.mu.Lock()
			require.Empty(t, spy.paths, "accepted recovery inputs must also avoid baseline language extraction in the async worker")
			spy.mu.Unlock()
		}
	}
	return snapshot
}
