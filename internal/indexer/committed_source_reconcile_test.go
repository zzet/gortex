//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/search"
)

func TestReconcileCollectsOnlyOwnFreshAppliedEditBytes(t *testing.T) {
	idx, store := newSQLiteIndexer(t)
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix("fixture")
	root := t.TempDir()
	first := filepath.Join(root, "first.go")
	second := filepath.Join(root, "second.go")
	unchanged := filepath.Join(root, "unchanged.go")
	const before = "package fixture\nfunc Original() {}\n"
	writeFile(t, first, before)
	writeFile(t, second, "package fixture\nfunc Other() {}\n")
	writeFile(t, unchanged, "package fixture\nfunc Unchanged() {}\n")
	_, err := idx.Index(root)
	require.NoError(t, err)

	const earlier = "package fixture\nfunc Earlier() {}\n"
	const latest = "package fixture\nfunc Latest() {}\n"
	// The earlier commit's exact bytes appear in a different member of the
	// same batch. They cannot certify the earlier commit on first.go.
	bumpMtime(t, first, latest)
	bumpMtime(t, second, earlier)
	edits := &repositorySourceEditReads{
		owner: idx,
		files: map[string]repositorySourceEditRead{"first.go": {}, "second.go": {}, "unchanged.go": {}},
	}
	result, _, _, err := idx.incrementalReindexPathsWithReceiptMode(root, []string{first, second, unchanged}, incrementalPathMode{
		detectDeletions: true,
		sourceEditReads: edits,
	})
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	require.NotNil(t, store.GetNode("fixture/first.go::Latest"))
	require.NotNil(t, store.GetNode("fixture/second.go::Earlier"))
	require.Nil(t, store.GetNode("fixture/first.go::Earlier"))
	require.Equal(t, readRepairBlobSHA([]byte(latest)), edits.files["first.go"].appliedBlob)
	require.Equal(t, readRepairBlobSHA([]byte(earlier)), edits.files["second.go"].appliedBlob)
	require.Empty(t, edits.files["unchanged.go"].appliedBlob)
	require.False(t, edits.wants(&Indexer{}, "first.go"), "an unrelated owner cannot collect this edit's bytes")
}

func TestCommittedFileReconcileFullPreservesExplicitAssetDeletion(t *testing.T) {
	t.Setenv("GORTEX_MERKLE", "0")
	root := setupRepoDir(t, "fixture")
	repo := config.RepoEntry{Path: root, Name: "fixture"}
	mi, store := newSqliteMultiIndexer(t, []config.RepoEntry{repo})
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	_, err := mi.TrackRepo(repo)
	require.NoError(t, err)
	main := filepath.Join(root, "main.go")
	idx, prefix := mi.IndexerForFile(main)
	require.NotNil(t, idx)
	const asset = "media/cover.png"
	idx.emitContentSkipNodes([]skippedFile{{relPath: asset, lang: "image", reason: skipReasonUntrackedAsset}})
	require.NotNil(t, store.GetNode(idx.prefixPath(asset)))
	const changed = "package main\nfunc Changed() {}\n"
	bumpMtime(t, main, changed)

	lane := idx.repositoryMutations()
	done := make(chan repositoryMutationOutcome, 1)
	var edit <-chan CommittedFileReconcileResult
	require.NoError(t, lane.runExclusive(t.Context(), func() error {
		edit, err = mi.EnqueueCommittedFileReconcile(t.Context(), prefix, idx, main, readRepairBlobSHA([]byte(changed)))
		if err != nil {
			return err
		}
		return lane.enqueueReconcile(t.Context(), []string{".", asset}, &repositoryMutationWaiter{done: done})
	}))
	outcome := <-done
	require.NoError(t, outcome.err)
	require.Equal(t, CommittedFileReconcileResult{Reindexed: true}, <-edit)
	require.Equal(t, []string{filepath.Join(root, asset)}, outcome.result.EvictedFiles)
	require.Nil(t, store.GetNode(idx.prefixPath(asset)))
}

func TestCommittedFileReconcileSettlesTheExactCoalescedEdit(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "first.go")
	second := filepath.Join(root, "second.go")
	writeFile(t, first, "package fixture\nfunc Original() {}\n")
	writeFile(t, second, "package fixture\nfunc Other() {}\n")
	store := newFTSStore(t)
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewSymbolSearcherBackend(store), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, mi.Close(ctx))
	})
	_, err := mi.TrackRepo(config.RepoEntry{Path: root, Name: "fixture"})
	require.NoError(t, err)
	owner, prefix := mi.IndexerForFile(first)
	require.NotNil(t, owner)
	require.NotEmpty(t, prefix)
	release, ok := mi.TryRepositoryMutationLanesFor(OutputEntryContractRepair, []string{prefix})
	require.True(t, ok)
	held := true
	defer func() {
		if held {
			release()
		}
	}()

	const earlier = "package fixture\nfunc Earlier() {}\n"
	const latest = "package fixture\nfunc Latest() {}\n"
	bumpMtime(t, first, earlier)
	request, cancel := context.WithCancel(t.Context())
	defer cancel()
	old, err := mi.EnqueueCommittedFileReconcile(request, prefix, owner, first, readRepairBlobSHA([]byte(earlier)))
	require.NoError(t, err)
	cancel() // Already counted; neither this edit nor its settlement is dropped.
	bumpMtime(t, second, earlier)
	sibling, err := mi.EnqueueCommittedFileReconcile(t.Context(), prefix, owner, second, readRepairBlobSHA([]byte(earlier)))
	require.NoError(t, err)
	bumpMtime(t, first, latest)
	newest, err := mi.EnqueueCommittedFileReconcile(t.Context(), prefix, owner, first, readRepairBlobSHA([]byte(latest)))
	require.NoError(t, err)
	for _, done := range []<-chan CommittedFileReconcileResult{old, sibling, newest} {
		select {
		case <-done:
			t.Fatal("an edit settled while the real repository lane was held")
		default:
		}
	}
	release()
	held = false
	wait, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelWait()
	for _, want := range []struct {
		done <-chan CommittedFileReconcileResult
		want CommittedFileReconcileResult
	}{
		{old, CommittedFileReconcileResult{Superseded: true}},
		{sibling, CommittedFileReconcileResult{Reindexed: true}},
		{newest, CommittedFileReconcileResult{Reindexed: true}},
	} {
		select {
		case got, open := <-want.done:
			require.True(t, open)
			require.Equal(t, want.want, got)
		case <-wait.Done():
			t.Fatal("counted edit never settled")
		}
		select {
		case _, open := <-want.done:
			require.False(t, open, "the edit settled more than once")
		case <-wait.Done():
			t.Fatal("settled edit did not close its channel")
		}
	}
	require.NotNil(t, store.GetNode(prefix+"/first.go::Latest"))
	require.NotNil(t, store.GetNode(prefix+"/second.go::Earlier"))
	require.Nil(t, store.GetNode(prefix+"/first.go::Earlier"))
	lane := owner.attachedRepositoryMutationCoordinator()
	require.NoError(t, lane.wait(wait))
	closedCtx, cancelClosed := context.WithCancel(t.Context())
	cancelClosed()
	notAdmitted, err := mi.EnqueueCommittedFileReconcile(closedCtx, prefix, owner, first, readRepairBlobSHA([]byte(latest)))
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, notAdmitted)
	lane.closeAdmission()
	notAdmitted, err = mi.EnqueueCommittedFileReconcile(t.Context(), prefix, owner, first, readRepairBlobSHA([]byte(latest)))
	require.ErrorIs(t, err, errRepositoryMutationCoordinatorClosed)
	require.Nil(t, notAdmitted)
}
