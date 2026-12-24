#!/bin/bash
# TestPerformanceReclaimBoundsTheLogUnderOverlappingAnnouncements depends on how fast the disk is: it writes for 15 seconds and expects the
# log to stay below 64 MiB. Does it fail more often with the change below (the end of a cancelled write on the shared connection) than
# without it? Two test programs, one per version. First each version alone, 15 times, taking turns; then both at the same time, 15 times,
# so that both have the same busy disk.
# Rule, written before the numbers: when both versions fail, or neither does, the change has nothing to do with it. When only the version
# with the change fails, its cause has to be found.
set -uo pipefail
export LC_ALL=C
N=${N:-15}; T=$(mktemp -d); S=./internal/graph/store_sqlite; NAME=TestPerformanceReclaimBoundsTheLogUnderOverlappingAnnouncements
step() { echo "== $(date '+%T') $*"; }
go version; git log --format='  %h %s' -1 'HEAD^'
step "two test programs"
go test -c -o "$T/without.exe" $S || { echo "RESULT BAD, the version without the change doesn't build"; exit 1; }
cat > "$T/change.patch" <<'EOF_PATCH'
diff --git a/internal/graph/store_sqlite/bulk_conn_rollback_test.go b/internal/graph/store_sqlite/bulk_conn_rollback_test.go
new file mode 100644
index 000000000..153b583bb
--- /dev/null
+++ b/internal/graph/store_sqlite/bulk_conn_rollback_test.go
@@ -0,0 +1,218 @@
+package store_sqlite
+
+import (
+	"context"
+	"database/sql"
+	"errors"
+	"sync"
+	"testing"
+	"time"
+
+	"github.com/stretchr/testify/require"
+)
+
+// pinnedRollbackGrace is how long these tests let database/sql act on a
+// cancelled context. A store that waits for nothing passes them however slow
+// the machine is.
+const pinnedRollbackGrace = 200 * time.Millisecond
+
+const insertPinnedNode = `INSERT INTO nodes(view_gen,id,kind,name,file_path) VALUES (?,?,'Function','pinned','pinned.go')`
+
+// pinWriter opens a generation bulk window, whose writers share one connection.
+func pinWriter(t *testing.T, s *Store) (generationID int64) {
+	t.Helper()
+	generationID = reservedGeneration(t, s, "pinned-writer")
+	opened, err := s.BeginGenerationBulkLoad(generationID)
+	require.NoError(t, err)
+	require.True(t, opened)
+	t.Cleanup(func() { require.NoError(t, s.EndGenerationBulkLoad()) })
+	return generationID
+}
+
+func receivePinned[T any](t *testing.T, from <-chan T, what string) (got T) {
+	t.Helper()
+	select {
+	case got = <-from:
+	case <-time.After(30 * time.Second):
+		t.Fatal("timed out: " + what)
+	}
+	return got
+}
+
+// TestCancelledWriteEndsBeforeTheNextPinnedWriter cancels a write on the pinned
+// connection and keeps the end of its transaction waiting. The next writer must
+// not start before that end.
+func TestCancelledWriteEndsBeforeTheNextPinnedWriter(t *testing.T) {
+	for _, tc := range []struct {
+		name string
+		// ended is whether SQLite has already ended the transaction, as it does
+		// when a cancelled context interrupts an INSERT, UPDATE or DELETE.
+		ended bool
+		// maintenance starts the cancelled write as a maintenance write.
+		maintenance bool
+		// direct lets the next writer use the connection without a transaction.
+		direct bool
+	}{
+		{name: "the next BEGIN finds the transaction"},
+		{name: "the late ROLLBACK ends the next transaction", ended: true},
+		{name: "the late ROLLBACK removes a direct write", direct: true},
+		{name: "a maintenance write", maintenance: true},
+	} {
+		t.Run(tc.name, func(t *testing.T) {
+			s := openPayloadStore(t)
+			generationID := pinWriter(t, s)
+			ctx, cancel := context.WithCancel(t.Context())
+			defer cancel()
+
+			s.writeMu.Lock()
+			begin, releaseConn := s.beginWriteContext, func() {}
+			if tc.maintenance {
+				begin = func(ctx context.Context) (tx *sql.Tx, err error) {
+					tx, releaseConn, err = s.beginMaintenanceWriteLocked(ctx)
+					return tx, err
+				}
+			}
+			cancelled, err := begin(ctx)
+			require.NoError(t, err)
+			_, err = cancelled.ExecContext(ctx, insertPinnedNode, generationID, "cancelled")
+			require.NoError(t, err)
+			if tc.ended {
+				_, err = cancelled.ExecContext(ctx, `INSERT OR ROLLBACK`+insertPinnedNode[len(`INSERT`):], generationID, "cancelled")
+				require.Error(t, err)
+			}
+			// The transaction can't end while a row of it is in use.
+			rows, err := cancelled.QueryContext(ctx, `SELECT 'in use'`)
+			require.NoError(t, err)
+			require.True(t, rows.Next())
+			var inUse sql.RawBytes
+			require.NoError(t, rows.Scan(&inUse))
+			require.NoError(t, rows.Err())
+			release := sync.OnceFunc(func() { _ = rows.Close() })
+			defer release()
+
+			cancel()
+			time.Sleep(pinnedRollbackGrace)
+			go func() {
+				defer s.writeMu.Unlock()
+				defer releaseConn()
+				_ = cancelled.Rollback()
+			}()
+
+			want := 2
+			if tc.direct {
+				want = 1
+			}
+			began, resume, written := make(chan struct{}), make(chan struct{}), make(chan error, 1)
+			go func() {
+				s.writeMu.Lock()
+				defer s.writeMu.Unlock()
+				if tc.direct {
+					_, err := s.execActiveWriteLocked(context.Background(), insertPinnedNode, generationID, "next-1")
+					close(began)
+					<-resume
+					written <- err
+					return
+				}
+				next, err := s.beginWriteContext(context.Background())
+				if err == nil {
+					defer func() { _ = next.Rollback() }()
+					_, err = next.Exec(insertPinnedNode, generationID, "next-1")
+				}
+				close(began)
+				<-resume
+				if err == nil {
+					_, err = next.Exec(insertPinnedNode, generationID, "next-2")
+					err = errors.Join(err, next.Commit())
+				}
+				written <- err
+			}()
+			early := false
+			select {
+			case <-began:
+				early = true
+			case <-time.After(pinnedRollbackGrace):
+			}
+			release()
+			if early {
+				time.Sleep(pinnedRollbackGrace) // the late ROLLBACK
+			}
+			close(resume)
+			err = receivePinned(t, written, "the next writer did not finish")
+
+			stayed := countAtGeneration(t, s, "nodes", generationID)
+			if err != nil {
+				require.Zero(t, stayed, "rows stayed from a write that failed with: %v", err)
+			} else {
+				require.Equal(t, want, stayed, "rows of a write that succeeded")
+			}
+			require.NoError(t, err, "the next writer")
+			require.False(t, early, "the next writer started before the cancelled transaction had ended")
+		})
+	}
+}
+
+// TestPreemptedQuantumEndsItsTransactionBeforeTheWriter runs a removal that
+// gives way to a writer while both use the pinned connection. The removal must
+// not hand the writer lock on before its transaction has ended.
+func TestPreemptedQuantumEndsItsTransactionBeforeTheWriter(t *testing.T) {
+	s, removed := quantumPayloadFixture(t)
+	s.retirementQuantumOverride = time.Minute
+	generationID := pinWriter(t, s)
+	conn := s.bulkConn
+	nodes := countAtGeneration(t, s, "nodes", removed)
+	require.Positive(t, nodes)
+
+	busy, resume := make(chan struct{}), make(chan struct{})
+	admitted, written := make(chan struct{}), make(chan error, 1)
+	observed := make(chan struct{})
+	letGo := sync.OnceFunc(func() { close(resume) })
+	defer letGo()
+	giveWay := sync.OnceFunc(func() {
+		// Nothing ends on a connection that is in use.
+		go func() {
+			_ = conn.Raw(func(any) error {
+				close(busy)
+				<-resume
+				return nil
+			})
+		}()
+		<-busy
+		go func() {
+			s.writeMu.Lock()
+			defer s.writeMu.Unlock()
+			close(admitted)
+			tx, err := s.beginWriteContext(context.Background())
+			if err == nil {
+				defer func() { _ = tx.Rollback() }()
+				_, err = tx.Exec(insertPinnedNode, generationID, "writer")
+				err = errors.Join(err, tx.Commit())
+			}
+			written <- err
+		}()
+		for s.writeMu.waiting() == 0 {
+			time.Sleep(time.Millisecond)
+		}
+		time.Sleep(pinnedRollbackGrace)
+		close(observed)
+	})
+	ctx := context.WithValue(quantumWalkFixedClock(t.Context()), payloadQuantumChunkObserverKey{}, func(int64) { giveWay() })
+	done := make(chan error, 1)
+	go func() {
+		_, err := s.RetirePayloadGenerationQuantum(ctx, removed, nil)
+		done <- err
+	}()
+
+	receivePinned(t, observed, "the removal did not reach a row")
+	early := false
+	select {
+	case <-admitted:
+		early = true
+	case <-time.After(pinnedRollbackGrace):
+	}
+	letGo()
+	require.ErrorIs(t, receivePinned(t, done, "the removal did not give way"), ErrPayloadRetirementWriteWanted)
+	require.NoError(t, receivePinned(t, written, "the writer did not finish"))
+	require.False(t, early, "the writer was let in before the removal's transaction had ended")
+	require.Equal(t, nodes, countAtGeneration(t, s, "nodes", removed))
+	require.Equal(t, 1, countAtGeneration(t, s, "nodes", generationID))
+}
diff --git a/internal/graph/store_sqlite/bulk_load.go b/internal/graph/store_sqlite/bulk_load.go
index 1cc972040..00102133e 100644
--- a/internal/graph/store_sqlite/bulk_load.go
+++ b/internal/graph/store_sqlite/bulk_load.go
@@ -296,17 +296,28 @@ func (s *Store) beginWriteContext(ctx context.Context) (*sql.Tx, error) {
 	return s.beginWriteOnContext(ctx, s.writerDB)
 }
 
+// beginWriteOnConnContext starts a write on a connection the caller holds, whose
+// statements end with ctx. Once the context of a transaction ends, database/sql
+// also rolls it back, in a goroutine of its own, and the caller's Rollback
+// returns without waiting for that. The pool hands a connection on only after
+// such a rollback. A pinned connection goes to the next writer together with
+// writeMu: its BEGIN would still find the old transaction, or the late ROLLBACK
+// would undo its work or leave a part of it behind. So here only the caller ends
+// the transaction, with a Commit or Rollback before it releases writeMu.
 func (s *Store) beginWriteOnConnContext(ctx context.Context, conn *sql.Conn) (*sql.Tx, error) {
-	return s.beginWriteOnContext(ctx, conn)
+	return s.beginWriteOnWithLifetimeContext(ctx, context.WithoutCancel(ctx), conn)
 }
 
-func (s *Store) beginWriteOnContext(ctx context.Context, beginner sqliteTxBeginner) (*sql.Tx, error) {
-	return s.beginWriteOnWithLifetimeContext(ctx, ctx, beginner)
+// beginWriteOnContext is for a pool only, see beginWriteOnConnContext.
+func (s *Store) beginWriteOnContext(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
+	return s.beginWriteOnWithLifetimeContext(ctx, ctx, db)
 }
 
 // beginWriteOnWithLifetimeContext separates cancellation of admission and SQL
 // work from transaction ownership. A caller using a detached lifetime must
-// check ctx before commit and synchronously roll back before releasing writeMu.
+// synchronously roll back before releasing writeMu. Commit then succeeds even
+// after ctx ended: the write is complete, as if ctx had ended just after it. A
+// caller for which that is wrong must check ctx before Commit.
 func (s *Store) beginWriteOnWithLifetimeContext(ctx, lifetime context.Context, beginner sqliteTxBeginner) (*sql.Tx, error) {
 	var tx *sql.Tx
 	err := s.withSQLiteBusyRetry(ctx, "begin_write", func(context.Context) error {
diff --git a/internal/graph/store_sqlite/row_counters.go b/internal/graph/store_sqlite/row_counters.go
index bab60b81b..cf68c96af 100644
--- a/internal/graph/store_sqlite/row_counters.go
+++ b/internal/graph/store_sqlite/row_counters.go
@@ -356,7 +356,7 @@ func (s *Store) beginMaintenanceWriteLockedWithin(ctx context.Context, wait time
 	if err != nil {
 		return nil, func() {}, fmt.Errorf("maintenance write: writer connection: %w", err)
 	}
-	tx, err := s.beginWriteOnContext(ctx, conn)
+	tx, err := s.beginWriteOnConnContext(ctx, conn)
 	if err != nil {
 		release()
 		return nil, func() {}, err
EOF_PATCH
git apply "$T/change.patch" || git apply --ignore-whitespace "$T/change.patch" || { echo "RESULT BAD, the change doesn't apply"; exit 1; }
git add -A; git diff --cached --stat | tail -4
go test -c -o "$T/with.exe" $S || { echo "RESULT BAD, the version with the change doesn't build"; exit 1; }
cmp -s "$T/without.exe" "$T/with.exe" && { echo "RESULT BAD, both programs are the same"; exit 1; }
one() { # stage, round, version
  local f="$T/$1-$2-$3.txt" rc size
  (cd $S && "$T/$3.exe" -test.run "^$NAME\$" -test.count=1 -test.v -test.timeout 5m) > "$f" 2>&1; rc=$?
  size=$(sed -nE 's/.*wal_max=([0-9.]+)MiB.*/\1/p' "$f" | head -1)
  echo "$1 $2 $3 $rc ${size:--} $(grep -cE "^--- (PASS|FAIL): $NAME" "$f") $(grep -oE 'writes=.*' "$f" | head -1 | cut -c1-120)" >> "$T/all.txt"
  [ $rc = 0 ] || grep -E 'Error: |Messages: |is not less than|panic' "$f" | sed -E 's/^[[:space:]]+//' | sort -u | sed "s/^/  $1 $2 $3: /" | cut -c1-200
}
step "alone, taking turns"
for i in $(seq 1 "$N"); do
  if [ $((i % 2)) = 1 ]; then one alone $i without; one alone $i with; else one alone $i with; one alone $i without; fi
done
step "both at the same time"
for i in $(seq 1 "$N"); do one together $i without & one together $i with & wait; done
step "all runs: stage, round, version, exit code, largest log in MiB, tests that ran"
cat "$T/all.txt"
for stage in alone together; do for v in without with; do
  awk -v s=$stage -v v=$v '$1 == s && $3 == v && $6 == 1 { n++; if ($4 != 0) bad++; x[n] = $5 + 0 }
    END { for (i = 1; i <= n; i++) for (j = i + 1; j <= n; j++) if (x[j] < x[i]) { t = x[i]; x[i] = x[j]; x[j] = t }
      printf "RESULT %s, %s the change: %d of %d failed, largest log in MiB: lowest %.1f, median %.1f, highest %.1f\n", s, v, bad, n, x[1], x[int((n + 1) / 2)], x[n] }' "$T/all.txt"
done; done
bad=$(awk '$6 != 1' "$T/all.txt" | wc -l); [ "$bad" -eq 0 ] || { echo "RESULT BAD, $bad runs without a verdict"; exit 1; }
[ "$(wc -l < "$T/all.txt")" -eq $((4 * N)) ] || { echo "RESULT BAD, not all runs are there"; exit 1; }
step "end"
