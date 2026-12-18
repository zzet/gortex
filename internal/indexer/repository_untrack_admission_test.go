//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRepositoryUntrackAdmissionRollbackAndCommit(t *testing.T) {
	const prefix = "notes"
	meta := &RepoMetadata{RepoPrefix: prefix, RootPath: t.TempDir()}
	idx := &Indexer{}
	mi := &MultiIndexer{
		repos:    map[string]*RepoMetadata{prefix: meta},
		indexers: map[string]*Indexer{prefix: idx},
	}
	c := mi.repositoryMutationCoordinator(prefix)
	expected := prefixOwnerWitness{prefix: prefix, root: meta.RootPath, meta: meta}
	entered, unblock := make(chan struct{}), make(chan struct{})
	mutation := make(chan error, 1)
	var once sync.Once
	releaseMutation := func() { once.Do(func() { close(unblock) }) }
	t.Cleanup(func() {
		releaseMutation()
		select {
		case err := <-mutation:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("owned mutation did not join")
		}
	})
	go func() {
		mutation <- c.runExclusive(t.Context(), func() error {
			close(entered)
			<-unblock
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("previous mutation did not enter the real repository lane")
	}

	lease, err := mi.beginRepositoryUntrackAdmission(expected)
	require.NoError(t, err)
	defer lease.release()
	require.Same(t, meta, mi.GetMetadata(prefix))
	require.Same(t, idx, mi.GetIndexer(prefix))
	require.ErrorIs(t, c.runExclusive(t.Context(), func() error { t.Error("late point mutation ran"); return nil }), errRepositoryUntrackInProgress)
	_, err = c.reconcile(t.Context(), nil)
	require.ErrorIs(t, err, errRepositoryUntrackInProgress)
	_, admitted := c.tryExclusive("")
	require.False(t, admitted)
	_, err = mi.beginRepositoryUntrackAdmission(expected)
	require.ErrorIs(t, err, errRepositoryUntrackInProgress)
	_, err = mi.beginRepositoryCleanupLane(prefix)
	require.ErrorIs(t, err, errRepositoryUntrackInProgress)
	require.ErrorIs(t, c.closeAndWait(t.Context()), errRepositoryUntrackInProgress)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, lease.wait(ctx), context.Canceled)
	lease.release()
	require.Same(t, meta, mi.GetMetadata(prefix))
	require.Same(t, idx, mi.GetIndexer(prefix))
	releaseMutation()
	require.NoError(t, c.runExclusive(t.Context(), func() error { return nil }))

	fresh, err := mi.beginRepositoryUntrackAdmission(expected)
	require.NoError(t, err)
	defer fresh.release()
	require.NoError(t, fresh.wait(t.Context()))
	lease.release() // a repeated rollback cannot release a fresh reservation
	require.ErrorIs(t, c.closeAndWait(t.Context()), errRepositoryUntrackInProgress)
	require.NoError(t, fresh.commit())
	fresh.release()
	require.ErrorIs(t, c.runExclusive(t.Context(), func() error { t.Error("committed admission reopened"); return nil }), errRepositoryMutationCoordinatorClosed)
	require.NoError(t, c.closeAndWait(t.Context()))
}

func TestRepositoryUntrackAdmissionDoesNotCommitReplacement(t *testing.T) {
	const prefix = "notes"
	meta := &RepoMetadata{RepoPrefix: prefix, RootPath: t.TempDir()}
	replacement := *meta
	mi := &MultiIndexer{repos: map[string]*RepoMetadata{prefix: meta}}
	c := mi.repositoryMutationCoordinator(prefix)
	expected := prefixOwnerWitness{prefix: prefix, root: meta.RootPath, meta: meta}
	lease, err := mi.beginRepositoryUntrackAdmission(expected)
	require.NoError(t, err)
	defer lease.release()

	// An owner may be superseded before the caller obtains its storage
	// boundary. The original slot and root spelling alone are insufficient.
	mi.mu.Lock()
	mi.repos[prefix] = &replacement
	mi.mu.Unlock()
	require.ErrorIs(t, lease.wait(t.Context()), errPrefixOwnerChanged)
	require.ErrorIs(t, lease.commit(), errPrefixOwnerChanged)
	lease.release()
	require.NoError(t, c.runExclusive(t.Context(), func() error { return nil }))
	require.Same(t, &replacement, mi.GetMetadata(prefix))

	current := prefixOwnerWitness{prefix: prefix, root: replacement.RootPath, meta: &replacement}
	shutdownLease, err := mi.beginRepositoryUntrackAdmission(current)
	require.NoError(t, err)
	defer shutdownLease.release()
	c.closeAdmission()
	require.ErrorIs(t, shutdownLease.wait(t.Context()), errMultiIndexerClosed)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, c.wait(ctx), context.DeadlineExceeded, "shutdown must join the still-owned lease")
	shutdownLease.release()
	require.NoError(t, c.wait(t.Context()))
	require.ErrorIs(t, c.runExclusive(t.Context(), func() error { return nil }), errRepositoryMutationCoordinatorClosed)
}
