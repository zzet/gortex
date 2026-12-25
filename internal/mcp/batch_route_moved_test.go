//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

const movedRouteRefusal = "view_read_only: checkout mutation was not admitted; no files were changed: " +
	"indexer: checkout mutation view is stale: the selected route moved"

// The primary's base publishes after a worktree batch was admitted and before
// it installs. The client gets the refusal admission gives for that race, and
// the identical request, transaction ID included, then commits.
func TestBatchIsRefusedRetryablyWhenRouteMovesBeforeInstall(t *testing.T) {
	const id = "route-moved-before-install"
	f, args := baseMovesBeforeInstall(t, id)
	args["require_complete"] = true // the routed path
	index := checkoutMutationGit(t, f.worktree, "ls-files", "--stage")

	refused := f.facade(t, f.worktree, "edit", args)
	require.True(t, refused.IsError, resultText(refused))
	require.Contains(t, resultText(refused), movedRouteRefusal)
	require.Contains(t, resultText(refused), "Wait for a fresh view and retry the Gortex edit")
	source, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
	require.NoError(t, err)
	require.Equal(t, primitiveWorktreeSource, string(source))
	require.Equal(t, index, checkoutMutationGit(t, f.worktree, "ls-files", "--stage"))

	status := f.facade(t, f.worktree, "edit", map[string]any{
		"operation": "batch", "options": map[string]any{"transaction_id": id, "status_only": true},
	})
	require.True(t, status.IsError, resultText(status))
	require.Contains(t, resultText(status), "no admission recorded")
	require.NoDirExists(t, batchTransactionDir(id))

	committed := f.facade(t, f.worktree, "edit", args)
	require.False(t, committed.IsError, resultText(committed))
	require.Equal(t, "committed", awaitWorktreeBatch(t, f, f.worktree, f.worktree, committed)["disk_status"])
	source, err = os.ReadFile(filepath.Join(f.worktree, "edit.go"))
	require.NoError(t, err)
	require.Equal(t, "package repo\n\nfunc BatchChanged() {}\n", string(source))
}

// A text-only batch reads no graph layer, so the same move cannot refuse it.
func TestPhysicalBatchCommitsWhenBaseMovesBeforeInstall(t *testing.T) {
	const id = "base-moved-before-install"
	f, args := baseMovesBeforeInstall(t, id)
	committed := f.facade(t, f.worktree, "edit", args)
	require.False(t, committed.IsError, resultText(committed))
	require.Equal(t, "committed", awaitWorktreeBatch(t, f, f.worktree, f.worktree, committed)["disk_status"])
	source, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
	require.NoError(t, err)
	require.Equal(t, "package repo\n\nfunc BatchChanged() {}\n", string(source))
}

// The primary's base publishes at the batch's first journal write, which is
// after admission and before any file is installed.
func baseMovesBeforeInstall(t *testing.T, id string) (*realCheckoutMutationFixture, map[string]any) {
	t.Helper()
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	f, publisher, prefix := newBasePublishingMutationFixture(t)
	moved := false
	f.srv.batchDurabilityOverride = &batchDurabilityOps{writeFile: func(path string, content []byte, mode os.FileMode) error {
		if !moved {
			moved = true
			_, admitted := f.srv.batchTransactions.Load(id)
			require.True(t, admitted, "the batch must be past admission")
			out := publisher.PublishRepo(t.Context(), prefix)
			require.NoError(t, out.Err)
			require.Positive(t, out.GenerationID)
		}
		return durableAtomicWriteFile(path, content, mode)
	}}
	t.Cleanup(func() { require.True(t, moved, "the base move was never injected") })
	return f, worktreeBatchArgs([]any{
		map[string]any{"op": "edit_file", "path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func BatchChanged() {}"},
	}, id)
}

func movedRouteBatch(t *testing.T, prepareErr error) (*Server, string, func(id string) (batchTransactionReceipt, error)) {
	t.Helper()
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	s := newAtomicBatchTestServer(t, mutationTestWatcher{})
	dir := t.TempDir()
	path := writeAtomicBatchFixture(t, dir, "source.txt", "before\n")
	ctx := withCheckoutMutation(t.Context(), &primitiveCheckoutMutation{prepareErr: prepareErr}, dir)
	lease := checkoutMutationFromContext(ctx)
	lease.checkoutID, lease.incarnation = "worktree", "incarnation"
	return s, path, func(id string) (batchTransactionReceipt, error) {
		return s.runBatchTransaction(ctx, []batchEditItem{atomicFileEdit(path, "before", "after")}, id)
	}
}

// Requests that were already attached to the refused batch must not read it as
// finally aborted, nor run it themselves.
func TestRefusedBatchAnswersAttachedRequestsWithTheSameRefusal(t *testing.T) {
	s, path, run := movedRouteBatch(t, indexer.ErrCheckoutMutationRouteMoved)
	const id = "refused-while-attached"
	var state any
	s.batchDurabilityOverride = &batchDurabilityOps{writeFile: func(path string, content []byte, mode os.FileMode) error {
		state, _ = s.batchTransactions.Load(id)
		return durableAtomicWriteFile(path, content, mode)
	}}
	_, refusal := run(id)
	require.ErrorContains(t, refusal, movedRouteRefusal)

	// A duplicate and a status query that found the transaction just before it
	// was forgotten.
	s.batchTransactions.Store(id, state)
	_, err := run(id)
	require.EqualError(t, err, refusal.Error())
	_, err = s.batchTransactionStatus(t.Context(), id)
	require.ErrorContains(t, err, "no admission recorded")
	s.batchTransactions.Delete(id)

	// A replay let in without a mutation lease, whose transaction is gone.
	replay := withCheckoutControl(t.Context(), &checkoutControlScope{})
	_, err = s.runBatchTransaction(replay, []batchEditItem{atomicFileEdit(path, "before", "after")}, id)
	require.ErrorContains(t, err, movedRouteRefusal)
	_, found := s.batchTransactions.Load(id)
	require.False(t, found)
	require.Equal(t, "before\n", readAtomicBatchFixture(t, path))
}

func TestBatchStaysAbortedWhenARetryCouldNotRun(t *testing.T) {
	for _, tc := range []struct {
		name       string
		prepareErr error
		remove     error
	}{
		{"checkout HEAD changed", fmt.Errorf("%w: checkout HEAD changed", indexer.ErrCheckoutMutationStale), nil},
		{"checkout disk changed", indexer.ErrCheckoutMutationDiskMoved, nil},
		{"journal not removable", indexer.ErrCheckoutMutationRouteMoved, errors.New("sharing violation")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, path, run := movedRouteBatch(t, tc.prepareErr)
			if tc.remove != nil {
				s.batchDurabilityOverride = &batchDurabilityOps{removeFile: func(string) error { return tc.remove }}
			}
			for range 2 {
				receipt, err := run("stays-aborted")
				require.NoError(t, err)
				require.Equal(t, "aborted", receipt.Status)
				require.Equal(t, "unchanged", receipt.DiskStatus)
				require.NotContains(t, receipt.Error, graphview.CodeViewReadOnly)
			}
			require.Equal(t, "before\n", readAtomicBatchFixture(t, path))
		})
	}
}
