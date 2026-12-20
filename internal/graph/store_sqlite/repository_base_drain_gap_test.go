package store_sqlite

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConfirmedBaseDrainWakesReclaimAfterWriterDemandClears(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	s, _, _ := seedLargeBaseDrainFixture(t, basePurgeNodeChunkSize+20)
	checkpoint, err := openWALReclaimCheckpointDB(s.dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, checkpoint.Close()) })
	_, err = checkpointWALOnceOn(t.Context(), checkpoint, "TRUNCATE")
	require.NoError(t, err)
	seedWALChurnTable(t, s)

	size := s.retirementLogBytes()
	require.Positive(t, size)
	cfg := walReclaimConfig{
		thresholdBytes: size * 3 / 4,
		ceilingBytes:   size * 8,
		readerWait:     time.Second,
		truncateBudget: walReclaimTruncateBudget,
	}
	s.walReclaim.update(func(stats *WALReclaimStats) {
		stats.ThresholdBytes, stats.CeilingBytes = cfg.thresholdBytes, cfg.ceilingBytes
	})
	synctest.Test(t, func(t *testing.T) {
		wake := make(chan struct{}, 1)
		s.walReclaimWake.Store(&wake)
		t.Cleanup(func() { s.walReclaimWake.Store(nil) })

		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		firstDemand, lastDemand := s.AnnounceWrite(), s.AnnounceWrite()
		t.Cleanup(firstDemand)
		t.Cleanup(lastDemand)
		committed := make(chan int, 1)
		done := make(chan error, 1)
		go func() {
			done <- s.DrainUnreferencedBaseRepoRowsGatedContext(ctx, "provider", nil, func(phase string, rows int) {
				if phase == "outgoing_edges" {
					committed <- rows
					cancel()
				}
			})
		}()
		t.Cleanup(func() {
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
		})
		// The drain has parked in the poll select. Both original startup
		// requests have therefore run and coalesced without any virtual time
		// passing. Only a new release request can refill the channel below.
		synctest.Wait()
		require.Len(t, wake, 1, "confirmed drain did not request reclaim at the soft mark")
		<-wake
		firstDemand()
		require.Empty(t, wake, "a remaining writer announcement must suppress the gap wake")

		readDone := s.AnnounceInteractiveRead()
		t.Cleanup(readDone)
		lastDemand()
		require.Empty(t, wake, "interactive read demand must suppress the gap wake")
		readDone()

		lastDemand = s.AnnounceWrite()
		t.Cleanup(lastDemand)
		require.NoError(t, s.writeMu.LockContext(ctx))
		lastDemand()
		wokeWhileHeld := len(wake) != 0
		s.writeMu.Unlock()
		require.False(t, wokeWhileHeld, "the last announcement clearing while the token is held is not an idle gap")
		select {
		case <-wake:
		default:
			t.Fatal("returning the writer token did not immediately wake the confirmed drain's pending reclaim")
		}

		outcome := s.reclaimWALAttempt(cfg, checkpoint, s.dbPath+"-wal")
		require.Equal(t, walReclaimReset, outcome.outcome, "%s", outcome.reason)
		require.False(t, outcome.hardCap)
		select {
		case rows := <-committed:
			require.Positive(t, rows, "confirmed drain must commit outgoing rows after the reset")
		case <-ctx.Done():
			t.Fatal("confirmed drain committed no outgoing rows after reclaim")
		}
	})
}
