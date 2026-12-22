//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"go.uber.org/zap"
)

func TestContractPendingHeaderReconstructionResumesAfterBusyLane(t *testing.T) {
	for _, mode := range []string{"release", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			const repo, tail, fileCount = "fixture", "zz_tail.go", 65
			files := map[string]string{"routes.go": jobRoutes, tail: jobConsts}
			for i := range fileCount - len(files) {
				files[fmt.Sprintf("file%02d.go", i)] = fmt.Sprintf("package fixture\nconst Value%d = %d\n", i, i)
			}
			synctest.Test(t, func(t *testing.T) {
				// Build the fixture with the bubble's t: its store, indexer and
				// lanes must all belong to the bubble (see reopenStoreInBubble).
				job := newContractJobFixture(t, files)
				job.saveHeld(tail, "package fixture\nconst RoutePath = \"/repair-retry\"\n")
				require.Empty(t, job.store.OpenContractCoreWindows(repo))
				lane := job.mi.existingRepositoryMutationCoordinator(repo)
				require.NotNil(t, lane)

				readHeader := func() graph.ContractInputState {
					t.Helper()
					state, found, err := job.store.ContractInputStateContext(t.Context(), repo, "")
					require.NoError(t, err)
					require.True(t, found)
					return state
				}
				input := readHeader()
				require.False(t, input.Accepted)
				before := job.epoch.Load()
				published := make(chan *RepositoryLaneTenure, 1)
				hooks := *job.mi.contractCoreRuntime.Load()
				previous := hooks.Published
				hooks.Published = func(ctx context.Context, prefix, checkout string) {
					select {
					case published <- lane.laneStatus(repo, time.Now()).Holder:
					default:
					}
					previous(ctx, prefix, checkout)
				}
				job.mi.SetContractCoreRuntime(hooks)

				ctx, cancel := context.WithCancel(t.Context())
				lastFile, resume := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(resume) })
				options := job.options
				visits := 0
				options.Yield = func(ctx context.Context) error {
					visits++
					// The first 64-file write has completed before this call.
					if visits == fileCount {
						close(lastFile)
						select {
						case <-resume:
						case <-ctx.Done():
						}
					}
					return ctx.Err()
				}
				repair := &ContractStuckRepair{
					options: ContractStuckRepairOptions{Store: job.store, MultiIndexer: job.mi, Baseline: options, Logger: zap.NewNop()},
					period:  contractRepairTestPeriod,
					ctx:     ctx,
				}
				state := &contractRepoRepair{repo: repo, pendingKey: input.InputVersion + "\x00" + input.InputFingerprint, pendingSince: time.Now().Add(-2 * contractRepairTestPeriod)}
				done := make(chan struct{})
				go func() {
					defer close(done)
					repair.pass(state)
				}()
				defer func() {
					cancel()
					unblock()
					<-done
					// Detach the drained WaitGroup from this bubble before the
					// fixture closes the same coordinator outside of it.
					drain, cancelDrain := context.WithTimeout(t.Context(), 2*contractRepairLanePoll)
					defer cancelDrain()
					require.NoError(t, lane.wait(drain))
				}()
				select {
				case <-lastFile:
				case <-done:
					t.Fatal("repair returned before reconstructing the second chunk")
				}
				pending := readHeader()
				require.False(t, pending.Accepted)
				require.NotEqual(t, input.InputFingerprint, pending.InputFingerprint)
				release, ok := lane.tryExclusive(OutputEntryContractRepair)
				require.True(t, ok, "first chunk kept admission into second-chunk reconstruction")
				release = sync.OnceFunc(release)
				defer release()
				unblock()
				synctest.Wait()
				select {
				case <-done:
					t.Fatal("repair abandoned the second write on temporary contention")
				default:
				}
				require.Equal(t, pending, readHeader())
				require.True(t, job.mi.contractBaselineActive(repo))
				require.Equal(t, fileCount, visits)
				if mode == "cancel" {
					cancel()
					synctest.Wait()
					select {
					case <-done:
					default:
						t.Fatal("cancelled repair did not join while another writer owned the lane")
					}
					require.Equal(t, pending, readHeader())
					require.Equal(t, before, job.epoch.Load())
					return
				}

				release()
				require.True(t, job.mi.batchMutationGate.TryLock(), "waiting repair retained batch read admission")
				job.mi.batchMutationGate.Unlock()
				select {
				case <-done:
				case <-time.After(2 * contractRepairLanePoll):
					t.Fatal("repair did not resume the unexecuted write after the lane was returned")
				}
				final := readHeader()
				require.True(t, final.Accepted)
				require.Equal(t, pending.InputVersion, final.InputVersion)
				require.Equal(t, fileCount, visits, "repair replayed an already reconstructed chunk")
				require.Equal(t, before+1, job.epoch.Load())
				select {
				case holder := <-published:
					require.NotNil(t, holder)
					require.Equal(t, string(OutputEntryContractBaseline), holder.Kind)
				default:
					t.Fatal("accepted repair did not announce the header under its final lane")
				}
			})
		})
	}
}
