#!/bin/bash
# During a bulk load all writers of the store share one connection. A cancelled write has to end its transaction before the next writer
# gets the connection. The fix and its tests on top of the commit below this branch's own one. Part 1: vet, the new tests, the same
# tests without the fix, lint. Part 2: the store's tests. Parts 3 and 4: the two halves of the indexer's tests. On Windows part 1 also
# runs the store's tests.
set -uo pipefail
export LC_ALL=C
step() { echo "== $(date '+%T') $*"; }
go version; git log --format='  %h %s' -2 'HEAD^'
T=$(mktemp -d); S=./internal/graph/store_sqlite; bad=0; PART=${PART:-1}
OS=Linux; [ "${RUNNER_OS:-Linux}" = Windows ] && OS=Windows
FLAGS=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
[ $OS = Windows ] && FLAGS=()
NEW='^Test(CancelledWriteEndsBeforeTheNextPinnedWriter|PreemptedQuantumEndsItsTransactionBeforeTheWriter)$'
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
mkdir "$T/before" "$T/after"; cp $S/bulk_load.go $S/row_counters.go "$T/before/"
git apply --check "$T/change.patch" 2>&1 | head -5
git apply "$T/change.patch" || git apply --ignore-whitespace "$T/change.patch" || { echo "RESULT $OS, the change applies: FAIL"; exit 1; }
git add -A; git diff --cached --stat | tail -1
result() { echo "RESULT $OS, $1: $2"; [ "$2" = "${2#FAIL}" ] || bad=1; }
failures() { # what failed in out.txt
  grep -E '^ *--- FAIL|^FAIL|panic:|WARNING: DATA RACE' "$T/out.txt" | sort | uniq -c | head -40
  grep -nE -B25 -A14 '^ *--- FAIL|panic:|\[build failed\]|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:' "$T/out.txt" | cut -c1-400 | head -260
}
green() { # name, least number of passed tests, arguments
  local n=$1 least=$2 t=$SECONDS; shift 2
  go test -v "${FLAGS[@]}" "$@" > "$T/out.txt" 2>&1; local rc=$? p; p=$(grep -c '^ *--- PASS' "$T/out.txt")
  if [ $rc = 0 ] && [ "$p" -ge "$least" ]; then result "$n" "PASS, $p passed, $(grep -c '^ *--- SKIP' "$T/out.txt") skipped, $((SECONDS-t)) s"
  else result "$n" "FAIL, code $rc, $p passed, $((SECONDS-t)) s"; failures; fi
}
partition() {
  local t=$SECONDS rc
  TEST_RACE=true go run ./scripts/ci-test --partition "$1" > "$T/out.txt" 2>&1; rc=$?
  if [ $rc = 0 ]; then result "$2" "PASS, $((SECONDS-t)) s"; else result "$2" "FAIL, code $rc, $((SECONDS-t)) s"; failures; fi
  tail -5 "$T/out.txt" | cut -c1-300
}
case $PART in
1)
  step "vet"
  go vet $S > "$T/vet.txt" 2>&1 && result vet PASS || { result vet FAIL; head -40 "$T/vet.txt"; }
  go build ./... > "$T/vet.txt" 2>&1 && result "everything builds" PASS || { result "everything builds" FAIL; head -40 "$T/vet.txt"; }
  step "the new tests"
  green "the new tests, twenty times" 120 -count=20 -timeout 15m $S -run "$NEW"
  cp $S/bulk_load.go $S/row_counters.go "$T/after/"
  red() { # name, failures expected, other cases expected to pass
    local t=$SECONDS p f
    go test -v "${FLAGS[@]}" -count=10 -timeout 15m $S -run "$NEW" > "$T/out.txt" 2>&1
    p=$(grep -cE '^    --- PASS|^--- PASS: TestPreempted' "$T/out.txt"); f=$(grep -cE '^    --- FAIL|^--- FAIL: TestPreempted' "$T/out.txt")
    [ "$f" = "$2" ] && [ "$p" = "$3" ] && result "$1" "PASS, $f failed, $p passed, $((SECONDS-t)) s" || { result "$1" "FAIL, $f failed, $p passed"; failures; }
    grep -E '^ *--- FAIL' "$T/out.txt" | sed 's/ (.*//' | sort | uniq -c
    grep -E 'Error: |Messages: |cannot |database is|no transaction' "$T/out.txt" | sed -E 's/^[[:space:]]+//' | sort | uniq -c | sort -rn | cut -c1-200 | head -24
  }
  step "the new tests without the fix"
  cp "$T/before/"*.go $S/; red "without the fix all five cases fail ten times" 50 0
  step "the new tests with the fix in one of the two places"
  cp "$T/after/"*.go $S/; sed -i.bak 's/tx, err := s.beginWriteOnConnContext(ctx, conn)/tx, err := s.beginWriteOnWithLifetimeContext(ctx, ctx, conn)/' $S/row_counters.go; rm -f $S/row_counters.go.bak
  git diff --stat | tail -1; red "without the fix for maintenance writes only that case fails" 10 40
  cp "$T/after/"*.go $S/; git diff --stat | tail -1
  if [ $OS = Linux ]; then
    step "lint"
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 && "$(go env GOPATH)/bin/golangci-lint" run --timeout 20m $S/... > "$T/lint.txt" 2>&1 && result lint "PASS: $(tail -1 "$T/lint.txt")" || { result lint FAIL; tail -40 "$T/lint.txt"; }
  else
    step "the store's tests"; green "the store's tests" 1000 -count=1 -timeout 100m $S
  fi;;
2) step "the store's tests"; partition store "the store's tests";;
*) half=$((PART - 2)); step "half $half of the indexer's tests"; partition "indexer:$half/2" "half $half of the indexer's tests";;
esac
step "end, code $bad"; exit $bad
