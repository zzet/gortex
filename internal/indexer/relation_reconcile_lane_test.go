//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/resolver"
)

// Queue behind a held lane so the test chooses which callers share a pass.
func queueRelationLaneCall(t *testing.T, c *repositoryMutationCoordinator, call func() (*IndexResult, error)) <-chan repositoryMutationOutcome {
	t.Helper()
	before := c.stats().RequestedGeneration
	done := make(chan repositoryMutationOutcome, 1)
	go func() {
		result, err := call()
		done <- repositoryMutationOutcome{result: result, err: err}
	}()
	waitForRepositoryMutationStats(t, c, func(s repositoryMutationCoordinatorStats) bool {
		return s.RequestedGeneration > before
	})
	return done
}

func TestRelationReconcileSameTimeEditAndDeletion(t *testing.T) {
	idx, _, root := newAuthorityTestIndexer(t, nil)
	lane := idx.repositoryMutations()
	main := filepath.Join(root, "main.go")
	gone := filepath.Join(root, "gone.go")
	require.NoError(t, os.WriteFile(gone, []byte("package main\nfunc Gone() {}\n"), 0o644))
	seed, err := idx.IncrementalReindexPaths(root, nil)
	require.NoError(t, err)
	require.NotNil(t, idx.graph.GetNode("authority-repo/gone.go::Gone"))
	info, err := os.Stat(main)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(main, []byte("package main\n\nfunc World() {}\n"), 0o644))
	require.NoError(t, os.Chtimes(main, info.ModTime(), info.ModTime()))
	require.False(t, idx.IsStale("main.go"))
	require.NoError(t, os.Remove(gone))

	result, err := lane.reconcileRelations(t.Context(), []string{"main.go", "gone.go"}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.DeletedFileCount)
	require.Nil(t, idx.graph.GetNode("authority-repo/gone.go::Gone"))
	require.Nil(t, idx.graph.GetNode("authority-repo/main.go::Hello"))
	require.NotNil(t, idx.graph.GetNode("authority-repo/main.go::World"))

	whole, err := lane.reconcileRelations(t.Context(), nil, nil)
	require.NoError(t, err)
	require.True(t, whole.CountsCached)
	require.Equal(t, seed.NodeCount, whole.NodeCount)
	require.Equal(t, seed.EdgeCount, whole.EdgeCount)
	recount, err := idx.IncrementalReindexPaths(root, nil)
	require.NoError(t, err)
	require.False(t, recount.CountsCached)
	require.Less(t, recount.NodeCount, whole.NodeCount)
}

func TestRelationReconcileMixedFullPassKeepsForcedFileAndRecounts(t *testing.T) {
	idx, _, root := newAuthorityTestIndexer(t, nil)
	lane := idx.repositoryMutations()
	main := filepath.Join(root, "main.go")
	info, err := os.Stat(main)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(main, []byte("package main\nfunc Changed() {}\nfunc Extra() {}\n"), 0o644))
	require.NoError(t, os.Chtimes(main, info.ModTime(), info.ModTime()))
	require.False(t, idx.IsStale("main.go"))

	var reader, ordinary <-chan repositoryMutationOutcome
	require.NoError(t, lane.runExclusive(t.Context(), func() error {
		ordinary = queueRelationLaneCall(t, lane, func() (*IndexResult, error) {
			return lane.reconcile(t.Context(), nil)
		})
		reader = queueRelationLaneCall(t, lane, func() (*IndexResult, error) {
			return lane.reconcileRelations(t.Context(), []string{"main.go"}, nil)
		})
		return nil
	}))
	a, b := <-ordinary, <-reader
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.Same(t, a.result, b.result)
	require.False(t, a.result.CountsCached)
	require.NotNil(t, idx.graph.GetNode("authority-repo/main.go::Extra"))
	require.Nil(t, idx.graph.GetNode("authority-repo/main.go::Hello"))
}

func TestRelationReconcileQueuedCancellationRespectsSharedDemand(t *testing.T) {
	for _, joined := range []string{"none", "reader", "durable"} {
		t.Run(joined, func(t *testing.T) {
			idx, authority, root := newAuthorityTestIndexer(t, nil)
			lane := idx.repositoryMutations()
			require.NoError(t, os.WriteFile(filepath.Join(root, "fresh.go"), []byte("package main\nfunc Fresh() {}\n"), 0o644))
			before := authority.Stats().Issued
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var other <-chan repositoryMutationOutcome
			require.NoError(t, lane.runExclusive(t.Context(), func() error {
				reader := queueRelationLaneCall(t, lane, func() (*IndexResult, error) {
					return lane.reconcileRelations(ctx, nil, nil)
				})
				switch joined {
				case "reader":
					other = queueRelationLaneCall(t, lane, func() (*IndexResult, error) { return lane.reconcileRelations(t.Context(), nil, nil) })
				case "durable":
					other = queueRelationLaneCall(t, lane, func() (*IndexResult, error) { return lane.reconcile(t.Context(), nil) })
				}
				cancel()
				require.ErrorIs(t, (<-reader).err, context.Canceled)
				return nil
			}))
			require.NoError(t, lane.wait(t.Context()))
			if other == nil {
				require.Equal(t, before, authority.Stats().Issued)
				require.Nil(t, idx.graph.GetNode("authority-repo/fresh.go::Fresh"))
			} else {
				require.NoError(t, (<-other).err)
				require.NotNil(t, idx.graph.GetNode("authority-repo/fresh.go::Fresh"))
			}
		})
	}
}

// Cancel while the full walk is comparing disk and graph, before evictions.
type cancelOnRelationInventory struct {
	*graph.Graph
	cancel context.CancelFunc
}

func (g *cancelOnRelationInventory) FileMetasForRepo(prefix string) ([]graph.FileMetaRow, error) {
	rows, err := g.Graph.FileMetasForRepo(prefix)
	if g.cancel != nil {
		g.cancel()
	}
	return rows, err
}

func cancelableRelationDiscovery(t *testing.T) (*Indexer, *cancelOnRelationInventory, *graphview.LeaseManager, string) {
	t.Helper()
	t.Setenv("GORTEX_MERKLE", "0")
	leases := graphview.NewLeaseManager()
	require.NoError(t, leases.RegisterRepositoryOwner(graphview.RepositoryOwner{
		GraphID: "graph", CheckoutID: "checkout", Incarnation: "inc-1", RepoPrefix: "repo",
	}))
	store := &cancelOnRelationInventory{Graph: graph.New()}
	idx := New(store, newTestRegistry(), config.IndexConfig{}, zap.NewNop())
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix("repo")
	idx.SetOutputGenerationAuthority(NewOutputGenerationAuthority(leases))
	root := setupRepoDir(t, "repo")
	idx.SetRootPath(root) // the output receipt opens before the IndexCtx body
	_, err := idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	return idx, store, leases, root
}

func TestRelationReconcileCanceledDiscoveryPreservesAcceptedOwner(t *testing.T) {
	idx, store, leases, root := cancelableRelationDiscovery(t)
	pin := leases.AcquireBaseCorpus("repo")
	defer pin.Release()
	require.NoError(t, pin.ValidateAcceptedCurrent())
	require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "new.go"), []byte("package main\nfunc New() {}\n"), 0o644))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.cancel = cancel
	lane := idx.repositoryMutations()
	_, err := lane.reconcileRelations(ctx, nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, lane.wait(t.Context()))
	require.NoError(t, pin.ValidateAcceptedCurrent())
	require.NotNil(t, store.GetNode("repo/main.go::Hello"))
	require.Nil(t, store.GetNode("repo/new.go::New"))

	_, err = lane.reconcileRelations(t.Context(), nil, nil)
	require.NoError(t, err)
	require.Nil(t, store.GetNode("repo/main.go::Hello"))
	require.NotNil(t, store.GetNode("repo/new.go::New"))
	require.ErrorIs(t, pin.ValidateCurrent(), graphview.ErrBaseCorpusChanged)
}

func TestRelationReconcileSharedRefusalOnlyFailsReader(t *testing.T) {
	lane := newRepositoryMutationCoordinator(func([]string) (*IndexResult, error) {
		return &IndexResult{ResolutionWriteRefused: true}, nil
	})
	var reader, ordinary <-chan repositoryMutationOutcome
	require.NoError(t, lane.runExclusive(t.Context(), func() error {
		reader = queueRelationLaneCall(t, lane, func() (*IndexResult, error) { return lane.reconcileRelations(t.Context(), nil, nil) })
		ordinary = queueRelationLaneCall(t, lane, func() (*IndexResult, error) { return lane.reconcile(t.Context(), nil) })
		return nil
	}))
	a, b := <-ordinary, <-reader
	require.NoError(t, a.err)
	require.True(t, a.result.ResolutionWriteRefused)
	require.ErrorIs(t, b.err, resolver.ErrReindexWriteRefused)
}

func TestRelationReconcileCanceledDiscoveryDoesNotAcceptAbandonedOwner(t *testing.T) {
	idx, store, leases, _ := cancelableRelationDiscovery(t)
	receipt, err := idx.outputGenerationAuthority().Begin(t.Context(), OutputEntryRepositoryReconcileLane, idx.legacyOutputTarget())
	require.NoError(t, err)
	require.True(t, receipt.Witnessed())
	receipt.Abandon()

	accepted := func() bool {
		pin := leases.AcquireBaseCorpus("repo")
		defer pin.Release()
		return pin.ValidateAcceptedCurrent() == nil
	}
	require.False(t, accepted())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.cancel = cancel
	lane := idx.repositoryMutations()
	_, err = lane.reconcileRelations(ctx, nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, lane.wait(t.Context()))
	require.False(t, accepted(), "a canceled walk cannot repair an abandoned write")
	_, err = lane.reconcileRelations(t.Context(), nil, nil)
	require.NoError(t, err)
	require.True(t, accepted())
}

func TestRelationReconcileFullPreservesExplicitAssetDeletion(t *testing.T) {
	t.Setenv("GORTEX_MERKLE", "0")
	for _, order := range []string{"ordinary-first", "reader-first", "overflow", "explicit-root"} {
		t.Run(order, func(t *testing.T) {
			idx, _, root := newAuthorityTestIndexer(t, nil)
			lane := idx.repositoryMutations()
			const asset = "media/cover.png"
			idx.emitContentSkipNodes([]skippedFile{{relPath: asset, lang: "image", reason: skipReasonUntrackedAsset}})
			require.NotNil(t, idx.graph.GetNode(idx.prefixPath(asset)))
			require.False(t, idx.IsTracked(asset))
			paths := []string{"main.go"}
			switch order {
			case "overflow":
				for i := 0; i < repositoryMutationPathCap; i++ {
					paths = append(paths, fmt.Sprintf("missing/%04d.go", i))
				}
			case "explicit-root":
				paths = append(paths, ".")
			}
			paths = append(paths, asset)
			var ordinary, reader <-chan repositoryMutationOutcome
			require.NoError(t, lane.runExclusive(t.Context(), func() error {
				queueReader := func() {
					reader = queueRelationLaneCall(t, lane, func() (*IndexResult, error) {
						return lane.reconcileRelations(t.Context(), nil, nil)
					})
				}
				if order == "reader-first" {
					queueReader()
				}
				ordinary = queueRelationLaneCall(t, lane, func() (*IndexResult, error) {
					return idx.IncrementalReindexPaths(root, paths)
				})
				if order != "reader-first" {
					queueReader()
				}
				return nil
			}))
			a, b := <-ordinary, <-reader
			require.NoError(t, a.err)
			require.NoError(t, b.err)
			require.Same(t, a.result, b.result)
			require.Equal(t, []string{filepath.Join(root, asset)}, a.result.EvictedFiles)
			require.Zero(t, a.result.StaleFileCount, "ordinary files must not become forced reparses")
			require.Nil(t, idx.graph.GetNode(idx.prefixPath(asset)))
		})
	}
}

func TestRelationReconcilePublishesExactWatcherRepairs(t *testing.T) {
	t.Setenv("GORTEX_MERKLE", "0")
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			_, mi, root, _ := setupMultiWatcherTest(t)
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			idx := mi.GetIndexer("repo-a")
			w, err := NewWatcher(idx, config.WatchConfig{}, zap.NewNop())
			require.NoError(t, err)
			main := filepath.Join(root, "main.go")
			other := filepath.Join(root, "other.go")
			w.failedPaths = map[string]MutationTierState{
				main:  {Generation: 1, Partial: true, rebindRefused: true},
				other: {Generation: 2, Partial: true, rebindRefused: true},
			}
			idx.recordPendingResolutionRetry([]string{"repo-a/main.go"}, false, DerivedInvalidationPlan{})
			lane := idx.repositoryMutations()
			var reader, ordinary <-chan repositoryMutationOutcome
			require.NoError(t, lane.runExclusive(t.Context(), func() error {
				reader = queueRelationLaneCall(t, lane, func() (*IndexResult, error) {
					return nil, mi.refreshRelations(t.Context(), idx, nil, w)
				})
				if mixed {
					ordinary = queueRelationLaneCall(t, lane, func() (*IndexResult, error) {
						return lane.reconcile(t.Context(), nil)
					})
				}
				return nil
			}))
			require.NoError(t, (<-reader).err)
			if ordinary != nil {
				require.NoError(t, (<-ordinary).err)
			}
			require.NotContains(t, w.TierPaths(), main)
			require.True(t, w.TierState(other).Partial)
			require.Empty(t, w.History(), "retry-only work is not a file change")
		})
	}
}

func TestRelationReconcilePublishesBeforeLateWatcherPoints(t *testing.T) {
	t.Setenv("GORTEX_MERKLE", "0")
	_, mi, root, _ := setupMultiWatcherTest(t)
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	idx := mi.GetIndexer("repo-a")
	lane := idx.repositoryMutations()
	w, err := NewWatcher(idx, config.WatchConfig{}, zap.NewNop())
	require.NoError(t, err)
	main := filepath.Join(root, "main.go")
	gone := filepath.Join(root, "gone.go")
	fresh := filepath.Join(root, "fresh.go")
	stable := filepath.Join(root, "stable.go")
	require.NoError(t, os.WriteFile(gone, []byte("package main\nfunc Gone() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(stable, []byte("package main\nfunc Stable() {}\n"), 0o644))
	_, err = idx.IncrementalReindexPaths(root, nil)
	require.NoError(t, err)
	require.NoError(t, os.Remove(gone))
	require.NoError(t, os.WriteFile(fresh, []byte("package main\nfunc Fresh() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(main, []byte("package main\nfunc Changed() {}\n"), 0o644))
	stamp := time.Unix(1600000000, 0)
	require.NoError(t, os.Chtimes(main, stamp, stamp))
	require.NoError(t, os.Chtimes(stable, stamp, stamp))

	type notification struct {
		path       string
		old, fresh []string
	}
	var got []notification
	var reentryErr error
	w.OnSymbolChange(func(path string, old, updated []*graph.Node) {
		if len(got) == 0 {
			// Both the batch gate and the coalescing drain must be free:
			// consumers can synchronously ask the same repo to reconcile.
			if !mi.batchMutationGate.TryLock() {
				reentryErr = fmt.Errorf("callback retained the batch gate")
			} else {
				mi.batchMutationGate.Unlock()
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				_, reentryErr = lane.reconcile(ctx, []string{"stable.go"})
			}
		}
		n := notification{path: path}
		for _, node := range old {
			n.old = append(n.old, node.Name)
		}
		for _, node := range updated {
			n.fresh = append(n.fresh, node.Name)
			node.Name = "callback-owned"
		}
		got = append(got, n)
	})
	var reader, ordinary <-chan repositoryMutationOutcome
	require.NoError(t, lane.runExclusive(t.Context(), func() error {
		reader = queueRelationLaneCall(t, lane, func() (*IndexResult, error) {
			return nil, mi.refreshRelations(t.Context(), idx, nil, w)
		})
		ordinary = queueRelationLaneCall(t, lane, func() (*IndexResult, error) {
			return lane.reconcile(t.Context(), []string{"gone.go"})
		})
		return nil
	}))
	require.NoError(t, (<-reader).err)
	require.NoError(t, (<-ordinary).err)
	require.NoError(t, reentryErr)
	require.ElementsMatch(t, []notification{
		{path: "gone.go", old: []string{"Gone"}},
		{path: "fresh.go", fresh: []string{"Fresh"}},
		{path: "main.go", old: []string{"HelloA"}, fresh: []string{"Changed"}},
	}, got)
	require.Equal(t, "Changed", idx.graph.GetNode("repo-a/main.go::Changed").Name)
	events := w.History()
	require.Len(t, events, 3)
	kinds := map[string]ChangeKind{main: ChangeModified, gone: ChangeDeleted, fresh: ChangeCreated}
	for _, ev := range events {
		require.Equal(t, "repo-a", ev.RepoPrefix)
		require.Equal(t, kinds[ev.FilePath], ev.Kind)
		if ev.Kind == ChangeDeleted {
			require.Positive(t, ev.NodesRemoved)
		}
		select {
		case observed := <-w.Events():
			require.Equal(t, ev, observed)
		default:
			t.Fatal("history entry missing from the event stream")
		}
		require.NoError(t, w.patchGraph(ev.FilePath, ev.Kind))
	}
	require.NoError(t, mi.refreshRelations(t.Context(), idx, []string{"main.go", "stable.go"}, w))
	require.Equal(t, events, w.History())
	require.Len(t, got, 3)
}
