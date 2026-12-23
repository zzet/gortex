package indexer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

// The ordinary test proves repair/publication correctness with fresh hang bounds
// for baseline repair and accepted analysis. The opt-in performance caller keeps
// the original shared five-second consumer budget across both operations.
func testContractProjectedConsumerPublishesMixedAcceptedAttachment(t *testing.T, budget time.Duration, perOperation bool) {
	t.Helper()
	setupBudget := 5 * time.Second
	if perOperation {
		setupBudget = budget
	}
	setupCtx, cancelSetup := context.WithTimeout(t.Context(), setupBudget)
	defer cancelSetup()
	idx, store := newSQLiteIndexer(t)
	idx.SetRepoPrefix("fixture")
	root := t.TempDir()
	src := generatedParserTestSource("\nTS_PUBLIC const TSLanguage *tree_sitter_demo(void) { return &language; }\n")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "src"), 0o755))
	writeFile(t, filepath.Join(root, "src", "parser.c"), string(src))
	writeFile(t, filepath.Join(root, "routes.go"), "package fixture\nfunc register(router *Router) { router.GET(\"/with-generated-parser\", serve) }\nfunc serve() {}\n")
	backend, err := newPrimaryContractCoreStorageBackend(setupCtx, store, "fixture")
	require.NoError(t, err)
	idx.contractCoreInputs, err = newContractCoreInputJournal(setupCtx, backend)
	require.NoError(t, err)
	result, err := idx.IndexCtx(setupCtx, root)
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	file := store.GetNode("fixture/src/parser.c")
	require.NotNil(t, file)
	require.Equal(t, true, file.Meta[generatedParserProjectionMetaKey])
	mi := NewMultiIndexer(store, idx.registry, search.NewNull(), nil, zap.NewNop())
	mi.repos["fixture"] = &RepoMetadata{RepoPrefix: "fixture", RootPath: root}
	mi.indexers["fixture"] = idx
	leases := graphview.NewLeaseManager()
	registration, err := leases.RegisterRawRepositoryOwnerPrepared(graphview.RawRepositoryOwner{RepoPrefix: "fixture", RootIdentity: root, Incarnation: t.Name()}, nil)
	require.NoError(t, err)
	_, err = leases.CaptureInitialRawRepositorySource(setupCtx, registration, "accepted-projected-core")
	require.NoError(t, err)
	mi.SetOutputGenerationAuthority(NewOutputGenerationAuthority(leases))
	materializer := &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases}
	// Keep asynchronous baseline ownership independent of an ordinary phase's
	// context; cancel it before coordinator/job cleanup even on assertion failure.
	cancelSetup()
	runtimeCtx, cancelRuntime := context.WithCancel(t.Context())
	if !perOperation {
		cancelRuntime()
		runtimeCtx, cancelRuntime = context.WithTimeout(t.Context(), budget)
	}
	defer cancelRuntime()
	ctx, cancel := context.WithTimeout(runtimeCtx, budget)
	defer cancel()
	var admission sync.Mutex
	var jobs sync.WaitGroup
	options := ContractFollowupCaptureOptions{Context: runtimeCtx, Store: store, Materializer: materializer, MultiIndexer: mi, Registry: idx.registry, Config: idx.config, Logger: zap.NewNop(), Yield: func(ctx context.Context) error { return ctx.Err() }, BaselineAdmissionMu: &admission, BaselineJobs: &jobs}
	coordinator, err := NewContractAnalysisCoordinator(ContractAnalysisCoordinatorOptions{Store: store, Leases: leases, Registry: idx.registry, Config: idx.config, Capture: NewContractFollowupSourceCapture(options), ReconcileBaseline: NewContractBaselineReconciler(options), Yield: options.Yield})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, coordinator.Close()); jobs.Wait() })
	mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{Published: coordinator.Published})
	pending, err := materializer.CaptureContractInputs(ctx, nil, "fixture", "")
	require.NoError(t, err)
	require.False(t, pending.State.Accepted)
	scheduled, status := scheduleAndWait(t, ctx, coordinator, []string{"fixture"}, "fixture", pending)
	require.Equal(t, ContractDeferred, scheduled.Result)
	require.Equal(t, ContractActorInputsStale, status.Result, "the baseline's Published resolves the pending promise")
	baselineDone := make(chan struct{})
	go func() { jobs.Wait(); close(baselineDone) }()
	select {
	case <-baselineDone:
	case <-ctx.Done():
		t.Fatalf("baseline repair join: %v; actor status: %+v", ctx.Err(), coordinator.Status(scheduled.Actor))
	}
	accepted, err := materializer.CaptureContractInputs(ctx, nil, "fixture", "")
	require.NoError(t, err)
	require.True(t, accepted.State.Accepted)
	stored, known, err := store.ContractBoundaryReceiptContext(ctx, "fixture", "", "fixture/src/parser.c")
	require.NoError(t, err)
	require.True(t, known)
	require.NotNil(t, stored)
	require.True(t, stored.Accepted)
	var receipt contractBoundaryReceipt
	require.NoError(t, json.Unmarshal(stored.Payload, &receipt))
	require.Equal(t, contractInputHash(src), receipt.Source)
	require.NotEmpty(t, receipt.ProducedInputs[contractBoundaryLookupKey("fixture", "symbol_name", "tree_sitter_demo")])
	require.Equal(t, true, store.GetNode("fixture/src/parser.c").Meta[generatedParserProjectionMetaKey], "repair must retain the actual accepted core projection")

	// The accepted analysis has its own correctness hang bound in ordinary CI.
	// Performance mode deliberately retains the original shared consumer deadline.
	if perOperation {
		cancel()
		ctx, cancel = context.WithTimeout(runtimeCtx, budget)
		defer cancel()
	}
	// The capture must recognize the actual accepted projected receipt
	// policy: the job publishes.
	_, status = scheduleAndWait(t, ctx, coordinator, []string{"fixture"}, "fixture", accepted)
	require.Equal(t, ContractActorPublished, status.Result)
	analysis, openErr := materializer.OpenContractAnalysisForInputs(ctx, nil, accepted)
	require.NoError(t, openErr)
	contracts, readErr := analysis.NodesByKindsContext(ctx, []graph.NodeKind{graph.KindContract})
	require.NoError(t, readErr)
	var ids []string
	for _, contract := range contracts {
		ids = append(ids, contract.ID)
	}
	require.Contains(t, ids, "http::GET::/with-generated-parser")
	require.NoError(t, analysis.Validate(ctx))
	analysis.Close()
	require.NotNil(t, store.GetNode("fixture/src/parser.c::tree_sitter_demo"), "selected public declaration evidence remains in the core")
}
