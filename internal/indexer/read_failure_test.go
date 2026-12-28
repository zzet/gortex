//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reconcile"
)

var errStoreBusy = errors.New("store busy")

// busyStateStore fails the first read of the repo index state, as a busy
// database does, and answers the later ones.
type busyStateStore struct {
	*store_sqlite.Store
	reads int
}

func (s *busyStateStore) GetRepoIndexState(prefix string) (graph.RepoIndexState, bool, error) {
	s.reads++
	if s.reads == 1 {
		return graph.RepoIndexState{}, false, errStoreBusy
	}
	return s.Store.GetRepoIndexState(prefix)
}

func TestAFailedStateReadKeepsTheStoredFreshnessRow(t *testing.T) {
	for name, versionsApplied := range map[string]bool{"whole root": true, "scoped": false} {
		t.Run(name, func(t *testing.T) {
			store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "s.sqlite"))
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			require.NoError(t, store.SetRepoIndexState(graph.RepoIndexState{
				RepoPrefix: "repo", WorkspaceFP: "stored-fingerprint",
			}))

			idx := New(&busyStateStore{Store: store}, newTestRegistry(), config.Default().Index, zap.NewNop())
			idx.SetRepoPrefix("repo")
			idx.reconcileRepoIndexState(t.Context(), t.TempDir(), versionsApplied)

			state, found, err := store.GetRepoIndexState("repo")
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, "stored-fingerprint", state.WorkspaceFP)
		})
	}
}

type busyShingleStore struct{ graph.Store }

func (busyShingleStore) BulkSetCloneShingles(string, map[string][]uint64) error { return nil }
func (busyShingleStore) DeleteCloneShingles([]string) error                     { return errStoreBusy }

func TestEvictFuncsReturnsAFailedDelete(t *testing.T) {
	index := newIncrementalCloneIndex()
	index.Rebuild(graph.New(), "")
	require.True(t, index.Ready())

	err := index.EvictFuncs(busyShingleStore{graph.New()}, []string{"file.go::old"})
	require.ErrorIs(t, err, errStoreBusy)
}

func TestAFailedCheckoutReadKeepsTheCoordinator(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	root := f.gitRepo("busy-read")
	_, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
	require.NoError(t, err)
	_, err = f.lc.Sweep(ctx)
	require.NoError(t, err)
	f.worktreeOf(root, "busy-read-dependent")
	_, err = f.lc.Sweep(ctx)
	require.NoError(t, err)

	f.lc.coordMu.Lock()
	var checkoutID string
	for id := range f.lc.coordinators {
		checkoutID = id
	}
	f.lc.coordMu.Unlock()
	require.NotEmpty(t, checkoutID, "the premise: the worktree has a coordinator")

	// A cancelled context makes the catalog read fail.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	f.lc.applyCoordinators(cancelled, reconcile.FamilyReport{
		PrimaryGraphID: "primary",
		Checkouts: []reconcile.CheckoutReport{{
			CheckoutID: checkoutID,
			Durable:    true,
			State:      store_sqlite.CheckoutStateReady,
		}},
	})

	assert.True(t, f.lc.hasCoordinator(checkoutID), "the coordinator was stopped")
}

func TestRecordCheckoutDistinguishesMissingAndBrokenGit(t *testing.T) {
	builderIsolateGit(t)
	f := newLifecycleFixture(t)
	defer f.close()

	root := t.TempDir()
	record := func(ctx context.Context) error {
		_, err := f.lc.recordCheckout(ctx, "repo", root, TrackSourceCLI, false)
		return err
	}
	require.NoError(t, record(t.Context()))

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, record(cancelled), context.Canceled)

	// Git can print the same diagnostic for an empty .git as for a plain directory.
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	assert.ErrorIs(t, record(t.Context()), gitstate.ErrInventoryUnavailable)

	// The marker can also be above the directory being tracked.
	root = filepath.Join(root, "nested")
	require.NoError(t, os.Mkdir(root, 0o755))
	assert.ErrorIs(t, record(t.Context()), gitstate.ErrInventoryUnavailable)

	root = t.TempDir()
	writeFile(t, filepath.Join(root, ".git"), "gitdir: missing\n")
	_, err := f.lc.recordCheckout(t.Context(), "repo", root, TrackSourceConfig, true)
	assert.ErrorIs(t, err, gitstate.ErrInventoryUnavailable)
}
