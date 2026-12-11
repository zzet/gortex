package store_sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBulkQueryAdmissionSurvivesFailedSealAndAbort(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "graph.db"))
	require.NoError(t, err)
	defer s.Close()
	require.False(t, s.BulkQueryIndexesUnavailable())
	require.True(t, s.BeginCoordinatedBulkLoad())
	require.True(t, s.BulkQueryIndexesUnavailable())
	// Real DDL failure persists across the seal and the asynchronous repair.
	_, err = s.bulkConn.ExecContext(context.Background(), "CREATE TABLE nodes_by_name (blocked INTEGER)")
	require.NoError(t, err)
	require.Error(t, s.EndCoordinatedBulkLoad())
	require.True(t, s.BulkQueryIndexesUnavailable())
	require.NoError(t, s.AbortCoordinatedBulkLoad())
	require.Eventually(t, func() bool { return !s.BulkQueryIndexesUnavailable() }, 5*time.Second, time.Millisecond, "first failed background repair must reopen slow reads")
	require.NotEmpty(t, s.denseIndexesMissingNames(), "fallback must preserve repair debt")
	_, err = s.writerDB.Exec("DROP TABLE nodes_by_name")
	require.NoError(t, err)
	require.NoError(t, s.repairDenseIndexes(context.Background()))
	require.False(t, s.BulkQueryIndexesUnavailable(), "repair must reopen admission without a restart")
}

func TestBulkQueryAdmissionLowSpaceFallback(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "graph.db"))
	require.NoError(t, err)
	defer s.Close()
	diskAvail := func(string) (uint64, error) { return 0, nil }
	s.denseRepairDiskAvail.Store(&diskAvail)
	ready := make(chan struct{}, 4)
	s.SetBulkQueryReadyCallback(func() { ready <- struct{}{} })
	require.True(t, s.BeginCoordinatedBulkLoad())
	s.allowBulkQueryFallback(s.bulkQueryWindow.Load())
	require.True(t, s.BulkQueryIndexesUnavailable(), "an open window must remain gated")
	require.NoError(t, s.AbortCoordinatedBulkLoad())
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("low-space skip did not wake waiting queries")
	}
	require.False(t, s.BulkQueryIndexesUnavailable())
	require.NotEmpty(t, s.denseIndexesMissingNames())
	missing := s.denseIndexesMissingRecord()
	require.NoError(t, s.repairDenseIndex(context.Background(), missing[0]))
	require.False(t, s.BulkQueryIndexesUnavailable(), "partial repair must not reclose admission")
	require.NoError(t, s.repairDenseIndexes(context.Background()))
	s.notifyBulkQueryReady()
	select {
	case <-ready:
		t.Fatal("repair after fallback sent duplicate readiness")
	default:
	}
	require.True(t, s.BeginCoordinatedBulkLoad())
	require.True(t, s.BulkQueryIndexesUnavailable(), "a new cold window must reset fallback")
	require.NoError(t, s.EndCoordinatedBulkLoad())
}

func TestBulkQueryAdmissionIgnoresEarlierWindowFailure(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "graph.db"))
	require.NoError(t, err)
	defer s.Close()
	require.True(t, s.BeginCoordinatedBulkLoad())
	previous := s.bulkQueryWindow.Load()
	require.NoError(t, s.EndCoordinatedBulkLoad())
	require.True(t, s.BeginCoordinatedBulkLoad())
	// Close without scheduling maintenance to deterministically model an old
	// attempt completing after a new window has opened and aborted.
	_, err = s.abortCoordinatedBulkLoadLocked()
	require.NoError(t, err)
	s.allowBulkQueryFallback(previous)
	require.True(t, s.BulkQueryIndexesUnavailable())
	s.allowBulkQueryFallback(s.bulkQueryWindow.Load())
	require.False(t, s.BulkQueryIndexesUnavailable())
}

func TestBulkQueryAdmissionReadyCallbackOutsideWriter(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "graph.db"))
	require.NoError(t, err)
	defer s.Close()
	callbacks := make(chan error, 2)
	s.SetBulkQueryReadyCallback(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		err := s.writeMu.LockContext(ctx)
		if err == nil {
			s.writeMu.Unlock()
		}
		callbacks <- err
	})
	require.True(t, s.BeginCoordinatedBulkLoad())
	require.NoError(t, s.EndCoordinatedBulkLoad())
	select {
	case err := <-callbacks:
		require.NoError(t, err, "readiness callback must run outside the writer gate")
	default:
		t.Fatal("index restoration did not publish readiness")
	}
	require.NoError(t, s.EndCoordinatedBulkLoad())
	select {
	case <-callbacks:
		t.Fatal("idempotent end published duplicate readiness")
	default:
	}
}

func TestBulkQueryAdmissionNonblockingDuringSeal(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "graph.db"))
	require.NoError(t, err)
	defer s.Close()
	require.True(t, s.BeginCoordinatedBulkLoad())
	restore := s.SetBulkSealHookForTest(func(string) error {
		// The seal holds writeMu; admission must not queue behind it.
		done := make(chan bool, 1)
		go func() { done <- s.BulkQueryIndexesUnavailable() }()
		select {
		case blocked := <-done:
			if !blocked {
				return errors.New("query admitted during index seal")
			}
		case <-time.After(time.Second):
			return errors.New("admission waited for the writer")
		}
		return nil
	})
	defer restore()
	require.NoError(t, s.EndCoordinatedBulkLoad())
	require.False(t, s.BulkQueryIndexesUnavailable())
}
