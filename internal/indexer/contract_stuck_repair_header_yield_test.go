//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"go.uber.org/zap"
)

func TestContractPendingHeaderReconstructionReleasesRepositoryLane(t *testing.T) {
	const repo = "fixture"
	job := newRouteConstantFixture(t)
	job.saveHeld("consts.go", "package fixture\nconst RoutePath = \"/awaiting-repair\"\n")
	require.Empty(t, job.store.OpenContractCoreWindows(repo))
	initial, found, err := job.store.ContractInputStateContext(t.Context(), repo, "")
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, initial.Accepted)

	job.mi.mu.RLock()
	idx := job.mi.indexers[repo]
	job.mi.mu.RUnlock()
	require.NotNil(t, idx)
	watcher, err := NewWatcher(idx, config.WatchConfig{Enabled: true, Paths: []string{job.root}}, zap.NewNop())
	require.NoError(t, err)
	watcher.degradedNoFsnotify = true
	t.Cleanup(func() { require.NoError(t, watcher.Stop()) })

	entered, proceed := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(proceed) })
	options := job.options
	announce := sync.OnceFunc(func() { close(entered) })
	options.Yield = func(ctx context.Context) error {
		announce()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-proceed:
			return ctx.Err()
		}
	}
	repair := &ContractStuckRepair{
		options: ContractStuckRepairOptions{
			Store: job.store, MultiIndexer: job.mi, Baseline: options, Logger: zap.NewNop(),
		},
		ctx: t.Context(), period: contractRepairTestPeriod,
	}
	state := &contractRepoRepair{
		repo: repo, pendingKey: initial.InputVersion + "\x00" + initial.InputFingerprint,
		pendingSince: time.Now().Add(-2 * contractRepairTestPeriod),
	}
	repairDone := make(chan struct{})
	t.Cleanup(func() {
		unblock()
		select {
		case <-repairDone:
		case <-time.After(5 * time.Second):
			t.Error("repair did not join after its reconstruction barrier opened")
		}
	})
	// Drive one production pass on a known eligible pending header. No periodic
	// worker can retry it while the competing edit is being checked.
	go func() {
		defer close(repairDone)
		repair.pass(state)
	}()
	select {
	case <-entered:
	case <-repairDone:
		t.Fatal("repair returned before reaching baseline reconstruction")
	case <-time.After(5 * time.Second):
		t.Fatal("repair did not reach baseline reconstruction")
	}
	require.True(t, job.mi.contractBaselineActive(repo))
	parked, found, err := job.store.ContractInputStateContext(t.Context(), repo, "")
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, parked.Accepted)

	lane := job.mi.existingRepositoryMutationCoordinator(repo)
	require.NotNil(t, lane)
	require.Nil(t, lane.laneStatus(repo, time.Now()).Holder,
		"pending-header source reconstruction must release the repository lane")
	require.True(t, job.mi.batchMutationGate.TryLock(),
		"pending-header source reconstruction retained the repair's batch read admission")
	job.mi.batchMutationGate.Unlock()

	path := filepath.Join(job.root, "consts.go")
	writeFile(t, path, "package fixture\nconst RoutePath = \"/foreground-edit\"\nfunc ForegroundProof() {}\n")
	future := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(path, future, future))
	ticket, err := watcher.EnqueueToolMutation(t.Context(), path)
	require.NoError(t, err)
	require.NotNil(t, ticket)
	result := awaitMutationSetTicket(t, ticket)
	require.NoError(t, result.Err)
	require.True(t, result.Reindexed)
	require.Equal(t, ticket.Generation, result.RequestedGeneration)
	require.Equal(t, ticket.Generation, result.AppliedGeneration)
	require.NotNil(t, job.store.GetNode("fixture/consts.go::ForegroundProof"))
	foreground, found, err := job.store.ContractInputStateContext(t.Context(), repo, "")
	require.NoError(t, err)
	require.True(t, found)
	require.NotEqual(t, parked.InputFingerprint, foreground.InputFingerprint,
		"the competing edit must change the pending reconstruction's input identity")
	foregroundRow, found, err := job.store.ContractBoundaryReceiptContext(t.Context(), repo, "", "fixture/consts.go")
	require.NoError(t, err)
	require.True(t, found)
	require.NotNil(t, foregroundRow)
	require.Empty(t, job.store.OpenContractCoreWindows(repo))
	published := job.epoch.Load()

	unblock()
	select {
	case <-repairDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the superseded reconstruction did not settle")
	}
	final, found, err := job.store.ContractInputStateContext(t.Context(), repo, "")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, foreground, final, "the older reconstruction replaced the edit's header")
	finalRow, found, err := job.store.ContractBoundaryReceiptContext(t.Context(), repo, "", "fixture/consts.go")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, foregroundRow, finalRow, "the older reconstruction replaced the edit's row")
	require.Equal(t, published, job.epoch.Load(), "the older reconstruction announced an accepted header")
	require.Empty(t, job.store.OpenContractCoreWindows(repo))
	require.False(t, job.mi.contractBaselineActive(repo))
}
