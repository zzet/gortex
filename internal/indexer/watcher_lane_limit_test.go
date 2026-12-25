//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
)

// laneLimitFixture is a repository with contracts on branch main, whose index
// a new base can copy, beside a branch feature that changes one file.
type laneLimitFixture struct {
	*contractJobFixture
	git     func(...string) string
	watcher *Watcher
	refs    *GitWatcher
	idx     *Indexer
	builder *SparseGenerationBuilder
	changed []string
}

func newLaneLimitFixture(t *testing.T) *laneLimitFixture {
	t.Helper()
	// Its accepted baseline leaves work for the whole repository, as in a
	// daemon that nobody has asked about contracts yet.
	job := newRouteConstantFixture(t)
	job.mi.ResetBatch()
	mw, err := NewMultiWatcher(job.mi, map[string]config.WatchConfig{"fixture": {Enabled: true, DebounceMs: 5}}, zap.NewNop())
	require.NoError(t, err)
	f := &laneLimitFixture{
		contractJobFixture: job,
		git:                gitInFixture(t, job.root),
		watcher:            mw.watchers["fixture"],
		idx:                job.mi.GetIndexer("fixture"),
		builder:            &SparseGenerationBuilder{Store: job.store, Registry: job.mi.registry, Config: config.Default().Index, Logger: zap.NewNop()},
		changed:            []string{filepath.Join(job.root, "consts.go")},
	}
	f.builder.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
	f.git("init", "-q", "-b", "main")
	f.git("add", "-A")
	f.git("-c", "commit.gpgsign=false", "commit", "-qm", "main")
	f.git("checkout", "-q", "-b", "feature")
	writeFile(t, f.changed[0], "package fixture\nconst RoutePath = \"/feature\"\n")
	f.git("-c", "commit.gpgsign=false", "commit", "-qam", "feature")
	f.git("checkout", "-q", "main")
	f.refs, err = NewGitWatcher(job.root, f.idx, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.refs.Stop() })
	require.NoError(t, f.refs.finalizeReconcile(t.Context(), f.git("rev-parse", "HEAD")))
	copies, reason := f.copyPlan()
	require.True(t, copies, "precondition, the index of main can be copied: %s", reason)
	return f
}

// copyPlan is the choice a new base of the checked-out commit makes.
func (f *laneLimitFixture) copyPlan() (bool, string) {
	f.t.Helper()
	empty, err := f.store.AtManagedGeneration(1)
	require.NoError(f.t, err)
	copies, _, reason := f.builder.claimedBaseCopyPlan(f.t.Context(), empty, f.root, "fixture",
		f.git("rev-parse", "HEAD^{tree}"), f.builder.extractorVersionsFingerprint(), true, "")
	return copies, reason
}

// switchBranch checks out feature and runs the watcher's batch for it, with
// limit on its wait for the lane. atLastStep runs once, before the last step of
// the batch, when its files are written.
func (f *laneLimitFixture) switchBranch(limit time.Duration, atLastStep func(limitEnds time.Time)) error {
	f.t.Helper()
	var limitEnds time.Time
	f.watcher.mutationLaneWaitFn = func() time.Duration {
		limitEnds = time.Now().Add(limit)
		return limit
	}
	var once sync.Once
	f.idx.incrementalCatchupHook = func(kind string, _ []string) {
		if kind == "derived" {
			once.Do(func() { atLastStep(limitEnds) })
		}
	}
	f.git("checkout", "-q", "feature")
	_, err := f.watcher.reindexStormPaths(f.changed)
	return err
}

func sleepPast(limitEnds time.Time) { time.Sleep(time.Until(limitEnds) + 50*time.Millisecond) }

// A batch that waited long for a busy lane finishes its work after the limit
// of that wait. Its contract inputs are accepted all the same, so the base of
// the new branch copies the index instead of reading the repository again.
func TestBranchSwitchCopiesTheIndexAfterALongWaitForTheLane(t *testing.T) {
	f := newLaneLimitFixture(t)
	first := f.switchBranch(2*time.Second, sleepPast)
	// The watcher runs a batch that failed again, which finds nothing to
	// write; then the move of HEAD is recorded.
	_, err := f.watcher.reindexStormPaths(f.changed)
	require.NoError(t, err)
	f.refs.reconcile("test")
	require.Equal(t, f.git("rev-parse", "HEAD"), f.refs.lastSHA)

	copies, reason := f.copyPlan()
	require.True(t, copies, "the new base reads the repository again: %s", reason)
	require.NoError(t, first, "the batch finished its work")
}

// A stop of the watcher ends a batch that is at work, whether or not the limit
// of its wait has passed: no further file is written, nothing is accepted.
func TestStopEndsABatchAtWork(t *testing.T) {
	for name, tc := range map[string]struct {
		limit time.Duration
		wait  func(time.Time)
	}{
		"within the limit of the wait": {limit: time.Hour, wait: func(time.Time) {}},
		"past the limit of the wait":   {limit: 2 * time.Second, wait: sleepPast},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLaneLimitFixture(t)
			err := f.switchBranch(tc.limit, func(limitEnds time.Time) {
				tc.wait(limitEnds)
				journal := f.idx.contractCoreInputs
				require.NoError(t, journal.begin(nil), "the work outlives the limit of the wait")
				close(f.watcher.done)
				select {
				case <-journal.ctx.Done():
				case <-time.After(5 * time.Second):
					t.Error("the stop did not reach the batch")
				}
				require.ErrorIs(t, journal.begin(nil), context.Canceled, "each file asks this before its first write")
			})
			require.ErrorIs(t, err, context.Canceled)
			state, found, err := f.store.ContractInputStateContext(context.Background(), "fixture", "")
			require.NoError(t, err)
			require.True(t, found)
			require.False(t, state.Accepted)
		})
	}
}

// The wait itself keeps its limit: a batch behind a lane that stays busy gives
// up without having written anything.
func TestABatchGivesUpItsWaitForABusyLane(t *testing.T) {
	f := newLaneLimitFixture(t)
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- f.idx.coordinateRepositoryMutation(context.Background(), OutputEntryWatcherPatchGraph, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	err := f.switchBranch(50*time.Millisecond, func(time.Time) { t.Error("the batch ran beside the lane's holder") })
	close(release)
	require.NoError(t, <-done)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	f.git("checkout", "-q", "main")
	copies, reason := f.copyPlan()
	require.True(t, copies, "the index of main is untouched: %s", reason)
}
