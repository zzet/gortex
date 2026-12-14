package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/indexer"
)

type slowEnqueueScheduler struct {
	delay time.Duration
}

func (s *slowEnqueueScheduler) History() []indexer.GraphChangeEvent { return nil }

func (s *slowEnqueueScheduler) HistorySince(time.Time) []indexer.GraphChangeEvent { return nil }

func (s *slowEnqueueScheduler) OnSymbolChange(indexer.SymbolChangeCallback) {}

func (s *slowEnqueueScheduler) EnqueueToolMutation(_ context.Context, _ string) (*indexer.MutationTicket, error) {
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	return nil, errors.New("scheduler delayed past maxHold")
}

func TestMutationLockForcedReleasePreDiskWriteUnblocksNextWriter(t *testing.T) {
	s, root := setupTestServer(t)
	core, logs := observer.New(zap.WarnLevel)
	s.logger = zap.New(core)
	s.ToolCallTimeout = 10 * time.Second

	target := filepath.Join(root, "fenced.go")
	orig := "package p\nfunc Orig() {}\n"
	require.NoError(t, os.WriteFile(target, []byte(orig), 0o644))

	synctest.Test(t, func(t *testing.T) {
		baseCtx, note := withMutationCommitNote(context.Background())
		holderCtx := s.withMutationLockMeta(baseCtx, "edit_file", "mut-hold-1")
		heldCtx, release, err := acquireMutationPath(holderCtx, target)
		require.NoError(t, err)
		defer release()

		// A waiter arriving before half maxHold queues normally and gets
		// unblocked once the holder exceeds maxHold.
		time.Sleep(2 * time.Second)
		waiterAcquired := make(chan error, 1)
		go func() {
			waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			_, rel, waitErr := acquireMutationPath(waitCtx, target)
			if rel != nil {
				rel()
			}
			waiterAcquired <- waitErr
		}()
		synctest.Wait()

		// Advance to maxHold: forced release evicts the stalled holder, cancels
		// its context, records the forced release on the note, logs a warning,
		// and lets the queued waiter proceed.
		time.Sleep(8 * time.Second)
		synctest.Wait()

		require.NoError(t, <-waiterAcquired)
		require.ErrorIs(t, heldCtx.Err(), context.Canceled)
		require.ErrorIs(t, mutationLockForcedErr(heldCtx), errMutationLockForcedRelease)
		require.ErrorIs(t, note.forcedLockRelease(), errMutationLockForcedRelease)
		require.Equal(t, 1, logs.FilterMessage("mcp: exclusive file lock forcibly released after exceeding max_hold").Len())

		// Attempting to commit after forced release fences before any disk
		// write, marks the commit record not_applied, and leaves disk intact.
		commit, writeErr := s.commitFileMutation(heldCtx, "edit_file", "mut-hold-1", "", "fenced.go", target, []byte("package p\nfunc Clobbered() {}\n"), 0o644)
		require.ErrorIs(t, writeErr, errMutationNotApplied)
		require.ErrorIs(t, writeErr, errMutationLockForcedRelease)
		require.NotNil(t, commit)
		require.Equal(t, mutationDiskNotApplied, commit.diskStatus())

		onDisk, readErr := os.ReadFile(target)
		require.NoError(t, readErr)
		require.Equal(t, orig, string(onDisk))
	})
	require.Equal(t, 0, mutationRefs(target))
}

func TestMutationLockForcedReleaseConcurrentReleaseRace(t *testing.T) {
	target := filepath.Join(t.TempDir(), "race.go")
	synctest.Test(t, func(t *testing.T) {
		s := &Server{ToolCallTimeout: 2 * time.Second}
		for range 20 {
			holderCtx := s.withMutationLockMeta(context.Background(), "write_file", "")
			_, release, err := acquireMutationPath(holderCtx, target)
			require.NoError(t, err)

			done := make(chan struct{})
			go func() {
				defer close(done)
				time.Sleep(2 * time.Second)
				release()
			}()
			time.Sleep(2 * time.Second)
			synctest.Wait()
			<-done
			release()
			require.Equal(t, 0, mutationRefs(target))
		}
	})
	require.Equal(t, 0, mutationRefs(target))
}

func TestMutationLockHungDiskWriteKeepsLockAndReturnsRetryableBusy(t *testing.T) {
	s, root := setupTestServer(t)
	core, logs := observer.New(zap.WarnLevel)
	s.logger = zap.New(core)
	s.ToolCallTimeout = 10 * time.Second

	target := filepath.Join(root, "hung.go")
	require.NoError(t, os.WriteFile(target, []byte("package p\nfunc Hung() {}\n"), 0o644))

	synctest.Test(t, func(t *testing.T) {
		baseCtx, note := withMutationCommitNote(context.Background())
		holderCtx := s.withMutationLockMeta(baseCtx, "edit_file", "mut-hung-1")
		heldCtx, release, err := acquireMutationPath(holderCtx, target)
		require.NoError(t, err)
		defer release()

		leaveDiskCommit, err := enterMutationDiskCommit(heldCtx)
		require.NoError(t, err)

		// Queue a waiter before half maxHold.
		time.Sleep(2 * time.Second)
		earlyWaiterErr := make(chan error, 1)
		go func() {
			waitCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, rel, waitErr := acquireMutationPath(waitCtx, target)
			if rel != nil {
				rel()
			}
			earlyWaiterErr <- waitErr
		}()
		synctest.Wait()

		// Advance past maxHold while the disk write is still in flight.
		// Forced release must NOT hand over the lock; both the already-queued
		// waiter and any new caller receive an immediate retryable busy refusal
		// naming the holder and stating a disk write is in flight.
		time.Sleep(8 * time.Second)
		synctest.Wait()

		waitErr := <-earlyWaiterErr
		require.ErrorIs(t, waitErr, errMutationLockBusy)
		require.Contains(t, waitErr.Error(), "disk write in flight")
		require.Contains(t, waitErr.Error(), "operation=edit_file")
		require.Contains(t, waitErr.Error(), "mutation_id=mut-hung-1")

		require.Equal(t, 1, logs.FilterMessage("mcp: exclusive file lock held past max_hold while disk write is in flight; keeping lock until write finishes").Len())
		require.Equal(t, 1, mutationRefs(target))

		// New tool call past maxHold gets a structured retryable refusal naming
		// disk_write_in_flight=true without waiting.
		time.Sleep(1 * time.Second)
		start := time.Now()
		res, callErr := s.handleEditFile(context.Background(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "edit_file",
				Arguments: map[string]any{
					"path":       target,
					"old_string": "func Hung() {}",
					"new_string": "func Hung() { _ = 1 }",
				},
			},
		})
		require.NoError(t, callErr)
		require.Equal(t, time.Duration(0), time.Since(start))
		require.True(t, res.IsError)

		var refusal StructuredError
		require.NoError(t, json.Unmarshal([]byte(resultText(res)), &refusal))
		require.Equal(t, ErrCodeFileLockBusy, refusal.ErrorCode)
		require.True(t, refusal.Retriable)
		require.Contains(t, refusal.Message, "disk write in flight")
		require.Equal(t, true, refusal.Data["disk_write_in_flight"])
		require.Equal(t, "edit_file", refusal.Data["operation"])
		require.Equal(t, "mut-hung-1", refusal.Data["mutation_id"])
		require.Equal(t, mutationDiskNotApplied, refusal.Data["disk_status"])

		// Once the hung disk write completes, leaveDiskCommit releases the
		// deferred forced lock immediately and records the forced release.
		leaveDiskCommit()
		require.ErrorIs(t, mutationLockForcedErr(heldCtx), errMutationLockForcedRelease)
		require.ErrorIs(t, note.forcedLockRelease(), errMutationLockForcedRelease)

		nextCtx, nextRelease, nextErr := acquireMutationPath(context.Background(), target)
		require.NoError(t, nextErr)
		require.NotNil(t, nextCtx)
		nextRelease()
	})
	require.Equal(t, 0, mutationRefs(target))
}

func TestMutationLockBatchCommitSpansWritesAndRollbackWithoutFencingRollback(t *testing.T) {
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	s, root := setupTestServer(t)
	s.ToolCallTimeout = 10 * time.Second

	alpha := filepath.Join(root, "alpha.go")
	beta := filepath.Join(root, "beta.go")
	alphaOrig := "package p\nfunc Alpha() {}\n"
	betaOrig := "package p\nfunc Beta() {}\n"
	require.NoError(t, os.WriteFile(alpha, []byte(alphaOrig), 0o644))
	require.NoError(t, os.WriteFile(beta, []byte(betaOrig), 0o644))

	synctest.Test(t, func(t *testing.T) {
		defer s.indexer.Close()
		betaStarted := make(chan struct{})
		releaseBetaFail := make(chan struct{})
		s.batchWriteOverride = func(path string, data []byte, perm os.FileMode) error {
			if filepath.Clean(path) == filepath.Clean(beta) {
				close(betaStarted)
				<-releaseBetaFail
				return errors.New("simulated second-file disk failure")
			}
			return os.WriteFile(path, data, perm)
		}
		defer func() { s.batchWriteOverride = nil }()

		batchDone := make(chan batchTransactionReceipt, 1)
		go func() {
			receipt, err := s.runBatchTransaction(context.Background(), []batchEditItem{
				{Op: "edit_file", Path: alpha, OldString: "func Alpha() {}", NewString: "func Alpha() { _ = 1 }"},
				{Op: "edit_file", Path: beta, OldString: "func Beta() {}", NewString: "func Beta() { _ = 2 }"},
			}, "txn-span-1")
			require.NoError(t, err)
			batchDone <- receipt
		}()

		<-betaStarted
		// Advance past maxHold while file 2 is stalled inside the batch commit.
		time.Sleep(12 * time.Second)
		synctest.Wait()

		// Both files stay locked under the single batch commit span and return
		// immediate retryable busy refusals noting a disk write is in flight.
		for _, path := range []string{alpha, beta} {
			_, _, busyErr := acquireMutationPath(context.Background(), path)
			require.ErrorIs(t, busyErr, errMutationLockBusy)
			require.Contains(t, busyErr.Error(), "disk write in flight")
			require.Contains(t, busyErr.Error(), "mutation_id=txn-span-1")
		}

		// Fail file 2: rollback must run to completion inside the same commit
		// span without getting fenced out and restore alpha.go cleanly.
		close(releaseBetaFail)
		receipt := <-batchDone
		require.Equal(t, "aborted", receipt.Status)
		require.Equal(t, "rolled_back", receipt.DiskStatus)

		alphaAfter, err := os.ReadFile(alpha)
		require.NoError(t, err)
		require.Equal(t, alphaOrig, string(alphaAfter))
		betaAfter, err := os.ReadFile(beta)
		require.NoError(t, err)
		require.Equal(t, betaOrig, string(betaAfter))
	})
	require.Equal(t, 0, mutationRefs(alpha))
	require.Equal(t, 0, mutationRefs(beta))
}

func TestMutationLockEnterDiskCommitFixedOrderAcrossNestedAdmissions(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.go")
	pathZ := filepath.Join(dir, "z.go")

	synctest.Test(t, func(t *testing.T) {
		s := &Server{ToolCallTimeout: 5 * time.Second}
		// Parent acquires z.go first, child acquires a.go second (reverse order
		// of admission chain); enterMutationDiskCommit must sort by path so it
		// locks a.go before z.go without deadlocking against forced release.
		parentCtx := s.withMutationLockMeta(context.Background(), "batch_edit", "txn-nested")
		parentCtx, relZ, err := acquireMutationPath(parentCtx, pathZ)
		require.NoError(t, err)
		defer relZ()

		childCtx, relA, err := acquireMutationPath(parentCtx, pathA)
		require.NoError(t, err)
		defer relA()

		leave, err := enterMutationDiskCommit(childCtx)
		require.NoError(t, err)

		time.Sleep(6 * time.Second)
		synctest.Wait()

		for _, path := range []string{pathA, pathZ} {
			_, _, busyErr := acquireMutationPath(context.Background(), path)
			require.ErrorIs(t, busyErr, errMutationLockBusy)
			require.Contains(t, busyErr.Error(), "disk write in flight")
		}

		leave()
		require.ErrorIs(t, mutationLockForcedErr(childCtx), errMutationLockForcedRelease)
	})
	require.Equal(t, 0, mutationRefs(pathA))
	require.Equal(t, 0, mutationRefs(pathZ))
}

func TestMutationLockForcedReleaseAfterDiskWriteReportsCommittedAndAbandonedFollowup(t *testing.T) {
	s, root := setupTestServer(t)
	s.ToolCallTimeout = 5 * time.Second

	target := filepath.Join(root, "postwrite.go")
	require.NoError(t, os.WriteFile(target, []byte("package p\nfunc Post() {}\n"), 0o644))

	synctest.Test(t, func(t *testing.T) {
		defer s.indexer.Close()
		s.SetWatcher(&slowEnqueueScheduler{delay: 6 * time.Second})
		res, err := s.handleEditFile(context.Background(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "edit_file",
				Arguments: map[string]any{
					"path":       target,
					"old_string": "func Post() {}",
					"new_string": "func Post() { _ = 1 }",
				},
			},
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		text := resultText(res)
		require.Contains(t, text, "applied to disk")
		require.Contains(t, text, "disk_status=committed")
		require.Contains(t, text, "receipt=commit-")
		require.Contains(t, text, "post-write follow-up was abandoned")
		require.Contains(t, text, "exclusive file lock forcibly released after exceeding maximum hold time")

		onDisk, readErr := os.ReadFile(target)
		require.NoError(t, readErr)
		require.Contains(t, string(onDisk), "func Post() { _ = 1 }")
	})
	require.Equal(t, 0, mutationRefs(target))
}
