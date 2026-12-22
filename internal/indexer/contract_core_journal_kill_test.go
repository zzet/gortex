//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/killpoint"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// With the asynchronous contract core installed, a repository's contract
// attachment is built from the core's durable journal (the namespace's input
// header, its boundary receipts and the contract work it owes), not from a
// registry held in memory. That is what lets a startup drop the contracts
// bit early: the contract pass runs ahead of enrichment, and a graceful stop
// settles the bit. These tests kill a process after the cold drain and prove
// that the journal survives the kill and that the next process, with its
// stuck-input repair running, builds the same attachment an uninterrupted
// index does.

const (
	journalKillModeEnv = "GORTEX_TEST_JOURNAL_KILL_MODE"
	journalKillPrefix  = "fixture"
)

// How the helper ends its cold track before it is killed.
const (
	// journalModeGracefulStop drops the contracts bit the way a graceful
	// stop does, then waits to be killed.
	journalModeGracefulStop = "graceful_stop"
	// journalModeContractPass runs the deferred passes, whose contract pass
	// clears the contracts bit ahead of enrichment, then waits to be killed.
	journalModeContractPass = "contract_pass"
	// journalModePublished parks at the publish test point, after the cold
	// drain and before the track accepts the journal.
	journalModePublished = "published"
)

var journalKillFiles = map[string]string{"routes.go": jobRoutes, "consts.go": jobConsts, "helper.go": jobHelper}

// TestHelperJournalKillChild is the helper process: a cold batch track with
// the contract core installed, ended the way its mode says.
func TestHelperJournalKillChild(t *testing.T) {
	mode := os.Getenv(journalKillModeEnv)
	if mode == "" {
		t.Skip("helper process for TestContractCoreJournalSurvivesColdDrainKill")
	}
	logger := retrackKillChildLogger()
	phase := killpoint.ArmFromEnv(logger)
	store, err := store_sqlite.Open(os.Getenv(retrackKillStoreEnv))
	require.NoError(t, err)
	entry := config.RepoEntry{Path: os.Getenv(retrackKillRepoEnv), Name: journalKillPrefix}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, logger)
	mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
	mi.BeginParallelBatch()
	_, err = mi.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)
	switch mode {
	case journalModeGracefulStop:
		require.Equal(t, 1, mi.SettleContractBitsOnGracefulStop())
	case journalModeContractPass:
		mi.RunDeferredPassesAllResult(t.Context())
	default:
		t.Fatalf("the cold track finished without parking at %q", phase)
	}
	work, _ := graph.FindRepoWork(store.RepoWork(journalKillPrefix), graph.RepoWorkDeferredPasses)
	require.False(t, work.HasPass(graph.DeferredPassContracts), "the helper must end with the contracts bit dropped")
	fmt.Fprintln(os.Stderr, retrackKillReadyLine)
	for {
		time.Sleep(time.Hour) // the parent kills the process here
	}
}

func TestContractCoreJournalSurvivesColdDrainKill(t *testing.T) {
	t.Setenv("GORTEX_WARMUP_FULL_RETRACK", "")
	want := contractIDs(coldContracts(t, journalKillFiles))
	require.Contains(t, want, "http::GET::/before", "control: the fixture publishes its route")

	for _, tc := range []struct {
		mode string
		// reparse is whether the restart re-parses the repository: only a
		// kill before the contracts bit is dropped makes it.
		reparse bool
	}{
		{mode: journalModeGracefulStop},
		{mode: journalModeContractPass},
		{mode: journalModePublished, reparse: true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			for name, text := range journalKillFiles {
				writeFile(t, filepath.Join(root, name), text)
			}
			entry := config.RepoEntry{Path: root, Name: journalKillPrefix}
			cm := newTestConfigManager(t)
			cm.Global().ReplaceRepos([]config.RepoEntry{entry})
			path := filepath.Join(t.TempDir(), "store.sqlite")
			env := []string{retrackKillStoreEnv + "=" + path, retrackKillRepoEnv + "=" + root, journalKillModeEnv + "=" + tc.mode}
			ready := retrackKillReadyLine
			if tc.mode == journalModePublished {
				env = append(env, killpoint.EnvVar+"=published")
				ready = killpoint.ParkedMarker("published")
			}
			killChildWhenReady(t, "TestHelperJournalKillChild", ready, env...)

			store, err := store_sqlite.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			work, _ := graph.FindRepoWork(store.RepoWork(journalKillPrefix), graph.RepoWorkDeferredPasses)
			require.Equal(t, tc.reparse, work.HasPass(graph.DeferredPassContracts))

			// What the journal holds after the kill. Once the contracts bit is
			// dropped the journal is all the next process has, so it must hold
			// the namespace's input header, a receipt for every file and the
			// contract work the core owes. Before the track accepts it (the
			// publish point), the bit is still set and the restart re-parses.
			header, found, err := store.ContractInputStateContext(ctx, journalKillPrefix, "")
			require.NoError(t, err)
			stamps, err := store.ContractBoundaryReceiptStampsContext(ctx, journalKillPrefix, "", nil)
			require.NoError(t, err)
			pending, err := store.PendingContractWorkForScopeContext(ctx, journalKillPrefix, "")
			require.NoError(t, err)
			t.Logf("after the kill: header found=%v accepted=%v, %d receipts, %d pending work items",
				found, header.Accepted, len(stamps), len(pending))
			headerLeftPending := found && !header.Accepted
			if !tc.reparse {
				require.True(t, found, "the kill lost the namespace's input header")
				for name := range journalKillFiles {
					_, ok := stamps[journalKillPrefix+"/"+name]
					require.True(t, ok, "the kill lost the receipt of %s", name)
				}
				require.NotEmpty(t, pending, "the kill lost the contract work the core owes")
			}

			// The next process, wired as the daemon wires it: the analysis
			// coordinator, the core runtime announcing to it, and the repair.
			core, logs := observer.New(zap.InfoLevel)
			logger := zap.New(core)
			mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, logger)
			t.Cleanup(func() { _ = mi.Close(context.Background()) })
			options := ContractFollowupCaptureOptions{Context: ctx, Store: store,
				Materializer: &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: graphview.NewLeaseManager()},
				MultiIndexer: mi, Registry: mi.registry, Config: config.Default().Index, Logger: logger,
				Yield: func(ctx context.Context) error { return ctx.Err() }}
			var repair atomic.Pointer[ContractStuckRepair]
			capture := options
			capture.SuspectStuck = func(repo string, paths []string) { repair.Load().Suspect(repo, paths) }
			c, err := NewContractAnalysisCoordinator(ContractAnalysisCoordinatorOptions{Store: store, Leases: options.Materializer.Leases,
				Registry: options.Registry, Config: options.Config, Logger: logger, Capture: NewContractFollowupSourceCapture(capture),
				Inputs: NewContractPrimaryInputCapture(options.Materializer), Yield: options.Yield})
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, c.Close()) })
			mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{Published: c.Published})
			_, err = mi.ReconcileRepoCtx(ctx, entry, store.LoadFileMtimes(journalKillPrefix))
			require.NoError(t, err)
			route, reason := reconcileRoute(t, logs)
			if tc.reparse {
				assert.Equal(t, "full_retrack", route)
				assert.Equal(t, "deferred_contracts", reason)
			} else {
				assert.NotEqual(t, "full_retrack", route, "the restart re-parsed: the journal is not what builds the attachment")
			}
			r, err := NewContractStuckRepair(ContractStuckRepairOptions{Store: store, MultiIndexer: mi, Baseline: options,
				Coordinator: c, Logger: logger, Period: contractRepairTestPeriod})
			require.NoError(t, err)
			repair.Store(r)
			t.Cleanup(r.Close)

			attachCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			scheduleUntilAttached(t, attachCtx, c, options.Materializer, []string{journalKillPrefix}, journalKillPrefix)
			assert.Equal(t, want, contractIDs(publishedFixtureContracts(t, options)),
				"the attachment built after the kill differs from an uninterrupted one")

			// Healed: nothing the killed process left stays in flight.
			header, _, err = store.ContractInputStateContext(ctx, journalKillPrefix, "")
			require.NoError(t, err)
			assert.True(t, header.Accepted, "the namespace's input header is still pending")
			stamps, err = store.ContractBoundaryReceiptStampsContext(ctx, journalKillPrefix, "", nil)
			require.NoError(t, err)
			for name := range journalKillFiles {
				assert.True(t, stamps[journalKillPrefix+"/"+name].Accepted, "the receipt of %s is still unaccepted", name)
			}
			assert.Empty(t, store.OpenContractCoreWindows(journalKillPrefix), "a core-write window is still open")
			headerRepaired := false
			for _, entry := range logs.FilterMessage("contract stuck repair").All() {
				fields := entry.ContextMap()
				t.Logf("repair: kind=%v outcome=%v paths=%v", fields["kind"], fields["outcome"], fields["paths"])
				headerRepaired = headerRepaired || fields["kind"] == viewmetrics.ContractRepairPendingHeader && fields["outcome"] == "repaired"
			}
			if headerLeftPending && !tc.reparse {
				assert.True(t, headerRepaired, "the header the kill left pending was accepted, but not by the stuck repair")
			}
		})
	}
}
