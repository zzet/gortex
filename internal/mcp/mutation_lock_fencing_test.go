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

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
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

func TestMutationLockMetaPresetReusesContext(t *testing.T) {
	s := &Server{logger: zap.NewNop()}
	ctx, note := withMutationCommitNote(context.Background())
	ctx = s.withMutationLockMetaPreset(ctx, "edit_file", 10*time.Second, note)
	require.Same(t, ctx, s.withMutationLockMeta(ctx, "edit_file", ""))
	meta := mutationLockMetaFrom(ctx)
	require.Same(t, note, meta.note)
	require.Same(t, s.logger, meta.logger)
	require.Equal(t, 10*time.Second, meta.maxHold)
}

func TestMutationLockSinglePathReleaseKeepsContext(t *testing.T) {
	s := &Server{ToolCallTimeout: time.Minute}
	ctx := s.withMutationLockMeta(context.Background(), "edit_file", "")
	held, release, err := acquireMutationPath(ctx, filepath.Join(t.TempDir(), "single.go"))
	require.NoError(t, err)
	release()
	require.NoError(t, held.Err())
	_, err = enterMutationDiskCommit(held)
	require.ErrorIs(t, err, errMutationLockForcedRelease)
}

func TestMutationLockSinglePathDiskCommitFencing(t *testing.T) {
	target := filepath.Join(t.TempDir(), "single.go")
	synctest.Test(t, func(t *testing.T) {
		s := &Server{ToolCallTimeout: time.Second}
		ctx := s.withMutationLockMeta(context.Background(), "edit_file", "")
		held, release, err := acquireMutationPath(ctx, target)
		require.NoError(t, err)
		defer release()
		leave, err := enterMutationDiskCommit(held)
		require.NoError(t, err)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, 1, mutationRefs(target))
		_, _, err = acquireMutationPath(context.Background(), target)
		require.ErrorIs(t, err, errMutationLockBusy)
		leave()
		leave()
		require.ErrorIs(t, mutationLockForcedErr(held), errMutationLockForcedRelease)
		_, err = enterMutationDiskCommit(held)
		require.ErrorIs(t, err, errMutationLockForcedRelease)
		require.Equal(t, 0, mutationRefs(target))
	})
}

func TestMutationLockNestedSinglePathDiskCommitFencing(t *testing.T) {
	root := t.TempDir()
	paths := []string{filepath.Join(root, "a.go"), filepath.Join(root, "b.go")}
	child := filepath.Join(root, "c.go")
	synctest.Test(t, func(t *testing.T) {
		s := &Server{ToolCallTimeout: time.Second}
		ctx := s.withMutationLockMeta(context.Background(), "batch_edit", "")
		parent, releaseParent, err := acquireMutationPaths(ctx, paths)
		require.NoError(t, err)
		defer releaseParent()
		held, releaseChild, err := acquireMutationPath(parent, child)
		require.NoError(t, err)
		defer releaseChild()
		leave, err := enterMutationDiskCommit(held)
		require.NoError(t, err)
		time.Sleep(time.Second)
		synctest.Wait()
		for _, path := range append(paths, child) {
			require.Equal(t, 1, mutationRefs(path))
			_, _, err := acquireMutationPath(context.Background(), path)
			require.ErrorIs(t, err, errMutationLockBusy)
		}
		leave()
		require.ErrorIs(t, mutationLockForcedErr(held), errMutationLockForcedRelease)
		_, err = enterMutationDiskCommit(held)
		require.ErrorIs(t, err, errMutationLockForcedRelease)
		for _, path := range append(paths, child) {
			require.Equal(t, 0, mutationRefs(path))
		}
	})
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
	orig := "package p\nfunc Hung() {}\n"
	require.NoError(t, os.WriteFile(target, []byte(orig), 0o644))

	synctest.Test(t, func(t *testing.T) {
		defer s.indexer.Close()
		writeStarted := make(chan struct{})
		releaseWrite := make(chan struct{})
		s.mutationWriteHook = func(path string, data []byte, perm os.FileMode) error {
			close(writeStarted)
			<-releaseWrite
			return agents.AtomicWriteFile(path, data, perm)
		}
		defer func() { s.mutationWriteHook = nil }()

		baseCtx, note := withMutationCommitNote(context.Background())
		holderCtx := s.withMutationLockMeta(baseCtx, "edit_file", "mut-hung-1")
		type editOutcome struct {
			res *mcp.CallToolResult
			err error
		}
		holderDone := make(chan editOutcome, 1)
		go func() {
			res, err := s.handleEditFile(holderCtx, mcp.CallToolRequest{
				Params: mcp.CallToolParams{
					Name: "edit_file",
					Arguments: map[string]any{
						"path":       target,
						"old_string": "func Hung() {}",
						"new_string": "func Hung() { _ = 42 }",
					},
				},
			})
			holderDone <- editOutcome{res: res, err: err}
		}()

		<-writeStarted

		// Queue a waiter before half maxHold while the real disk write is stalled.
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

		// Advance past maxHold while the real disk write is still in flight.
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
		// deferred forced lock immediately and handleEditFile reports committed
		// with abandoned post-write follow-up.
		close(releaseWrite)
		got := <-holderDone
		require.NoError(t, got.err)
		require.True(t, got.res.IsError)
		text := resultText(got.res)
		require.Contains(t, text, "applied to disk")
		require.Contains(t, text, "disk_status=committed")
		require.Contains(t, text, "receipt=commit-")
		require.Contains(t, text, "post-write follow-up was abandoned")
		require.ErrorIs(t, note.forcedLockRelease(), errMutationLockForcedRelease)

		onDisk, readErr := os.ReadFile(target)
		require.NoError(t, readErr)
		require.Contains(t, string(onDisk), "func Hung() { _ = 42 }")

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

func TestMutationLockEnterDiskCommitHolderCheckRefusesAlone(t *testing.T) {
	s, root := setupTestServer(t)
	s.ToolCallTimeout = 30 * time.Second

	singlePath := filepath.Join(root, "holder_single.go")
	orig := "package p\nfunc Single() {}\n"
	require.NoError(t, os.WriteFile(singlePath, []byte(orig), 0o644))
	pathA := filepath.Join(root, "holder_a.go")
	pathB := filepath.Join(root, "holder_b.go")

	synctest.Test(t, func(t *testing.T) {
		defer s.indexer.Close()

		// Single-lease fast path: clear entry.holder directly without setting
		// forcedErr or cancelling heldCtx so only the holder check refuses.
		holderCtx := s.withMutationLockMeta(context.Background(), "edit_file", "mut-holder-1")
		heldCtx, release, err := acquireMutationPath(holderCtx, singlePath)
		require.NoError(t, err)
		admission := heldCtx.Value(mutationPathAdmissionKey{}).(*mutationPathAdmission)
		lease := admission.singleLease

		lease.entry.mu.Lock()
		lease.entry.holder = nil
		lease.entry.mu.Unlock()

		require.NoError(t, heldCtx.Err())
		require.NoError(t, mutationLockForcedErr(heldCtx))
		leave, commitErr := enterMutationDiskCommit(heldCtx)
		require.Nil(t, leave)
		require.ErrorIs(t, commitErr, errMutationLockForcedRelease)
		require.Equal(t, 0, lease.committing)

		commit, writeErr := s.commitFileMutation(heldCtx, "edit_file", "mut-holder-1", "", "holder_single.go", singlePath, []byte("package p\nfunc Clobbered() {}\n"), 0o644)
		require.ErrorIs(t, writeErr, errMutationNotApplied)
		require.ErrorIs(t, writeErr, errMutationLockForcedRelease)
		require.Equal(t, mutationDiskNotApplied, commit.diskStatus())
		onDisk, readErr := os.ReadFile(singlePath)
		require.NoError(t, readErr)
		require.Equal(t, orig, string(onDisk))

		lease.entry.mu.Lock()
		lease.entry.holder = lease
		lease.entry.mu.Unlock()
		release()

		// Multi-lease path: swap the second lease's holder directly so the
		// holder check rejects and leaves committing == 0 on all leases.
		multiCtx, releaseMulti, err := acquireMutationPaths(holderCtx, []string{pathA, pathB})
		require.NoError(t, err)
		multiAdm := multiCtx.Value(mutationPathAdmissionKey{}).(*mutationPathAdmission)
		leaseA, leaseB := multiAdm.leases[0], multiAdm.leases[1]

		leaseB.entry.mu.Lock()
		leaseB.entry.holder = nil
		leaseB.entry.mu.Unlock()

		require.NoError(t, multiCtx.Err())
		require.NoError(t, mutationLockForcedErr(multiCtx))
		leave, commitErr = enterMutationDiskCommit(multiCtx)
		require.Nil(t, leave)
		require.ErrorIs(t, commitErr, errMutationLockForcedRelease)
		require.Equal(t, 0, leaseA.committing)
		require.Equal(t, 0, leaseB.committing)

		leaseB.entry.mu.Lock()
		leaseB.entry.holder = leaseB
		leaseB.entry.mu.Unlock()
		releaseMulti()
	})
	require.Equal(t, 0, mutationRefs(singlePath))
	require.Equal(t, 0, mutationRefs(pathA))
	require.Equal(t, 0, mutationRefs(pathB))
}

func TestMutationLockSiblingLeaseEvictedOutsideCommitSpan(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "sib_a.go")
	pathB := filepath.Join(dir, "sib_b.go")

	synctest.Test(t, func(t *testing.T) {
		s := &Server{ToolCallTimeout: 10 * time.Second}
		holderCtx := s.withMutationLockMeta(context.Background(), "rename_symbol", "mut-sib-1")
		heldCtx, release, err := acquireMutationPaths(holderCtx, []string{pathA, pathB})
		require.NoError(t, err)

		admission := heldCtx.Value(mutationPathAdmissionKey{}).(*mutationPathAdmission)
		require.Len(t, admission.leases, 2)

		// Force-release only the first lease outside any commit span; the
		// sibling lease on pathB must also be evicted immediately.
		admission.leases[0].forceRelease()
		require.Equal(t, 0, mutationRefs(pathA))
		require.Equal(t, 0, mutationRefs(pathB))
		require.ErrorIs(t, heldCtx.Err(), context.Canceled)
		require.ErrorIs(t, mutationLockForcedErr(heldCtx), errMutationLockForcedRelease)

		// Another writer acquires pathB immediately without waiting for the
		// original holder's release().
		_, nextRelease, nextErr := acquireMutationPath(context.Background(), pathB)
		require.NoError(t, nextErr)
		require.Equal(t, 1, mutationRefs(pathB))

		// Original release() must be a safe no-op that leaves the new holder intact.
		release()
		require.Equal(t, 0, mutationRefs(pathA))
		require.Equal(t, 1, mutationRefs(pathB))
		nextRelease()
	})
	require.Equal(t, 0, mutationRefs(pathA))
	require.Equal(t, 0, mutationRefs(pathB))
}

func TestMutationLockNoDeadlineAndReadOnlySkipTimer(t *testing.T) {
	t.Setenv(ToolCallTimeoutEnv, "off")
	dir := t.TempDir()
	target := filepath.Join(dir, "unbounded.go")
	readTarget := filepath.Join(dir, "readonly.go")

	synctest.Test(t, func(t *testing.T) {
		disabled := &Server{ToolCallTimeout: -1}
		holderCtx := disabled.withMutationLockMeta(context.Background(), "rename_symbol", "mut-unbounded")
		heldCtx, release, err := acquireMutationPath(holderCtx, target)
		require.NoError(t, err)
		admission := heldCtx.Value(mutationPathAdmissionKey{}).(*mutationPathAdmission)
		require.NotNil(t, admission.singleLease)
		require.Nil(t, admission.singleLease.timer)
		require.Nil(t, admission.cancel)

		// Holding well past DefaultToolCallTimeout with timeouts disabled and
		// no deadline must not trigger forced release.
		time.Sleep(2 * DefaultToolCallTimeout)
		synctest.Wait()
		require.NoError(t, heldCtx.Err())
		require.NoError(t, mutationLockForcedErr(heldCtx))
		release()

		// Read-side lock acquires never create a lease timer even when the
		// server has a short ToolCallTimeout.
		bounded := &Server{ToolCallTimeout: 5 * time.Second}
		readCtx := bounded.withMutationLockMeta(context.Background(), "edit_symbol", "mut-read")
		releaseRead, err := acquireMutationPathRead(readCtx, readTarget)
		require.NoError(t, err)

		mutationPathLocks.Lock()
		entry := mutationPathLocks.byPath[pathkey.MutationKey(readTarget)]
		mutationPathLocks.Unlock()
		require.NotNil(t, entry)
		entry.mu.Lock()
		require.NotNil(t, entry.holder)
		require.Nil(t, entry.holder.timer)
		entry.mu.Unlock()

		time.Sleep(10 * time.Second)
		synctest.Wait()
		require.True(t, entry.isHeld())
		releaseRead()
	})
	require.Equal(t, 0, mutationRefs(target))
	require.Equal(t, 0, mutationRefs(readTarget))
}

func TestMutationLockBatchPostWriteForcedReleaseReportsAbandonedFollowup(t *testing.T) {
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	s, root := setupTestServer(t)
	s.ToolCallTimeout = 5 * time.Second

	alpha := filepath.Join(root, "post_alpha.go")
	beta := filepath.Join(root, "post_beta.go")
	require.NoError(t, os.WriteFile(alpha, []byte("package p\nfunc Alpha() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(beta, []byte("package p\nfunc Beta() {}\n"), 0o644))

	synctest.Test(t, func(t *testing.T) {
		defer s.indexer.Close()
		betaStarted := make(chan struct{})
		releaseBetaOK := make(chan struct{})
		s.batchWriteOverride = func(path string, data []byte, perm os.FileMode) error {
			if filepath.Clean(path) == filepath.Clean(beta) {
				close(betaStarted)
				<-releaseBetaOK
			}
			return os.WriteFile(path, data, perm)
		}
		defer func() { s.batchWriteOverride = nil }()

		edits := []batchEditItem{
			{Op: "edit_file", Path: alpha, OldString: "func Alpha() {}", NewString: "func Alpha() { _ = 1 }"},
			{Op: "edit_file", Path: beta, OldString: "func Beta() {}", NewString: "func Beta() { _ = 2 }"},
		}
		batchDone := make(chan batchTransactionReceipt, 1)
		go func() {
			receipt, err := s.runBatchTransaction(context.Background(), edits, "txn-post-1")
			require.NoError(t, err)
			batchDone <- receipt
		}()

		<-betaStarted
		time.Sleep(7 * time.Second)
		synctest.Wait()
		close(releaseBetaOK)

		receipt := <-batchDone
		require.Equal(t, "committed", receipt.Status)
		require.Equal(t, "committed", receipt.DiskStatus)
		require.Equal(t, "untracked", receipt.GraphStatus)
		require.NotNil(t, receipt.CompletedAt)
		require.Contains(t, receipt.Error, "applied to disk")
		require.Contains(t, receipt.Error, "disk_status=committed")
		require.Contains(t, receipt.Error, "forcibly released")
		require.Contains(t, receipt.Error, "abandoned")

		alphaAfter, err := os.ReadFile(alpha)
		require.NoError(t, err)
		require.Contains(t, string(alphaAfter), "_ = 1")
		betaAfter, err := os.ReadFile(beta)
		require.NoError(t, err)
		require.Contains(t, string(betaAfter), "_ = 2")

		// Backups must have been cleaned up by finishBatchTransaction.
		require.NotEmpty(t, receipt.Files)
		txnDir := batchTransactionDir(receipt.TransactionID)
		for _, f := range receipt.Files {
			if f.Backup != "" {
				_, statErr := os.Stat(filepath.Join(txnDir, f.Backup))
				require.ErrorIs(t, statErr, os.ErrNotExist, "backup %s must be cleaned up", f.Backup)
			}
		}

		// Replaying the same transaction_id must recover the untracked graph
		// publication without repeating writes.
		s.batchWriteOverride = func(path string, _ []byte, _ os.FileMode) error {
			t.Fatalf("replay must not rewrite %s", path)
			return nil
		}
		replayed, err := s.runBatchTransaction(context.Background(), edits, "txn-post-1")
		require.NoError(t, err)
		require.Equal(t, "committed", replayed.Status)
		require.Equal(t, "committed", replayed.DiskStatus)
		require.NotEqual(t, "untracked", replayed.GraphStatus)
		synctest.Wait()
		settled, err := s.batchTransactionStatus(context.Background(), "txn-post-1")
		require.NoError(t, err)
		require.Equal(t, "fresh", settled.GraphStatus)
		for _, res := range settled.Results {
			require.True(t, res.Reindexed, "replayed file %s must be reindexed", res.FilePath)
		}
	})
	require.Equal(t, 0, mutationRefs(alpha))
	require.Equal(t, 0, mutationRefs(beta))
}

func TestMutationLockMultiFileRenamePartialApplyReportsAppliedAndNotApplied(t *testing.T) {
	s, root := setupTestServer(t)
	s.ToolCallTimeout = 5 * time.Second

	fileA := filepath.Join(root, "ren_a.go")
	fileB := filepath.Join(root, "ren_b.go")
	fileC := filepath.Join(root, "ren_c.go")
	origA := "package p\nfunc OldA() {}\n"
	origB := "package p\nfunc OldB() {}\n"
	origC := "package p\nfunc OldC() {}\n"
	require.NoError(t, os.WriteFile(fileA, []byte(origA), 0o644))
	require.NoError(t, os.WriteFile(fileB, []byte(origB), 0o644))
	require.NoError(t, os.WriteFile(fileC, []byte(origC), 0o644))

	synctest.Test(t, func(t *testing.T) {
		defer s.indexer.Close()
		commits := 0
		s.mutationPreCommitHook = func(_ *mutationCommitRecord) {
			commits++
			if commits == 2 {
				// Stall before fileB's disk write so maxHold fires between fileA and fileB.
				time.Sleep(6 * time.Second)
			}
		}
		defer func() { s.mutationPreCommitHook = nil }()

		ctx := s.withMutationLockMeta(context.Background(), "rename_symbol", "mut-ren-partial")
		ctx, release, err := acquireMutationPaths(ctx, []string{fileA, fileB, fileC})
		require.NoError(t, err)
		defer release()

		writes := []*renameFileWrite{
			{RelPath: "ren_a.go", AbsPath: fileA, Edits: 1, Old: []byte(origA), New: []byte("package p\nfunc NewA() {}\n")},
			{RelPath: "ren_b.go", AbsPath: fileB, Edits: 1, Old: []byte(origB), New: []byte("package p\nfunc NewB() {}\n")},
			{RelPath: "ren_c.go", AbsPath: fileC, Edits: 1, Old: []byte(origC), New: []byte("package p\nfunc NewC() {}\n")},
		}
		results := s.commitRenameWrites(ctx, writes, release)
		require.Len(t, results, 3)
		require.Equal(t, "applied", results[0]["status"])
		require.Equal(t, "failed", results[1]["status"])
		require.Contains(t, results[1]["error"], errMutationLockForcedRelease.Error())
		require.Equal(t, "not_applied", results[2]["status"])
		require.Equal(t, mutationDiskNotApplied, results[2]["disk_status"])

		aDisk, err := os.ReadFile(fileA)
		require.NoError(t, err)
		require.Contains(t, string(aDisk), "func NewA()")
		bDisk, err := os.ReadFile(fileB)
		require.NoError(t, err)
		require.Equal(t, origB, string(bDisk))
		cDisk, err := os.ReadFile(fileC)
		require.NoError(t, err)
		require.Equal(t, origC, string(cDisk))
	})
	require.Equal(t, 0, mutationRefs(fileA))
	require.Equal(t, 0, mutationRefs(fileB))
	require.Equal(t, 0, mutationRefs(fileC))
}
