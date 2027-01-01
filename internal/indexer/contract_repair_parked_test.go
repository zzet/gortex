package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// parkedContractFixture is a tracked repository whose edits a test can park.
type parkedContractFixture struct {
	*contractJobFixture
	t       *testing.T
	watcher *Watcher
	idx     *Indexer
}

func newParkedContractFixture(t *testing.T) *parkedContractFixture {
	t.Helper()
	job := newRouteConstantFixture(t)
	// The fixture's baseline leaves namespace-wide work; a published job consumes it.
	initial, err := job.job(nil, nil)
	require.NoError(t, err)
	require.True(t, initial.Published)
	job.mi.ResetBatch()
	mw, err := NewMultiWatcher(job.mi, map[string]config.WatchConfig{"fixture": {Enabled: true, DebounceMs: 5}}, zap.NewNop())
	require.NoError(t, err)
	return &parkedContractFixture{contractJobFixture: job, t: t, watcher: mw.watchers["fixture"], idx: job.mi.GetIndexer("fixture")}
}

func (f *parkedContractFixture) header() graph.ContractInputState {
	f.t.Helper()
	state, found, err := f.store.ContractInputStateContext(f.t.Context(), "fixture", "")
	require.NoError(f.t, err)
	require.True(f.t, found)
	return state
}

func (f *parkedContractFixture) mutate(fn func() error) {
	f.t.Helper()
	require.NoError(f.t, f.idx.coordinateRepositoryMutation(f.t.Context(), OutputEntryWatcherPatchGraph, fn))
}

// park saves name and gives the lane back before its relations are caught up.
func (f *parkedContractFixture) park(name, text string) {
	f.t.Helper()
	path := filepath.Join(f.root, name)
	require.NoError(f.t, os.WriteFile(path, []byte(text), 0600))
	hold := &catchupHold{began: time.Now(), budget: time.Nanosecond, forceAfter: time.Hour,
		newer: func(string, uint64) bool { return false }, landing: &catchupLanding{watcher: f.watcher, path: path}}
	f.mutate(func() error {
		mode := f.watcher.pointRelationsMode(path, 0, nil)
		mode.hold = hold
		_, err := f.mi.incrementalReindexRepoRawMode("fixture", []string{path}, mode)
		return err
	})
	require.True(f.t, f.idx.catchup.parked())
}

func (f *parkedContractFixture) finish() {
	f.t.Helper()
	f.mutate(func() error { f.idx.finishParkedCatchup(); return nil })
	require.False(f.t, f.idx.catchup.parked())
}

// A header left pending by a parked edit is not stuck: the repair may not
// certify the repository's inputs while their relations are parked.
func TestStuckRepairLeavesTheHeaderOfAParkedCatchup(t *testing.T) {
	f := newParkedContractFixture(t)
	f.park("consts.go", "package fixture\nconst RoutePath = \"/after\"\n")
	pending := f.header()
	require.False(t, pending.Accepted)

	repaired := repairCount("pending_header")
	r, err := NewContractStuckRepair(ContractStuckRepairOptions{Store: f.store, MultiIndexer: f.mi, Baseline: f.options, Period: 50 * time.Millisecond})
	require.NoError(t, err)
	t.Cleanup(r.Close)
	// The header helper makes fatal assertions. Poll on the test goroutine
	// so no query can leave a callback running during fixture teardown.
	const pollInterval = 10 * time.Millisecond
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(pollInterval) {
		require.Equal(t, pending, f.header(), "the repair rewrote the header of parked relations")
	}
	require.Equal(t, repaired, repairCount("pending_header"))

	f.finish()
	deadline := time.Now().Add(20 * time.Second)
	for !f.header().Accepted {
		require.True(t, time.Now().Before(deadline), "the header was not accepted after parked relations caught up")
		time.Sleep(pollInterval)
	}
}

// An edit can park between a baseline's writes without moving the inputs it
// reconstructs. The baseline then accepts the header only once the relations
// are caught up.
func TestContractBaselineAcceptsAfterTheParkedCatchup(t *testing.T) {
	f := newParkedContractFixture(t)
	f.saveHeld("consts.go", "package fixture\nconst RoutePath = \"/held\"\n") // leaves the header pending
	require.False(t, f.header().Accepted)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	parked := make(chan struct{})
	calls, done := 0, make(chan error, 1)
	go func() {
		done <- reconcilePrimaryContractBaselineWithAdmission(ctx, f.options, "fixture", func(write func(OutputMutationEntry) error) error {
			calls++
			if calls == 3 { // the census, one chunk of receipts, then the accept
				close(parked)
				for !f.idx.catchup.parked() {
					time.Sleep(time.Millisecond)
				}
			}
			return f.mi.withRepositoryMutationLanesFor(ctx, OutputEntryContractBaseline, []string{"fixture"}, func() error {
				return write(OutputEntryContractBaseline)
			})
		}, nil)
	}()
	select {
	case <-parked:
	case err := <-done:
		t.Fatalf("the baseline ended after %d writes: %v", calls, err)
	}
	before := f.header()
	require.False(t, before.Accepted)
	f.park("helper.go", jobHelper+"\n// only a comment\n")
	require.Equal(t, before, f.header(), "precondition: the edit does not move the inputs")
	select {
	case err := <-done:
		t.Fatalf("the baseline ended while the relations are parked: %v, accepted %t", err, f.header().Accepted)
	case <-time.After(500 * time.Millisecond):
	}
	require.False(t, f.header().Accepted)

	f.finish()
	require.NoError(t, <-done)
	require.True(t, f.header().Accepted)
}

// A pass that completes everything of its own while another file's relations
// are parked may not accept the header: its accept would also take the parked
// file's settled receipt and declare the unfinished relations final.
func TestAnotherPassLeavesTheHeaderOfAParkedCatchup(t *testing.T) {
	for _, tc := range []struct {
		name string
		pass func(f *parkedContractFixture, body func() error) error
	}{
		{"repository lane", func(f *parkedContractFixture, body func() error) error {
			return f.idx.coordinateRepositoryMutation(f.t.Context(), OutputEntryWatcherPatchGraph, body)
		}},
		{"stable lane binding", func(f *parkedContractFixture, body func() error) error {
			return f.mi.withRepositoryOutputGenerationSource(f.t.Context(), "fixture", OutputEntryRepositoryReconcileLane,
				func(func(*OutputSourceContent)) error { return body() })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newParkedContractFixture(t)
			f.park("consts.go", "package fixture\nconst RoutePath = \"/after\"\n")
			require.False(t, f.header().Accepted)

			own := func() *graph.ContractBoundaryReceipt {
				rows, err := f.store.ContractBoundaryReceiptsForPathsContext(t.Context(), "fixture", "", []string{"fixture/routes.go"})
				require.NoError(t, err)
				require.NotNil(t, rows["fixture/routes.go"])
				return rows["fixture/routes.go"]
			}
			before := own()
			other := filepath.Join(f.root, "routes.go")
			require.NoError(t, os.WriteFile(other, []byte(jobRoutes+"\nconst OtherPath = \"/other\"\n"), 0600))
			require.NoError(t, tc.pass(f, func() error {
				_, _, _, err := f.idx.incrementalReindexPathsWithReceiptMode(f.root, []string{other}, incrementalPathMode{})
				return err
			}))
			require.True(t, f.idx.catchup.parked(), "precondition: the pass leaves the other file parked")
			require.NotEqual(t, before, own(), "precondition: the pass wrote receipts of its own")
			require.Empty(t, f.store.OpenContractCoreWindows("fixture"), "precondition: every core write ended")
			require.False(t, f.header().Accepted, "the parked file's relations were declared final")

			require.NoError(t, f.idx.ReresolveFileScoped(other)) // a pass without receipts
			require.True(t, f.idx.catchup.parked())
			require.False(t, f.header().Accepted, "the parked file's relations were declared final")

			f.finish()
			require.True(t, f.header().Accepted)
		})
	}
}
