package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/pathkey"
)

func TestMutationLockMetaReusesContext(t *testing.T) {
	s := &Server{ToolCallTimeout: 30 * time.Second}
	ctx := s.withMutationLockMeta(context.Background(), "edit_file", "mutation-1")
	require.Same(t, ctx, s.withMutationLockMeta(ctx, "edit_file", "mutation-1"))
	require.Same(t, ctx, s.withMutationLockMeta(ctx, "", ""))
	require.Equal(t, 30*time.Second, mutationLockMetaFrom(ctx).maxHold)
}

func TestAcquireMutationPathReentryAndRelease(t *testing.T) {
	target := filepath.Join(t.TempDir(), "target.go")
	key := pathkey.MutationKey(target)
	ctx, release, err := acquireMutationPath(context.Background(), target)
	require.NoError(t, err)
	defer release()
	require.True(t, mutationPathAdmitted(ctx, key))

	reentered, releaseReentry, err := acquireMutationPath(ctx, target)
	require.NoError(t, err)
	require.Same(t, ctx, reentered)
	releaseReentry()
	require.True(t, mutationPathAdmitted(ctx, key))

	release()
	release()
	require.False(t, mutationPathAdmitted(ctx, key))
	require.Equal(t, 0, mutationRefs(target))
}

func TestMutationLockLazySequenceStableAcrossWaiters(t *testing.T) {
	target := filepath.Join(t.TempDir(), "target.go")
	_, release, err := acquireMutationPath(context.Background(), target)
	require.NoError(t, err)
	defer release()

	mutationPathLocks.Lock()
	entry := mutationPathLocks.byPath[pathkey.MutationKey(target)]
	mutationPathLocks.Unlock()
	require.NotNil(t, entry)
	entry.mu.Lock()
	require.NotNil(t, entry.holder)
	seq := entry.holder.mutationSeq
	entry.mu.Unlock()
	require.Zero(t, seq)

	waitCtx, cancel := context.WithCancel(context.Background())
	cancel()
	var firstID string
	for i := 0; i < 2; i++ {
		_, _, err := acquireMutationPath(waitCtx, target)
		var waitErr *mutationLockWaitError
		require.ErrorAs(t, err, &waitErr)
		id := waitErr.holder.mutationIDLabel()
		require.Regexp(t, `^lock-[1-9][0-9]*$`, id)
		if i == 0 {
			firstID = id
		} else {
			require.Equal(t, firstID, id)
		}
	}
}

func TestMutationLockTimeoutNamesHolderIdentityAndHoldTime(t *testing.T) {
	t.Run("explicit holder metadata", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "target.go")
		synctest.Test(t, func(t *testing.T) {
			s := &Server{ToolCallTimeout: 30 * time.Second}
			holderCtx := s.withMutationLockMeta(context.Background(), "edit_file", "mut-slow-1")
			_, release, err := acquireMutationPath(holderCtx, target)
			require.NoError(t, err)
			defer release()

			waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			_, _, err = acquireMutationPath(waitCtx, target)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Contains(t, err.Error(), "operation=edit_file")
			require.Contains(t, err.Error(), "mutation_id=mut-slow-1")
			require.Contains(t, err.Error(), "for 5s")

			rendered := mutationLockError("edit", err)
			require.Contains(t, rendered, "edit cancelled while waiting for exclusive file access:")
			require.Contains(t, rendered, "operation=edit_file")
			require.Contains(t, rendered, "mutation_id=mut-slow-1")
			require.Contains(t, rendered, "for 5s")
			require.Equal(t, 1, mutationRefs(target))
		})
		require.Equal(t, 0, mutationRefs(target))
	})

	t.Run("default holder metadata", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "default.go")
		synctest.Test(t, func(t *testing.T) {
			_, release, err := acquireMutationPath(context.Background(), target)
			require.NoError(t, err)
			defer release()

			waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			_, _, err = acquireMutationPath(waitCtx, target)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Contains(t, err.Error(), "operation=unknown")
			require.Regexp(t, regexp.MustCompile(`mutation_id=lock-\d+`), err.Error())
			require.Contains(t, err.Error(), "for 2s")
		})
		require.Equal(t, 0, mutationRefs(target))
	})

	t.Run("canceled context preserves context.Canceled even past half maxHold", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "cancel.go")
		synctest.Test(t, func(t *testing.T) {
			s := &Server{ToolCallTimeout: 10 * time.Second}
			holderCtx := s.withMutationLockMeta(context.Background(), "write_file", "mut-cancel-1")
			_, release, err := acquireMutationPath(holderCtx, target)
			require.NoError(t, err)
			defer release()

			waitCtx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				_, _, waitErr := acquireMutationPath(waitCtx, target)
				done <- waitErr
			}()
			synctest.Wait()
			time.Sleep(3 * time.Second)
			cancel()
			err = <-done
			require.ErrorIs(t, err, context.Canceled)
			require.Contains(t, err.Error(), "operation=write_file")
			require.Contains(t, err.Error(), "mutation_id=mut-cancel-1")
			require.Contains(t, err.Error(), "for 3s")

			time.Sleep(3 * time.Second)
			alreadyCanceled, cancelNow := context.WithCancel(context.Background())
			cancelNow()
			_, _, err = acquireMutationPath(alreadyCanceled, target)
			require.ErrorIs(t, err, context.Canceled)
			require.NotErrorIs(t, err, errMutationLockBusy)
			require.Contains(t, err.Error(), "operation=write_file")
			require.Contains(t, err.Error(), "mutation_id=mut-cancel-1")
			require.Contains(t, err.Error(), "for 6s")
			require.Equal(t, 1, mutationRefs(target))
		})
		require.Equal(t, 0, mutationRefs(target))
	})
}

func TestMutationLockRefusesNewAcquiresPastHalfMaxHold(t *testing.T) {
	target := filepath.Join(t.TempDir(), "slow.go")
	synctest.Test(t, func(t *testing.T) {
		s := &Server{ToolCallTimeout: 10 * time.Second}
		holderCtx := s.withMutationLockMeta(context.Background(), "write_file", "mut-slow-1")
		_, release, err := acquireMutationPath(holderCtx, target)
		require.NoError(t, err)

		// Before half maxHold (4s < 5s), a waiter queues normally instead of
		// being refused early.
		time.Sleep(4 * time.Second)
		waiterDone := make(chan error, 1)
		go func() {
			waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			_, rel, waitErr := acquireMutationPath(waitCtx, target)
			if rel != nil {
				rel()
			}
			waiterDone <- waitErr
		}()
		synctest.Wait()
		require.Equal(t, 2, mutationRefs(target))

		// At half maxHold (5s == 10s/2), new acquires are refused immediately
		// without waiting for their own deadline.
		time.Sleep(1 * time.Second)
		refuseStart := time.Now()
		newCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _, err = acquireMutationPath(newCtx, target)
		require.Equal(t, time.Duration(0), time.Since(refuseStart))
		require.ErrorIs(t, err, errMutationLockBusy)
		require.Contains(t, err.Error(), "exclusive file lock busy: held past half its max hold")
		require.NotContains(t, err.Error(), "stuck writer")
		require.Contains(t, err.Error(), "operation=write_file")
		require.Contains(t, err.Error(), "mutation_id=mut-slow-1")
		require.Contains(t, err.Error(), "held_for=5s")
		require.Contains(t, err.Error(), "max_hold=10s")

		rendered := mutationLockError("edit", err)
		require.Contains(t, rendered, "edit refused: exclusive file lock busy: held past half its max hold")
		require.Contains(t, rendered, "mutation_id=mut-slow-1")
		require.Equal(t, 2, mutationRefs(target))

		release()
		require.NoError(t, <-waiterDone)
	})
	require.Equal(t, 0, mutationRefs(target))
}

func TestMutationLockMaxHoldReflectsRemainingDeadlineAfterWait(t *testing.T) {
	target := filepath.Join(t.TempDir(), "remaining.go")
	synctest.Test(t, func(t *testing.T) {
		firstSrv := &Server{ToolCallTimeout: 30 * time.Second}
		firstCtx := firstSrv.withMutationLockMeta(context.Background(), "edit_file", "mut-first")
		_, releaseFirst, err := acquireMutationPath(firstCtx, target)
		require.NoError(t, err)

		// Second writer has a 10s deadline and queues for 4s behind the first writer.
		secondAcquired := make(chan func(), 1)
		go func() {
			secondSrv := &Server{ToolCallTimeout: 30 * time.Second}
			secondCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			secondCtx = secondSrv.withMutationLockMeta(secondCtx, "edit_file", "mut-second")
			_, rel, waitErr := acquireMutationPath(secondCtx, target)
			require.NoError(t, waitErr)
			secondAcquired <- rel
		}()
		synctest.Wait()

		time.Sleep(4 * time.Second)
		releaseFirst()
		releaseSecond := <-secondAcquired
		defer releaseSecond()

		// Remaining deadline at acquisition was 6s (half = 3s), not the pre-wait 10s.
		time.Sleep(3 * time.Second)
		_, _, err = acquireMutationPath(context.Background(), target)
		require.ErrorIs(t, err, errMutationLockBusy)
		require.Contains(t, err.Error(), "mutation_id=mut-second")
		require.Contains(t, err.Error(), "held_for=3s")
		require.Contains(t, err.Error(), "max_hold=6s")
	})
	require.Equal(t, 0, mutationRefs(target))
}

func TestWithMutationLockMetaFallbackOrder(t *testing.T) {
	t.Setenv(ToolCallTimeoutEnv, "off")
	target := filepath.Join(t.TempDir(), "unbounded.go")
	synctest.Test(t, func(t *testing.T) {
		configured := &Server{ToolCallTimeout: 12 * time.Second}
		meta := mutationLockMetaFrom(configured.withMutationLockMeta(context.Background(), "edit_file", "m1"))
		require.Equal(t, 12*time.Second, meta.maxHold)

		disabled := &Server{ToolCallTimeout: -1}
		deadlineCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		meta = mutationLockMetaFrom(disabled.withMutationLockMeta(deadlineCtx, "edit_file", "m2"))
		require.Equal(t, 8*time.Second, meta.maxHold)

		meta = mutationLockMetaFrom(disabled.withMutationLockMeta(context.Background(), "edit_file", "m3"))
		require.Equal(t, time.Duration(0), meta.maxHold)

		// With tool timeouts disabled and no context deadline, holding past
		// DefaultToolCallTimeout must not trigger half-hold refusal.
		holderCtx := disabled.withMutationLockMeta(context.Background(), "rename_symbol", "m4")
		_, release, err := acquireMutationPath(holderCtx, target)
		require.NoError(t, err)

		time.Sleep(DefaultToolCallTimeout + 30*time.Second)
		waiterDone := make(chan error, 1)
		go func() {
			_, rel, waitErr := acquireMutationPath(context.Background(), target)
			if rel != nil {
				rel()
			}
			waiterDone <- waitErr
		}()
		synctest.Wait()
		require.Equal(t, 2, mutationRefs(target))
		release()
		require.NoError(t, <-waiterDone)
	})
}

func TestMutationLockMultiPathSharesAutoIDAndRollsBackOnRefusal(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.go")
	pathB := filepath.Join(dir, "b.go")

	t.Run("rolls back acquired paths when later path is refused", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &Server{ToolCallTimeout: 10 * time.Second}
			holderCtx := s.withMutationLockMeta(context.Background(), "batch_edit", "txn-42")
			_, releaseB, err := acquireMutationPath(holderCtx, pathB)
			require.NoError(t, err)
			defer releaseB()

			time.Sleep(6 * time.Second)

			_, _, err = acquireMutationPaths(context.Background(), []string{pathA, pathB})
			require.ErrorIs(t, err, errMutationLockBusy)
			require.Contains(t, err.Error(), "operation=batch_edit")
			require.Contains(t, err.Error(), "mutation_id=txn-42")
			require.Contains(t, err.Error(), "held_for=6s")
			require.Equal(t, 0, mutationRefs(pathA))
			require.Equal(t, 1, mutationRefs(pathB))
		})
		require.Equal(t, 0, mutationRefs(pathB))
	})

	t.Run("shared generated mutation id across multi-path acquire", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &Server{ToolCallTimeout: 30 * time.Second}
			holderCtx := s.withMutationLockMeta(context.Background(), "rename_symbol", "")
			_, release, err := acquireMutationPaths(holderCtx, []string{pathA, pathB})
			require.NoError(t, err)
			defer release()

			ctxA, cancelA := context.WithTimeout(context.Background(), 1*time.Second)
			defer cancelA()
			_, _, errA := acquireMutationPath(ctxA, pathA)
			require.ErrorIs(t, errA, context.DeadlineExceeded)

			ctxB, cancelB := context.WithTimeout(context.Background(), 1*time.Second)
			defer cancelB()
			_, _, errB := acquireMutationPath(ctxB, pathB)
			require.ErrorIs(t, errB, context.DeadlineExceeded)

			re := regexp.MustCompile(`mutation_id=(lock-\d+)`)
			mA := re.FindStringSubmatch(errA.Error())
			mB := re.FindStringSubmatch(errB.Error())
			require.Len(t, mA, 2)
			require.Len(t, mB, 2)
			require.Equal(t, mA[1], mB[1])
		})
		require.Equal(t, 0, mutationRefs(pathA))
		require.Equal(t, 0, mutationRefs(pathB))
	})
}

func TestMutationLockDiagnosticsThroughToolsAndBatchEdit(t *testing.T) {
	s, root := setupTestServer(t)
	s.ToolCallTimeout = 10 * time.Second
	other := filepath.Join(root, "alpha.go")
	target := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(other, []byte("package p\nfunc Alpha() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(target, []byte("package p\nfunc F() {}\n"), 0o644))

	synctest.Test(t, func(t *testing.T) {
		holderCtx := s.withMutationLockMeta(context.Background(), "edit_file", "mut-handler-1")
		_, release, err := acquireMutationPath(holderCtx, target)
		require.NoError(t, err)
		defer release()

		// Timeout through handleEditFile keeps its plain text shape with holder appended.
		timeoutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		editReq := mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "edit_file",
				Arguments: map[string]any{
					"path":       target,
					"old_string": "func F() {}",
					"new_string": "func F() { _ = 1 }",
				},
			},
		}
		res, err := s.handleEditFile(timeoutCtx, editReq)
		require.NoError(t, err)
		require.True(t, res.IsError)
		text := resultText(res)
		require.Contains(t, text, "edit cancelled while waiting for exclusive file access:")
		require.Contains(t, text, "operation=edit_file")
		require.Contains(t, text, "mutation_id=mut-handler-1")
		require.Contains(t, text, "for 2s")

		// Past half maxHold (6s >= 5s), single-file tools return typed ErrCodeFileLockBusy.
		time.Sleep(4 * time.Second)
		res, err = s.handleEditFile(context.Background(), editReq)
		require.NoError(t, err)
		require.True(t, res.IsError)
		var refusal StructuredError
		require.NoError(t, json.Unmarshal([]byte(resultText(res)), &refusal))
		require.Equal(t, ErrCodeFileLockBusy, refusal.ErrorCode)
		require.True(t, refusal.Retriable)
		require.Contains(t, refusal.Message, "exclusive file lock busy: held past half its max hold")
		require.Contains(t, refusal.Message, "operation=edit_file")
		require.Contains(t, refusal.Message, "mutation_id=mut-handler-1")
		require.Equal(t, "edit_file", refusal.Data["operation"])
		require.Equal(t, "mut-handler-1", refusal.Data["mutation_id"])
		require.Equal(t, "6s", refusal.Data["held_for"])
		require.Equal(t, "10s", refusal.Data["max_hold"])
		require.Equal(t, mutationDiskNotApplied, refusal.Data["disk_status"])
		require.Equal(t, false, refusal.Data["delivery_unknown"])

		writeReq := mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "write_file",
				Arguments: map[string]any{
					"path":    target,
					"content": "package p\nfunc F() { _ = 2 }\n",
				},
			},
		}
		res, err = s.handleWriteFile(context.Background(), writeReq)
		require.NoError(t, err)
		require.True(t, res.IsError)
		var writeRefusal StructuredError
		require.NoError(t, json.Unmarshal([]byte(resultText(res)), &writeRefusal))
		require.Equal(t, ErrCodeFileLockBusy, writeRefusal.ErrorCode)
		require.True(t, writeRefusal.Retriable)
		require.Equal(t, "mut-handler-1", writeRefusal.Data["mutation_id"])

		// Batch edit marks the busy file's row with ErrCodeFileLockBusy and retriable=true.
		batchReq := mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "batch_edit",
				Arguments: map[string]any{
					"format": "json",
					"edits": []any{
						map[string]any{"op": "edit_file", "path": other, "old_string": "func Alpha() {}", "new_string": "func Alpha() { _ = 1 }"},
						map[string]any{"op": "edit_file", "path": target, "old_string": "func F() {}", "new_string": "func F() { _ = 1 }"},
					},
				},
			},
		}
		res, err = s.handleBatchEdit(context.Background(), batchReq)
		require.NoError(t, err)
		var batch map[string]any
		require.NoError(t, json.Unmarshal([]byte(resultText(res)), &batch))
		require.Equal(t, "aborted", batch["status"])
		require.Equal(t, "unchanged", batch["disk_status"])
		results, ok := batch["results"].([]any)
		require.True(t, ok)
		require.Len(t, results, 2)
		firstRow := results[0].(map[string]any)
		secondRow := results[1].(map[string]any)
		require.Equal(t, "skipped", firstRow["status"])
		require.Equal(t, "failed", secondRow["status"])
		require.Equal(t, string(ErrCodeFileLockBusy), secondRow["error_code"])
		require.Equal(t, true, secondRow["retriable"])
		require.Contains(t, secondRow["error"], "operation=edit_file")
		require.Contains(t, secondRow["error"], "mutation_id=mut-handler-1")
		require.Contains(t, secondRow["error"], "held_for=6s")

		_, _, symErr := s.pendingSymbolTarget(context.Background(), "main.go::F")
		require.ErrorIs(t, symErr, errMutationLockBusy)
		require.Contains(t, symErr.Error(), "mutation_id=mut-handler-1")
	})
}
