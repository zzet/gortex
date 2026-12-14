package mcp

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestMutationLockTimeoutNamesHolderIdentityAndHoldTime(t *testing.T) {
	t.Run("explicit holder metadata", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "target.go")
		synctest.Test(t, func(t *testing.T) {
			holderCtx := withMutationLockMeta(context.Background(), mutationLockMeta{
				operation:  "edit_file",
				mutationID: "mut-stuck-1",
				maxHold:    30 * time.Second,
			})
			_, release, err := acquireMutationPath(holderCtx, target)
			require.NoError(t, err)
			defer release()

			waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			_, _, err = acquireMutationPath(waitCtx, target)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Contains(t, err.Error(), "operation=edit_file")
			require.Contains(t, err.Error(), "mutation_id=mut-stuck-1")
			require.Contains(t, err.Error(), "for 5s")

			rendered := mutationLockError("edit", err)
			require.Contains(t, rendered, "edit cancelled while waiting for exclusive file access:")
			require.Contains(t, rendered, "operation=edit_file")
			require.Contains(t, rendered, "mutation_id=mut-stuck-1")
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
			holderCtx := withMutationLockMeta(context.Background(), mutationLockMeta{
				operation:  "write_file",
				mutationID: "mut-cancel-1",
				maxHold:    10 * time.Second,
			})
			_, release, err := acquireMutationPath(holderCtx, target)
			require.NoError(t, err)
			defer release()

			// Waiter cancelled while queued before half maxHold.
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

			// Already-cancelled caller arriving past half maxHold still gets context.Canceled.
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
	target := filepath.Join(t.TempDir(), "stuck.go")
	synctest.Test(t, func(t *testing.T) {
		holderCtx := withMutationLockMeta(context.Background(), mutationLockMeta{
			operation:  "write_file",
			mutationID: "mut-slow-1",
			maxHold:    10 * time.Second,
		})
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
		require.Contains(t, err.Error(), "operation=write_file")
		require.Contains(t, err.Error(), "mutation_id=mut-slow-1")
		require.Contains(t, err.Error(), "held_for=5s")
		require.Contains(t, err.Error(), "max_hold=10s")

		rendered := mutationLockError("edit", err)
		require.Contains(t, rendered, "edit refused: retryable:")
		require.Contains(t, rendered, "mutation_id=mut-slow-1")
		require.Equal(t, 2, mutationRefs(target))

		// Releasing the holder unblocks the earlier queued waiter cleanly.
		release()
		require.NoError(t, <-waiterDone)
	})
	require.Equal(t, 0, mutationRefs(target))
}

func TestMutationLockMaxHoldReflectsRemainingDeadlineAfterWait(t *testing.T) {
	target := filepath.Join(t.TempDir(), "remaining.go")
	synctest.Test(t, func(t *testing.T) {
		firstCtx := withMutationLockMeta(context.Background(), mutationLockMeta{
			operation:  "edit_file",
			mutationID: "mut-first",
			maxHold:    30 * time.Second,
		})
		_, releaseFirst, err := acquireMutationPath(firstCtx, target)
		require.NoError(t, err)

		// Second writer has a 10s deadline and queues for 4s behind the first writer.
		secondAcquired := make(chan func(), 1)
		go func() {
			secondCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			secondCtx = withMutationLockMeta(secondCtx, mutationLockMeta{
				operation:  "edit_file",
				mutationID: "mut-second",
			})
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

func TestMutationLockMultiPathSharesAutoIDAndRollsBackOnRefusal(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.go")
	pathB := filepath.Join(dir, "b.go")

	t.Run("rolls back acquired paths when later path is refused", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			holderCtx := withMutationLockMeta(context.Background(), mutationLockMeta{
				operation:  "batch_edit",
				mutationID: "txn-42",
				maxHold:    10 * time.Second,
			})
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
			holderCtx := withMutationLockMeta(context.Background(), mutationLockMeta{
				operation: "rename_symbol",
				maxHold:   30 * time.Second,
			})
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

func TestMutationLockDiagnosticsThroughEditFileAndPendingSymbolTarget(t *testing.T) {
	s, root := setupTestServer(t)
	target := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(target, []byte("package p\nfunc F() {}\n"), 0o644))

	synctest.Test(t, func(t *testing.T) {
		holderCtx := withMutationLockMeta(context.Background(), mutationLockMeta{
			operation:  "edit_file",
			mutationID: "mut-handler-1",
			maxHold:    10 * time.Second,
		})
		_, release, err := acquireMutationPath(holderCtx, target)
		require.NoError(t, err)
		defer release()

		// Timeout through handleEditFile names the holder.
		timeoutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		req := mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "edit_file",
				Arguments: map[string]any{
					"path":       target,
					"old_string": "func F() {}",
					"new_string": "func F() { _ = 1 }",
				},
			},
		}
		res, err := s.handleEditFile(timeoutCtx, req)
		require.NoError(t, err)
		require.True(t, res.IsError)
		text := resultText(res)
		require.Contains(t, text, "operation=edit_file")
		require.Contains(t, text, "mutation_id=mut-handler-1")
		require.Contains(t, text, "for 2s")

		// Past half maxHold (6s >= 5s), new acquires get the retryable busy error.
		time.Sleep(4 * time.Second)
		res, err = s.handleEditFile(context.Background(), req)
		require.NoError(t, err)
		require.True(t, res.IsError)
		text = resultText(res)
		require.Contains(t, text, "edit refused: retryable:")
		require.Contains(t, text, "operation=edit_file")
		require.Contains(t, text, "mutation_id=mut-handler-1")
		require.Contains(t, text, "held_for=6s")

		_, _, symErr := s.pendingSymbolTarget(context.Background(), "main.go::F")
		require.ErrorIs(t, symErr, errMutationLockBusy)
		require.Contains(t, symErr.Error(), "mutation_id=mut-handler-1")
	})
}
