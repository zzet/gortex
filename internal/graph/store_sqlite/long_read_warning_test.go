package store_sqlite

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSQLiteLongReadWarningUsesConfiguredThresholdWithoutReclaim(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_LONG_READ_WARN_MS", "100")
	t.Setenv("GORTEX_SQLITE_READ_GATE", "on")
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	store, _ := openWALReclaimStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	store.db.SetMaxOpenConns(1)
	logs := captureReclaimLog(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	begin := func(statement string) (*sql.Tx, *gatedConn, time.Time) {
		tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback() })
		var count int
		require.NoError(t, tx.QueryRowContext(ctx, statement).Scan(&count))
		require.Zero(t, count)
		conn := activeWALReaderByStatement(t, store.readGate, statement)
		require.True(t, conn.entered.Load(), "query must hold a real gated transaction")
		return tx, conn, time.Unix(0, conn.since.Load())
	}
	warningCount := func(statement string) int {
		var count int
		label := strconv.Quote(statement)
		for _, line := range strings.Split(logs.String(), "\n") {
			lower := strings.ToLower(line)
			if strings.Contains(lower, "warn") && strings.Contains(lower, "read transaction") && strings.Contains(line, label) {
				count++
			}
		}
		return count
	}

	const threshold = 100 * time.Millisecond
	const shortSQL = `SELECT count(*) FROM nodes WHERE view_gen = 0`
	short, _, shortStart := begin(shortSQL)
	require.NoError(t, short.Rollback())
	require.Less(t, time.Since(shortStart), threshold, "short control crossed the reporting threshold")
	require.Zero(t, warningCount(shortSQL), "short read must not warn")

	const longSQL = `SELECT count(*) FROM nodes WHERE view_gen = 1`
	long, longOwner, longStart := begin(longSQL)
	require.Less(t, time.Since(longStart), threshold, "long control must start below the reporting threshold")
	require.Zero(t, warningCount(longSQL), "live read warned before the threshold")
	timer := time.NewTimer(time.Until(longStart.Add(threshold + 25*time.Millisecond)))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		t.Fatalf("bounded long-read hold did not complete: %v", ctx.Err())
	}
	require.GreaterOrEqual(t, time.Since(longStart), threshold)
	pool := store.db.Stats()
	require.Equal(t, 1, pool.MaxOpenConnections)
	require.Equal(t, 1, pool.OpenConnections)
	require.True(t, longOwner.entered.Load())
	require.Equal(t, longStart.UnixNano(), longOwner.since.Load())
	require.Equal(t, longSQL, longOwner.label.Load())
	require.NoError(t, long.Rollback())
	t.Logf("read pool immediately after rollback: in_use=%d", store.db.Stats().InUse)

	// A waiting pool user can receive the connection immediately on return.
	// Reacquire the sole physical checkout without SQL and check its identity
	// while it is reserved, so another reader cannot change the gate witness.
	checkoutCtx, cancelCheckout := context.WithTimeout(ctx, time.Second)
	defer cancelCheckout()
	checkout, err := store.db.Conn(checkoutCtx)
	require.NoError(t, err, "the labelled read must return its pool checkout")
	defer func() { require.NoError(t, checkout.Close()) }()
	var sameReader, entered, tracked bool
	require.NoError(t, checkout.Raw(func(raw any) error {
		reader, ok := raw.(*gatedConn)
		sameReader = ok && reader == longOwner
		if !sameReader {
			return nil
		}
		reader.gate.mu.Lock()
		entered = reader.entered.Load()
		_, tracked = reader.gate.conns[reader]
		reader.gate.mu.Unlock()
		return nil
	}))
	require.True(t, sameReader, "the returned driver connection must be the labelled reader")
	require.False(t, entered, "the labelled connection must have left the read gate")
	require.False(t, tracked, "the label's owner must no longer be tracked")
	now := time.Now()
	_, active := store.readGate.oldestReaderAtCheckpointStart(now, now)
	require.False(t, active, "read gate still records an active interval after release")
	require.Zero(t, store.WALReclaimStats().Attempts, "the warning must not need WAL reclaim")
	require.Zero(t, store.WALPassiveStats().Attempts, "the warning must not need a passive checkpoint")
	require.Zero(t, warningCount(shortSQL), "the short control must remain quiet")
	require.Equal(t, 1, warningCount(longSQL), "expected one warning naming the read held beyond the 100 ms override")
}
