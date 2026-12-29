package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// pinnedRollbackGrace is how long these tests let database/sql act on a
// cancelled context. A store that waits for nothing passes them however slow
// the machine is.
const pinnedRollbackGrace = 200 * time.Millisecond

const insertPinnedNode = `INSERT INTO nodes(view_gen,id,kind,name,file_path) VALUES (?,?,'Function','pinned','pinned.go')`

// pinWriter opens a generation bulk window, whose writers share one connection.
func pinWriter(t *testing.T, s *Store) (generationID int64) {
	t.Helper()
	generationID = reservedGeneration(t, s, "pinned-writer")
	opened, err := s.BeginGenerationBulkLoad(generationID)
	require.NoError(t, err)
	require.True(t, opened)
	t.Cleanup(func() { require.NoError(t, s.EndGenerationBulkLoad()) })
	return generationID
}

func receivePinned[T any](t *testing.T, from <-chan T, what string) (got T) {
	t.Helper()
	select {
	case got = <-from:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out: " + what)
	}
	return got
}

// TestCancelledWriteEndsBeforeTheNextPinnedWriter cancels a write on the pinned
// connection and keeps the end of its transaction waiting. The next writer must
// not start before that end.
func TestCancelledWriteEndsBeforeTheNextPinnedWriter(t *testing.T) {
	for _, tc := range []struct {
		name string
		// ended is whether SQLite has already ended the transaction, as it does
		// when a cancelled context interrupts an INSERT, UPDATE or DELETE.
		ended bool
		// maintenance starts the cancelled write as a maintenance write.
		maintenance bool
		// direct lets the next writer use the connection without a transaction.
		direct bool
	}{
		{name: "the next BEGIN finds the transaction"},
		{name: "the late ROLLBACK ends the next transaction", ended: true},
		{name: "the late ROLLBACK removes a direct write", direct: true},
		{name: "a maintenance write", maintenance: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openPayloadStore(t)
			generationID := pinWriter(t, s)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			s.writeMu.Lock()
			begin, releaseConn := s.beginWriteContext, func() {}
			if tc.maintenance {
				begin = func(ctx context.Context) (tx *sql.Tx, err error) {
					tx, releaseConn, err = s.beginMaintenanceWriteLocked(ctx)
					return tx, err
				}
			}
			cancelled, err := begin(ctx)
			require.NoError(t, err)
			_, err = cancelled.ExecContext(ctx, insertPinnedNode, generationID, "cancelled")
			require.NoError(t, err)
			if tc.ended {
				_, err = cancelled.ExecContext(ctx, `INSERT OR ROLLBACK`+insertPinnedNode[len(`INSERT`):], generationID, "cancelled")
				require.Error(t, err)
			}
			// The transaction can't end while a row of it is in use.
			rows, err := cancelled.QueryContext(ctx, `SELECT 'in use'`)
			require.NoError(t, err)
			require.True(t, rows.Next())
			var inUse sql.RawBytes
			require.NoError(t, rows.Scan(&inUse))
			require.NoError(t, rows.Err())
			release := sync.OnceFunc(func() { _ = rows.Close() })
			defer release()

			cancel()
			time.Sleep(pinnedRollbackGrace)
			go func() {
				defer s.writeMu.Unlock()
				defer releaseConn()
				_ = cancelled.Rollback()
			}()

			want := 2
			if tc.direct {
				want = 1
			}
			began, resume, written := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			go func() {
				s.writeMu.Lock()
				defer s.writeMu.Unlock()
				if tc.direct {
					_, err := s.execActiveWriteLocked(context.Background(), insertPinnedNode, generationID, "next-1")
					close(began)
					<-resume
					written <- err
					return
				}
				next, err := s.beginWriteContext(context.Background())
				if err == nil {
					defer func() { _ = next.Rollback() }()
					_, err = next.Exec(insertPinnedNode, generationID, "next-1")
				}
				close(began)
				<-resume
				if err == nil {
					_, err = next.Exec(insertPinnedNode, generationID, "next-2")
					err = errors.Join(err, next.Commit())
				}
				written <- err
			}()
			early := false
			select {
			case <-began:
				early = true
			case <-time.After(pinnedRollbackGrace):
			}
			release()
			if early {
				time.Sleep(pinnedRollbackGrace) // the late ROLLBACK
			}
			close(resume)
			err = receivePinned(t, written, "the next writer did not finish")

			stayed := countAtGeneration(t, s, "nodes", generationID)
			if err != nil {
				require.Zero(t, stayed, "rows stayed from a write that failed with: %v", err)
			} else {
				require.Equal(t, want, stayed, "rows of a write that succeeded")
			}
			require.NoError(t, err, "the next writer")
			require.False(t, early, "the next writer started before the cancelled transaction had ended")
		})
	}
}

// TestPreemptedQuantumEndsItsTransactionBeforeTheWriter runs a removal that
// gives way to a writer while both use the pinned connection. The removal must
// not hand the writer lock on before its transaction has ended.
func TestPreemptedQuantumEndsItsTransactionBeforeTheWriter(t *testing.T) {
	s, removed := quantumPayloadFixture(t)
	s.retirementQuantumOverride = time.Minute
	generationID := pinWriter(t, s)
	conn := s.bulkConn
	nodes := countAtGeneration(t, s, "nodes", removed)
	require.Positive(t, nodes)

	busy, resume := make(chan struct{}), make(chan struct{})
	admitted, written := make(chan struct{}), make(chan error, 1)
	observed := make(chan struct{})
	letGo := sync.OnceFunc(func() { close(resume) })
	defer letGo()
	giveWay := sync.OnceFunc(func() {
		// Nothing ends on a connection that is in use.
		go func() {
			_ = conn.Raw(func(any) error {
				close(busy)
				<-resume
				return nil
			})
		}()
		<-busy
		go func() {
			s.writeMu.Lock()
			defer s.writeMu.Unlock()
			close(admitted)
			tx, err := s.beginWriteContext(context.Background())
			if err == nil {
				defer func() { _ = tx.Rollback() }()
				_, err = tx.Exec(insertPinnedNode, generationID, "writer")
				err = errors.Join(err, tx.Commit())
			}
			written <- err
		}()
		for s.writeMu.waiting() == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(pinnedRollbackGrace)
		close(observed)
	})
	ctx := context.WithValue(quantumWalkFixedClock(t.Context()), payloadQuantumChunkObserverKey{}, func(int64) { giveWay() })
	done := make(chan error, 1)
	go func() {
		_, err := s.RetirePayloadGenerationQuantum(ctx, removed, nil)
		done <- err
	}()

	receivePinned(t, observed, "the removal did not reach a row")
	early := false
	select {
	case <-admitted:
		early = true
	case <-time.After(pinnedRollbackGrace):
	}
	letGo()
	require.ErrorIs(t, receivePinned(t, done, "the removal did not give way"), ErrPayloadRetirementWriteWanted)
	require.NoError(t, receivePinned(t, written, "the writer did not finish"))
	require.False(t, early, "the writer was let in before the removal's transaction had ended")
	require.Equal(t, nodes, countAtGeneration(t, s, "nodes", removed))
	require.Equal(t, 1, countAtGeneration(t, s, "nodes", generationID))
}
