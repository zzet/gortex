#!/bin/bash
# During the first index of a large repository with six linked worktrees, the build of the base could fail again and again: a removal of
# old rows that gave way to it ended its transaction after the connection had already gone to the next writer. What does the fix cost?
# The commit below this branch's own one, and the same with the fix, do the same work on this machine, one after the other, each with
# an empty store. Part 1 starts with the version without the fix, part 2 with the one that has it.
# This is the second try. In the first one the version with the fix ran first and compiled the Go packages for both (249 s against 4 s
# for the first check of the main checkout, 73 to 96 s against 5 to 11 s for the worktrees). Now Go's build cache is filled for all
# checkouts before the first version starts, and the check proves it: "RESULT Go's cache". The first try doesn't count for the limits.
# Each worktree has one commit: three with 5 changed files, three with 40. The last one also has a change that isn't committed, and
# so has the main checkout. An agent sits in each worktree and asks every 30 seconds whether the new function of its commit is found
# and its caller listed, and the same for a function that nobody changed.
# Rule, fixed on 24 December 2026, 19:18 CET, before the data:
#   1. With the fix no build of the base fails with one of the two errors ("within a transaction", "no transaction is active"), on
#      either machine, and no answer is wrong without saying so.
#   2. Time until the base is in use, time until all six are right for the first time, GiB written (as the disk counts them) and
#      processor time: the geometric mean of the two machines' ratios is at most 1.10. One machine alone decides nothing, because the
#      moment at which the base gets its turn between the layers of the worktrees differs from run to run.
#   3. A part that prints "not valid", or doesn't end with "RESULT part <n> is done", is repeated with the same order.
set -uo pipefail
export BEGIN=$(date +%s)
work=${RUNNER_TEMP:-/tmp}/load
mkdir -p "$work"
py=python3
go mod download
new=$(git rev-parse HEAD^)
# The changes that this check is about: without them, its result says nothing about the version.
need() { git grep -q -F -e "$1" "$new" -- "$2" || { echo "RESULT BAD the tested commit does not hold a change that this check is about: $3"; exit 1; }; }
need errBaseHeldByCommitLayer internal/indexer 'the first base waits for the layers of the worktrees, also when it is read again'
need errCopyHeldByContractInputs internal/indexer 'the copy of the first base waits for the contract inputs'
cat > "$work/change.patch" <<'EOF_PATCH'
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
echo "commit: $new, $(nproc) processors, $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2), $(free -g | awk '/^Mem/ {print $2}') GiB, $(df -h --output=avail "$work" | tail -1 | tr -d ' ') free"
cat > "$work/load.py" <<'PY'
import base64, collections, gzip, json, os, pathlib, queue, re, shutil, socket, sqlite3, struct, subprocess, sys, threading, time

P = pathlib.Path
MINI = bool(os.environ.get('MINI'))
# Seconds the daemon has to rest, seconds between two rounds of questions, seconds a question may take.
QUIET, EVERY, PATIENCE = (10, 4, 45) if MINI else (120, 30, 45)
# After a round that isn't right, a worktree that has been right before asks again after so many seconds, until it is right.
AGAIN = 1 if MINI else 3
# Seconds with questions about symbols only, after every worktree got a new file from an editor.
ONLY_SYMBOLS = 40 if MINI else 180
# How many files each worktree's commit changes.
SIZES = (3, 8, 3, 8, 3, 8) if MINI else (5, 40, 5, 40, 5, 40)
# A function that no worktree changes, and the function of another package that calls it; their files stay as they are.
OLD = ('ValidSlug', 'scanWorkspaceField')
UNTOUCHED = ('internal/config/slug.go', 'internal/config/slug_migration.go', 'internal/daemon/servers.go')
# Everything has to be printed before the machine is taken away.
END = float(os.environ['BEGIN']) + 170 * 60
Answer = collections.namedtuple('Answer', 'kind hints text took')


def say(*a, **kw):
    print(*a, flush=True, **kw)


class Session:
    """One agent: its own `gortex mcp` process, started in its worktree."""

    def __init__(self, d, cwd, name):
        self.n, self.replies, self.cwd, self.gone, self.refused = 0, queue.Queue(), str(cwd), False, ''
        self.errors = open(d.root / f'{name}.err', 'a')
        self.p = subprocess.Popen([d.binary, 'mcp'], cwd=cwd, env=d.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=self.errors, text=True, encoding='utf-8', bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        m = self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'load-check', 'version': '1'}})
        if 'result' in m:
            self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})
        else:
            self.refused = json.dumps(m.get('error', m))

    def problem(self):
        return self.refused or ('the session ended' if self.gone or self.p.poll() is not None else '')

    def read(self):
        for text in self.p.stdout:
            try:
                m = json.loads(text)
            except ValueError:
                continue
            if 'id' in m and 'method' not in m:
                self.replies.put(m)
        self.gone = True
        self.replies.put({'id': None})

    def send(self, m):
        try:
            self.p.stdin.write(json.dumps(m) + '\n')
            self.p.stdin.flush()
        except (OSError, ValueError):
            self.gone = True

    def rpc(self, method, params):
        self.n += 1
        start = time.perf_counter()
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        while True:
            try:
                m = self.replies.get(timeout=max(.01, PATIENCE - (time.perf_counter() - start)))
            except queue.Empty:
                return {'error': {'code': 0, 'message': f'no answer in {PATIENCE} s'}}
            if m['id'] is None:
                return {'error': {'code': 0, 'message': 'the session ended'}}
            if m['id'] == self.n:
                return m

    def tool(self, name, **arguments):
        """(outcome, body, envelope): outcome is ok or error."""
        # The folder is named in every call: this program is the parent of all sessions and sits in none of the worktrees.
        m = self.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': self.cwd}})
        if 'error' in m:
            return 'error', m['error'], {}
        r = m['result']
        body = '\n'.join(c.get('text', '') for c in r.get('content', []))
        try:
            body = json.loads(body)
        except ValueError:
            pass
        return 'error' if r.get('isError') else 'ok', body, r.get('_meta') or {}

    def close(self):
        try:
            self.p.stdin.close()
            self.p.wait(20)
        except (OSError, ValueError, subprocess.TimeoutExpired):
            self.p.kill()
        self.errors.close()


def disk_written(folder):
    """Bytes that the disk of this folder has written so far, for all programs together. What Linux counts for one process can be several times too high."""
    dev = os.stat(folder).st_dev
    for line in open('/proc/diskstats'):
        f = line.split()
        if (int(f[0]), int(f[1])) == (os.major(dev), os.minor(dev)):
            return int(f[9]) * 512
    raise OSError(f'the disk of {folder} is not in /proc/diskstats')


def disk_now(folder):
    """The same after everything that still waits in memory has been written. Call it before and after a step."""
    os.sync()
    time.sleep(1)
    return disk_written(folder)


class Daemon:
    """The daemon of one home folder; the two versions run in it one after the other, with the same store."""

    def __init__(self, root):
        self.root = root
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for name in ('GOCACHE', 'GOMODCACHE', 'GOPATH'):
            self.env[name] = subprocess.run(['go', 'env', name], capture_output=True, text=True, check=True).stdout.strip()
        for folder in ('home', 'tmp'):
            (root / folder).mkdir(parents=True, exist_ok=True)
        home, tmp = str(root / 'home'), str(root / 'tmp')
        self.env.update({k: home for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update({k: tmp for k in ('TMPDIR', 'TMP', 'TEMP')})
        self.env.update(GORTEX_DAEMON_SOCKET=str(root / 'd.sock'), GORTEX_DAEMON_PIDFILE=str(root / 'd.pid'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GORTEX_AUTOSTART='0', GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n')

    def start(self, binary, name):
        self.binary, self.name, self.ready, self.enriched = binary, name, None, None
        self.log = self.root / f'stdout-{name}.txt'
        self.out = open(self.log, 'a')
        self.disk_before = disk_now(self.root)
        self.since = time.time()
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(self.root / 'store.sqlite')], cwd=self.root, env=self.env,
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        while self.control('probe') is None:
            if time.time() - self.since > 1800 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(.5)
        self.answered = time.time() - self.since

    def keep(self):
        """Keeps the store and the home folder as they are now."""
        self.kept = self.root / 'kept'
        strange = lambda folder, names: [x for x in names if not (P(folder, x).is_symlink() or P(folder, x).is_dir() or P(folder, x).is_file())]
        shutil.copytree(self.root / 'home', self.kept / 'home', symlinks=True, ignore=strange)
        for f in self.root.glob('store.sqlite*'):
            shutil.copy2(f, self.kept / f.name)

    def back(self):
        """Puts them back."""
        shutil.rmtree(self.root / 'home')
        for f in list(self.root.glob('store.sqlite*')):
            f.unlink()
        shutil.copytree(self.kept / 'home', self.root / 'home', symlinks=True)
        for f in self.kept.glob('store.sqlite*'):
            shutil.copy2(f, self.root / f.name)
        os.sync()

    def fail(self, why):
        say('RESULT not valid:', why, '\n'.join(self.log.read_text(errors='replace').split('\n')[-25:]))
        os._exit(1)

    def control(self, kind):
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(60)
        try:
            s.connect(str(self.root / 'd.sock'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'load-check'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def busy(self):
        """Processor seconds that the daemon and the programs it started have used so far."""
        ticks = 0
        for x in filter(str.isdigit, os.listdir('/proc')):
            try:
                f = open(f'/proc/{x}/stat').read().rsplit(')', 1)[1].split()
            except OSError:
                continue
            if int(x) == self.p.pid:
                ticks += sum(map(int, f[11:15]))
            elif int(f[1]) == self.p.pid:
                ticks += int(f[11]) + int(f[12])
        return ticks / os.sysconf('SC_CLK_TCK')

    def counters(self):
        """(bytes written so far, processor seconds so far, memory in use in KiB, largest memory in KiB)"""
        folder = f'/proc/{self.p.pid}'
        written = int(re.search(r'^write_bytes: (\d+)', open(f'{folder}/io').read(), re.M)[1])
        f = open(f'{folder}/stat').read().rsplit(')', 1)[1].split()
        memory = dict(re.findall(r'^(VmRSS|VmHWM):\s+(\d+)', open(f'{folder}/status').read(), re.M))
        return written, (int(f[11]) + int(f[12])) / os.sysconf('SC_CLK_TCK'), int(memory.get('VmRSS', 0)), int(memory.get('VmHWM', 0))

    def stop(self):
        """Stops the daemon and returns how many seconds that took."""
        start = time.time()
        try:
            subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=900)
            self.p.wait(600)
        except subprocess.TimeoutExpired:
            say('RESULT the daemon did not stop by itself:', self.name)
            self.p.kill()
            self.p.wait()
        self.out.close()
        return time.time() - start


class Watch(threading.Thread):
    """Once a second the store's log file and the daemon's counters, every other second the layers and what each worktree is served from."""

    def __init__(self, d):
        super().__init__(daemon=True)
        self.d, self.store, self.stop, self.error = d, str(d.root / 'store.sqlite'), threading.Event(), ''
        self.rows, self.layers, self.routes, self.base, self.free = [], {}, {}, [], shutil.disk_usage(d.root).free
        self.start()

    def log(self):
        """(size of the log file, bytes in use, bytes of them already copied to the store), the last two from the log's index"""
        try:
            size = os.path.getsize(self.store + '-wal')
            with open(self.store + '-shm', 'rb') as f:
                head = f.read(100)
            page, used = struct.unpack_from('<HI', head, 14)
            copied, = struct.unpack_from('<I', head, 96)
        except (OSError, struct.error):
            return 0, 0, 0
        frame = (65536 if page == 1 else page) + 24
        return size, used * frame, copied * frame

    def run(self):
        db, n = None, 0
        while not self.stop.wait(1):
            now, n = time.time(), n + 1
            try:
                self.rows.append((round(now, 1), *self.log(), os.path.getsize(self.store), *self.d.counters(), disk_written(self.d.root)))
                self.free = min(self.free, shutil.disk_usage(self.d.root).free)
            except (OSError, TypeError):
                pass
            if n % 2:
                continue
            try:
                db = db or sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=5)
                layers = db.execute('SELECT g.generation_id, g.generation_kind, g.state, g.tree_oid, coalesce(g.base_generation_id, 0), g.error, c.root_path'
                                    ' FROM view_generations g LEFT JOIN checkouts c ON c.checkout_id = g.checkout_id').fetchall()
                routes = db.execute('SELECT c.root_path, r.state, coalesce(r.commit_generation_id, 0), coalesce(r.dirty_generation_id, 0)'
                                    ' FROM checkout_routes r JOIN checkouts c ON c.checkout_id = r.checkout_id').fetchall()
                base = db.execute('SELECT coalesce(max(active_generation_id), 0) FROM dedicated_graphs').fetchone()[0]
            except sqlite3.Error as e:
                self.error = f'{e} at {now - self.d.since:.0f} s'
                if db:
                    db.close()
                db = None
                continue
            for number, kind, state, tree, over, error, path in layers:
                layer = self.layers.setdefault(number, {'kind': kind, 'where': P(path).name if path else '-', 'tree': tree, 'over': over, 'error': '', 'states': {}})
                layer['states'].setdefault(state, now)
                layer['error'] = error or layer['error']
            for number in set(self.layers) - {x[0] for x in layers}:
                self.layers[number]['states'].setdefault('removed', now)
            for path, *route in routes:
                history = self.routes.setdefault(P(path).name, [])
                if not history or history[-1][1] != route:
                    history.append((now, route))
            if not self.base or self.base[-1][1] != base:
                self.base.append((now, base))
        if db:
            db.close()


SAYS = ('fallback_reason', 'base_changed', 'stale', 'missing', 'index_frozen', 'worktree_mismatch', 'extractor_stale_langs', 'relations_pending', 'background_state',
        'warming', 'pending_file_count', 'degraded_capabilities', 'data_state', 'incomplete', 'index_warning', 'stale_files', 'warmup_incomplete')


def warnings(fields):
    """The fields that say that something may be missing."""
    found = set()
    for k, v in fields.items() if isinstance(fields, dict) else ():
        if k in ('exact', 'complete', 'fresh') and v is False or k in SAYS and v not in (None, False, '', 0, [], {}) or k == 'graph_freshness' and v not in (None, '', 'fresh'):
            found.add(f'{k}={v}' if isinstance(v, (str, bool)) else k)
    return found


def hints(body, envelope):
    """What an answer says about its own gaps. Most agents see only the body, so what is only in the envelope is marked."""
    if isinstance(body, dict):
        own = warnings(body) | warnings(body.get('freshness'))
    else:
        own = {'text'} if re.search(r'partial|incomplete|pending|stale|warming|building', str(body)) else set()
    outer = warnings(envelope) | warnings(envelope.get('freshness'))
    return frozenset(own | {f'envelope {x}' for x in outer - own})


class Worktree:
    """A worktree with an agent in it, who asks the same questions in every round. A question without a caller is a text search."""

    def __init__(self, name, path, questions, size=0, tree='', judged=True):
        self.name, self.path, self.questions, self.size, self.tree, self.judged, self.session, self.undo = name, path, questions, size, tree, judged, None, None

    def reset(self, d):
        self.d, self.session, self.sessions, self.rounds, self.looks, self.trouble, self.extra, self.halted = d, None, 0, [], [], '', None, threading.Event()

    def asked(self):
        return [q for q in self.questions if q[2] or self.d.text]

    def round(self):
        self.halt()
        self.rounds.append(self.ask())
        if not self.complete(self.rounds[-1][2]) and self.times()[0] is not None:
            self.halted.clear()
            self.extra = threading.Thread(target=self.again, daemon=True)
            self.extra.start()

    def again(self):
        """Asks the same until all is right or the next round begins. These answers show how long a gap was; they aren't in the share of right answers."""
        while not self.halted.wait(AGAIN):
            self.looks.append(self.ask())
            if self.complete(self.looks[-1][2]):
                return

    def halt(self):
        self.halted.set()
        if self.extra:
            self.extra.join()
        self.extra = None

    def ask(self):
        begin, answers = time.time() - self.d.since, {}
        try:
            if self.session is None or self.session.problem():
                self.close()
                self.session = Session(self.d, self.path, f'{self.d.name}-{self.name}')
                self.sessions += 1
            for question, function, caller in self.asked():
                answers[question] = self.look(function, caller)
                if answers[question].kind == 'no answer':
                    break
        except Exception as e:
            self.trouble = f'{type(e).__name__}: {e}'
        return begin, time.time() - self.d.since, answers

    def look(self, function, caller):
        """Is the function found by its name, and is its caller listed? Without a caller: does a text search find its first line?"""
        start = time.perf_counter()

        def answer(kind, body, envelope):
            return Answer(kind, hints(body, envelope), body if isinstance(body, str) else json.dumps(body), time.perf_counter() - start)

        def failed(body):
            text = body if isinstance(body, str) else json.dumps(body)
            if 'no answer in' in text or 'the session ended' in text:
                return answer('no answer', body, {})
            waits = re.search(r'retry|try again|loading|rebuil|building|being built|restored|busy|not ready|pending|abandoned|warm' + ('' if caller else '|unavailable|nothing indexes'), text, re.I)
            return answer('refused' if waits else 'error', body, {})

        if self.session.refused:
            return failed(self.session.refused)
        if not caller:
            outcome, body, envelope = self.session.tool('search', operation='text', query=function, output={'format': 'json'})
            return failed(body) if outcome != 'ok' else answer('right' if f'{function}() int' in json.dumps(body) else 'text not found', body, envelope)
        outcome, body, envelope = self.session.tool('search', operation='symbols', query=function, output={'format': 'json'})
        if outcome != 'ok':
            return failed(body)
        hit = re.search(rf'"([^"]*)::{function}"', json.dumps(body))
        if not hit:
            return answer('not found', body, envelope)
        outcome, body, envelope = self.session.tool('relations', operation='callers', target={'symbol': f'{hit[1]}::{function}'}, options={'depth': 1, 'limit': 20}, output={'format': 'json'})
        if outcome != 'ok':
            return failed(body)
        return answer('right' if re.search(rf'::{caller}\b', json.dumps(body)) else 'caller missing', body, envelope)

    def complete(self, answers):
        return len(answers) == len(self.asked()) and all(a.kind == 'right' for a in answers.values())

    def right(self, n):
        """Whether the last n rounds were right."""
        return len(self.rounds) >= n and all(self.complete(answers) for _, _, answers in self.rounds[-n:])

    def everything(self):
        """The rounds and the looks in between, in the order of time."""
        return sorted(self.rounds + self.looks, key=lambda x: x[0])

    def times(self):
        """(end of the first right round, end of the first one after which every one was right)"""
        some = self.everything()
        first = next((end for _, end, answers in some if self.complete(answers)), None)
        good = None
        for _, end, answers in reversed(some):
            if not self.complete(answers):
                break
            good = end
        return first, good

    def since(self, start):
        """From `start` on: the share of right answers in the regular rounds, and the longest time without a right answer,
        from the first round that isn't right to the end of the next right one."""
        asked = [a.kind for begin, _, answers in self.rounds if begin >= start for a in answers.values()]
        longest, begun, last = 0, None, start
        for begin, end, answers in self.everything():
            if end <= start:
                continue
            last = end
            if not self.complete(answers):
                begun = max(begin, start) if begun is None else begun
            elif begun is not None:
                longest, begun = max(longest, end - begun), None
        if begun is not None:
            longest = max(longest, last - begun)
        return asked.count('right') / len(asked) if asked else None, longest

    def close(self):
        if self.extra:
            self.halt()
        if self.session:
            self.session.close()
        self.session = None


def git(d, cwd, *a):
    return subprocess.run(['git', *a], cwd=cwd, env=d.env, check=True, capture_output=True, text=True, encoding='utf-8').stdout


def go_files(d, tree):
    """Go files that are long enough to change them in several places; no generated ones, no tests, no C."""
    found = []
    for n in git(d, tree, 'ls-files', 'internal').split('\n'):
        if n.endswith('.go') and not n.endswith('_test.go') and 'testdata/' not in n and n not in UNTOUCHED:
            data = (tree / n).read_bytes()
            if data.count(b'\n') >= 80 and b'Code generated' not in data and b'import "C"' not in data:
                found.append(n)
    return sorted(found)


def append(path, text):
    with open(path, 'a', encoding='utf-8', newline='\n') as f:
        f.write(text)


def pair(function, caller):
    """Go code of a function and of another one that calls it."""
    return f'\nfunc {function}() int {{\n\treturn 0\n}}\n\nfunc {caller}() int {{\n\treturn {function}() + 1\n}}\n'


def commit(d, tree, i, size):
    """One commit with `size` changed files in this worktree; returns its tree, a new function and the function that calls it."""
    names = go_files(d, tree)
    edited = names[(len(names) * 12 // 13 - 3 * i) % len(names)]
    others = [n for n in names if n != edited]
    chosen = list(dict.fromkeys(others[(k * len(others) // (size - 1) + 7 * i) % len(others)] for k in range(size - 1)))
    for k, n in enumerate(chosen):
        rows = (tree / n).read_text(encoding='utf-8').rstrip('\n').split('\n')
        for h in (4, 3, 2, 1):
            rows.insert(h * len(rows) // 5, f'// load check {h}')
        rows += ['', f'func LoadCheckB{i}F{k}() int {{', f'\treturn {k}', '}', '']
        (tree / n).write_text('\n'.join(rows), encoding='utf-8', newline='\n')
    function, caller = f'ProbeE{i}N0', f'ProbeE{i}N1'
    append(tree / edited, pair(function, caller))
    git(d, tree, 'add', '-A')
    git(d, tree, 'commit', '-q', '-m', 'the branch')
    changed = git(d, tree, 'diff', '--name-only', 'HEAD~1', 'HEAD').split()
    assert len(changed) == size, f'{len(changed)} changed files instead of {size}'
    return git(d, tree, 'rev-parse', 'HEAD^{tree}').strip(), function, caller


def loose(d, tree, i):
    """A change that isn't committed, in a file that the commit doesn't change."""
    changed = git(d, tree, 'diff', '--name-only', 'HEAD~1', 'HEAD').split()
    names = [n for n in go_files(d, tree) if n not in changed]
    function, caller = f'OpenE{i}N0', f'OpenE{i}N1'
    append(tree / names[len(names) // 3], pair(function, caller))
    return function, caller


def follow(d, everyone, limit):
    try:
        return follow_on(d, everyone, limit)
    finally:
        for w in everyone:
            w.halt()


def follow_on(d, everyone, limit):
    """Rounds of questions until everything is right and the daemon has rested, or until the limit. Says how it ended."""
    judged = [w for w in everyone if w.judged]
    worked = unready = shown = time.time()
    while True:
        # When all is right and the daemon doesn't work, the questions get rare, so that they don't keep it from resting.
        begin = time.time()
        settled = all(w.right(4) for w in judged) and begin - max(worked, unready) > EVERY / 2
        asking = [threading.Thread(target=w.round) for w in everyone]
        for t in asking:
            t.start()
        for t in asking:
            t.join()
        if d.p.poll() is not None:
            return 'the daemon ended by itself'
        time.sleep(1 if MINI else 2)
        start, begun = time.time(), d.busy()
        at, used = start, begun
        until = max(begin + EVERY, at + EVERY / 2) if not settled else at + QUIET * 1.2
        while time.time() < until:
            time.sleep(1 if MINI else 3)
            before, earlier, at, used = used, at, time.time(), d.busy()
            probe = d.control('probe') or {}
            # A short look for changes in the worktrees isn't work.
            if (used - before) / (at - earlier) > .5 or at - start > 8 and (used - begun) / (at - start) > .2:
                worked = at
            d.ready = d.ready or (at - d.since if probe.get('ready') else None)
            d.enriched = d.enriched or (at - d.since if probe.get('enriched') else None)
            if not (probe.get('ready') and probe.get('enriched')):
                unready = at
            if settled and at - max(worked, unready) > QUIET:
                break
        now = time.time()
        if not MINI and now - shown > 300:
            shown = now
            say(f'  {(now - d.since) / 60:.0f} min: right now in {sum(w.right(1) for w in judged)} of {len(judged)}, disk {shutil.disk_usage(d.root).free >> 30} GiB free')
        rests, quiet = now - max(worked, unready), now - worked
        if all(w.right(2) for w in judged) and (rests > QUIET or quiet > 5 * QUIET):
            return 'at rest'
        if quiet > 10 * QUIET:
            return 'at rest without being right'
        if now - d.since > limit:
            return 'out of time'


def work(d, everyone, limit):
    """A new function is saved in every worktree at the same moment. For a while there are only questions about symbols, then text searches too.
    Returns when the save was noticed without a text search (seconds per worktree), when the text searches began, and how it ended."""
    judged = [w for w in everyone if w.judged]
    coming = []
    for i, w in enumerate(judged, 1):
        changed = git(d, w.path, 'diff', '--name-only', 'HEAD~1').split()
        names = [n for n in go_files(d, w.path) if n not in changed]
        coming.append((w, w.path / names[(len(names) // 2 + 5 * i) % len(names)], f'SavedE{i}N0', f'SavedE{i}N1'))
    for w in everyone:
        w.halt()
        w.rounds, w.looks = [], []
    for w, path, function, caller in coming:
        w.undo = path, path.read_bytes(), path.stat().st_mtime_ns
        append(path, pair(function, caller))
        w.questions += [('saved function', function, caller), ('text search', function, None)]
    begin = time.time()
    while time.time() - begin < ONLY_SYMBOLS:
        start = time.time()
        asking = [threading.Thread(target=w.round) for w in everyone]
        for t in asking:
            t.start()
        for t in asking:
            t.join()
        time.sleep(max(1, start + EVERY / 2 - time.time()))
    noticed = {w.name: None if w.times()[1] is None else w.times()[1] - (begin - d.since) for w in judged}
    d.text, asked = True, time.time()
    return begin, noticed, asked, follow(d, everyone, asked - d.since + limit)


def undo(everyone):
    """Takes the first work back, so that the next version starts with the same files."""
    for w in everyone:
        if w.undo:
            path, data, at = w.undo
            path.write_bytes(data)
            os.utime(path, ns=(at, at))
            w.questions, w.undo = w.questions[:-2], None


class Early(threading.Thread):
    """A second agent in a worktree where nothing has changed. As soon as the first one has had right answers, it repeats a text search until that is right too."""

    def __init__(self, d, w, function, limit=1800):
        super().__init__(daemon=True)
        self.d, self.w, self.function, self.limit, self.over = d, w, function, limit, threading.Event()
        self.begin, self.found, self.before, self.twin = None, None, collections.Counter(), Worktree(f'{w.name}-text', w.path, [])
        self.twin.reset(d)
        self.start()

    def run(self):
        while self.w.times()[0] is None:
            if self.over.wait(.2):
                return
        self.begin = time.time()
        while self.found is None and time.time() - self.begin < self.limit and not self.over.is_set():
            try:
                if self.twin.session is None or self.twin.session.problem():
                    self.twin.close()
                    self.twin.session = Session(self.d, self.twin.path, f'{self.d.name}-{self.twin.name}')
                a = self.twin.look(self.function, None)
                if a.kind == 'right':
                    self.found = time.time()
                    break
                self.before[f'{a.kind} | {", ".join(sorted(a.hints)) or "no hint"} | {a.text[:260]}'] += 1
            except Exception as e:
                self.before[f'trouble of the check: {type(e).__name__}: {e}'] += 1
            time.sleep(1)
        self.twin.close()

    def tell(self, title):
        """Prints the result. Returns the seconds and the number of answers that weren't right."""
        self.over.set()
        self.join(60)
        took = None if self.found is None else self.found - self.begin
        say(f'RESULT {title} | first text search in {self.w.name}, where nothing has changed, asked from {after(self.begin and self.begin - self.d.since)} on, when its other answers were right for the first time: '
            + (f'right after {took:.1f} s' if took is not None else 'never right') + f', answers before that {sum(self.before.values())}')
        for text, n in self.before.most_common(6):
            say(f'    {n} x {text}')
        return took and round(took, 1), sum(self.before.values())

    def errors(self):
        """(errors about a route that changed during the preparation, other errors, wrong answers without a hint)"""
        known = sum(n for text, n in self.before.items() if 'during text preparation' in text)
        other = sum(n for text, n in self.before.items() if text.startswith(('error', 'no answer', 'trouble')) and 'during text preparation' not in text)
        return known, other, sum(n for text, n in self.before.items() if text.startswith('text not found | no hint'))


ERRORS = re.compile('within a transaction|no transaction is active')


def after(x):
    return 'never' if x is None else f'{x:.0f} s'


WORDS = ('claimed dedicated base source plan', 'committed base', 'no shadow slot', 'WAL headroom', 'still-referenced', 'commit layer', 'withdraw generation',
         'dirty slot plan', 'slow build admission', 'shadow-swap decision', 'dedicated base', 'checkout registered', 'warmup phase done', 'extractor version', 'schema migration')
SHORT = {'indexer: shadow-swap decision': ('files', 'shadow_taken', 'skip_cause', 'shadow_waited', 'shadow_active', 'derived_generation'),
         'checkout coordinator: dirty slot plan': ('checkout', 'commit_slot')}


def log_lines(d):
    for text in open(d.log, errors='replace'):
        try:
            o = json.loads(text)
        except ValueError:
            continue
        if isinstance(o, dict) and 'ts' in o and 'msg' in o:
            yield text, o


def timeline(d, since, zero):
    """The log lines since `since` that say what was built when, and what stopped it; the times count from `zero`."""
    route, n, stops, disk, loud = [], 0, 0, 0, collections.Counter()
    for text, o in log_lines(d):
        if o['ts'] < since:
            continue
        stops += 'paused for WAL headroom' in o['msg']
        disk += 'no shadow slot' in o['msg']
        if o.get('level') in ('warn', 'error', 'dpanic', 'panic', 'fatal'):
            loud[f"{o['level']} {o['msg'][:120]}"] += 1
        if 'claimed dedicated base source plan' in o['msg']:
            route.append(f"{o.get('route')} at {(o['ts'] - zero) / 60:.1f} min ({o.get('reason') or 'no reason given'})")
        if not any(w in text for w in WORDS) or n >= 300:
            continue
        n += 1
        fields = SHORT.get(o['msg']) or [k for k in o if k not in ('ts', 'level', 'msg', 'caller', 'logger', 'stacktrace', 'repo')]
        say(f"  {(o['ts'] - zero) / 60:7.2f} min | {o['msg'][:110]} |", ' '.join(f'{k}={o[k]}' for k in fields if o.get(k) not in (None, '', 0, False))[:300])
    say('warnings and errors in the log:', '; '.join(f'{n} x {m}' for m, n in loud.most_common(25)) or 'none')
    return '; '.join(route) or 'not in the log', stops, disk


def written(d, watch, since, zero):
    """GiB written during each step that the daemon's log and the layers show, and up to each minute. Steps can overlap."""
    rows = [x for x in watch.rows if x[0] >= since]
    if not rows:
        return
    start = 0 if zero == d.since else rows[0][5]

    def at(t):
        return next((x[5] for x in reversed(rows) if x[0] <= t), start)
    steps = []
    for _, o in log_lines(d):
        long = o.get('elapsed') if o['msg'] in ('daemon: warmup phase done', 'daemon: backed up the store before its schema upgrade') else o.get('total_drain') if o['msg'] == 'indexer: FlushBulk complete' else None
        if o['ts'] >= since and isinstance(long, (int, float)) and long > 1:
            name = f"warm start: {o['phase']}" if 'phase' in o else f"a finished graph goes to the store, {o.get('edges')} links" if 'total_drain' in o else 'copy of the store before its format changes'
            steps.append((o['ts'] - long, o['ts'], name))
    for number, x in watch.layers.items():
        if x['states'].get('building', 0) >= since and 'ready' in x['states']:
            steps.append((x['states']['building'], x['states']['ready'], f"layer {number}, {x['kind']}, {x['where']}"))
    say('counted for the process, can be too high, during each step (steps can overlap): from minute, to minute, GiB, step')
    for begin, end, name in sorted(steps)[:70]:
        say(f'  {(begin - zero) / 60:.2f} | {(end - zero) / 60:.2f} | {(at(end) - at(begin)) / 2 ** 30:.1f} | {name}')
    minutes = {}
    for x in rows:
        minutes[int((x[0] - zero) // 60)] = x[5]
    say('counted for the process up to the end of each minute, can be too high, GiB:', ' '.join(f'{m}:{(x - start) / 2 ** 30:.1f}' for m, x in sorted(minutes.items())))


def pack(name, data):
    packed = base64.b64encode(gzip.compress(data)).decode()
    say(f'PACKED {name} {len(data)} {len(packed)}')
    for k in range(0, len(packed), 8000):
        say('GZ ' + packed[k:k + 8000])
    say('PACKED end')


def reason(a):
    if a.kind in ('refused', 'error'):
        code, phase = re.search(r'"(?:error_)?code": "([a-z_]+)"', a.text), re.search(r'"(?:phase|reason)": "([^"]+)"', a.text)
        return code[1] + (f', {phase[1]}' if phase else '') if code else re.sub(r'\d+', 'N', a.text)[:100]
    return ', '.join(sorted(a.hints)) or 'no hint'


def judge(a, usual):
    """The kind of an answer. A hint that right answers at rest carry too says nothing."""
    if a.kind in ('right', 'refused', 'no answer', 'error'):
        return a.kind
    extra = a.hints - usual
    if not extra:
        return 'wrong without a hint'
    return 'incomplete and says so' if any(not h.startswith('envelope ') for h in extra) else 'incomplete, says so only in the envelope'


KINDS = ('right', 'incomplete and says so', 'incomplete, says so only in the envelope', 'refused', 'no answer', 'error', 'wrong without a hint')


def report(d, watch, everyone, title, since, zero, ended, old, usual):
    """What happened since `since`; the times count from `zero`. Returns the numbers."""
    reached = disk_now(d.root)
    judged, shift = [w for w in everyone if w.judged], zero - d.since
    rows = [x for x in watch.rows if x[0] >= since]
    begin, end = (rows[0], rows[-1]) if rows else ((0,) * 10,) * 2
    if not shift:
        begin = (0,) * 9 + (d.disk_before,)
    say(f'{title}: ended after {(time.time() - zero) / 60:.1f} minutes: {ended}')
    route, stops, disk = timeline(d, since, zero)
    say('layers since then, in minutes')
    new = {number: x for number, x in sorted(watch.layers.items()) if number > old}
    for number, x in list(new.items())[:80]:
        say(f"  {number} {x['kind']} {x['where']} over {x['over']} |", ', '.join(f'{state} {(t - zero) / 60:.2f}' for state, t in x['states'].items()), x['error'][:200])
    earlier = {number: x for number, x in watch.layers.items() if number <= old}
    gone = sorted((x['states']['removed'] - zero) / 60 for x in earlier.values() if x['states'].get('removed', 0) >= since)
    say(f'layers from before: {len(earlier)}, removed meanwhile {len(gone)}', f'(minutes {gone[0]:.1f} to {gone[-1]:.1f})' if gone else '')
    say('published base:', ', '.join(f'{base} from {(t - zero) / 60:.2f}' for t, base in watch.base), '| last error of the reader:', watch.error or 'none')
    for where, history in sorted(watch.routes.items()):
        say(f'  {where} is served from (state, commit layer, layer of open changes):', '; '.join(f'{(t - zero) / 60:.2f} min {state} {a} {b}' for t, (state, a, b) in history[-25:]))
    calm = {h for w in everyone for _, _, answers in w.rounds[-2:] for a in answers.values() if a.kind == 'right' for h in a.hints}
    # What does an empty answer look like when nothing is being built? Its hints say nothing about a gap.
    nothing = [judged[0].look('NoSuchFunctionAnywhere', 'Nobody')] + ([judged[0].look('NoSuchFunctionAnywhere', None)] if d.text else []) if ended == 'at rest' else []
    usual = frozenset(calm or usual).union(*(x.hints for x in nothing))
    say('hints that answers at rest carry too:', ', '.join(sorted(usual)) or 'none')
    for x in nothing:
        say('for comparison, a function that does not exist, at rest:', x.kind, '|', judge(x, usual), '|', x.text[:400])
    counts, samples, took = collections.Counter(), {}, []
    for w in everyone:
        last, shown = None, 0
        for start, finish, answers in w.rounds:
            start = start - shift
            for question, a in answers.items():
                kind = judge(a, usual)
                counts[w.judged, kind] += 1
                if a.kind == 'right':
                    took.append(a.took)
                else:
                    key = kind, question, a.kind, reason(a)
                    samples.setdefault(key, [0, w.name, start, start, a.text])
                    samples[key][0] += 1
                    samples[key][3] = start
            text = '; '.join(f'{question}: {a.kind}' + ('' if a.kind == 'right' else f' ({reason(a)})') for question, a in answers.items()) or 'nothing asked'
            if text != last:
                shown += 1
                if shown <= 40:
                    say(f'  {w.name} from {start / 60:.1f} min: {text}')
            last = text
        if w.trouble:
            say(f'RESULT trouble of the check in {w.name}: {w.trouble}')
    say('answers that were not right: number, kind, question, what was missing, what the answer said, from minute, to minute, first in')
    for (kind, question, missing, why), (n, where, start, finish, text) in sorted(samples.items(), key=lambda x: (-KINDS.index(x[0][0]), -x[1][0])):
        say(f'  {n} | {kind} | {question} | {missing} | {why} | {start / 60:.1f} | {finish / 60:.1f} | {where}')
        if kind.startswith(('wrong', 'incomplete')):
            say('     ', text[:900])
    minutes = {}
    for t, size, used, *_ in rows:
        minutes.setdefault(int((t - zero) // 60), []).append((size, used))
    say('largest log per minute, MiB in use/size of the file:', ' '.join(f'{m}:{max(x[1] for x in v) >> 20}/{max(x[0] for x in v) >> 20}' for m, v in sorted(minutes.items())))

    written(d, watch, since, zero)
    looks = collections.Counter((w.judged, judge(a, usual)) for w in everyone for _, _, answers in w.looks for a in answers.values())
    say('answers of the looks between the rounds, in the six worktrees:', ', '.join(f'{kind} {looks[True, kind]}' for kind in KINDS if looks[True, kind]) or 'none',
        '| in the main checkout:', ', '.join(f'{kind} {looks[False, kind]}' for kind in KINDS if looks[False, kind]) or 'none')
    times = {w.name: tuple(None if x is None else x - shift for x in w.times()) for w in everyone}
    good = [times[w.name][1] for w in judged]
    total = None if None in good else max(good)
    firsts = [times[w.name][0] for w in judged]
    first = None if None in firsts else max(firsts)
    later = {} if first is None else {w.name: w.since(first + shift) for w in everyone}
    if later:
        say(f'RESULT {title} | all six right for the first time after {after(first)}; from then on until the end, per worktree: share of right answers in the rounds, longest time without a right answer |',
            ', '.join(f"{name} {'-' if share is None else f'{share:.1%}'} {gap:.0f} s" for name, (share, gap) in later.items()))
    for w in everyone:
        say(f'RESULT {title} | {w.name}, {w.size} files | first right after {after(times[w.name][0])}, right for good after {after(times[w.name][1])} | sessions {w.sessions}')
    commits = [x for x in new.values() if x['kind'] == 'commit' and any(x['tree'] == w.tree for w in judged)]
    kinds = collections.Counter(x['kind'] for x in new.values())
    lost = collections.Counter(x['kind'] for x in new.values() if 'ready' not in x['states'])
    took.sort()
    say(f'RESULT {title} | all six right for good after {after(total)} | {ended}'
        + (f' | daemon answered after {d.answered:.1f} s, ready {after(d.ready)}, enriched {after(d.enriched)}' if not shift else '')
        + f' | commit layers of the six started {len(commits)}, lost {sum("ready" not in x["states"] for x in commits)}; all layers started {dict(kinds)}, never ready {dict(lost)}'
        f' | builds stopped for the log {stops}, without a memory slot {disk} | written by the disk {reached - begin[9] >> 20} MiB (counted for the process, can be too high: {end[5] - begin[5] >> 20} MiB) | processor {end[6] - begin[6]:.0f} s | log at most {max((x[2] for x in rows), default=0) >> 20} MiB in use,'
        f' file {max((x[1] for x in rows), default=0) >> 20} MiB | memory at most {(max((x[7] for x in rows), default=0) if shift else end[8]) >> 10} MiB | store {end[4] >> 20} MiB | disk at least {watch.free >> 30} GiB free'
        f' | a right answer took {took[len(took) // 2] if took else 0:.2f} s in the middle, {took[-1] if took else 0:.1f} s at most | base: {route}')
    say(f'RESULT {title} | answers in the six worktrees:', ', '.join(f'{kind} {counts[True, kind]}' for kind in KINDS), '| in the main checkout:', ', '.join(f'{kind} {counts[False, kind]}' for kind in KINDS))
    both = counts + looks
    return {'total': total, 'ended': ended, 'wrong': counts[True, KINDS[-1]] + counts[False, KINDS[-1]], 'errors': counts[True, 'error'] + counts[False, 'error'], 'usual': usual, 'last': max(watch.layers, default=old),
            'first': first, 'later': {w.name: later[w.name] for w in judged} if later else {}, 'silent': sum(both[j, k] for j in (True, False) for k in (KINDS[-1], KINDS[2])),
            'failed': sum(both[j, k] for j in (True, False) for k in ('error', 'no answer')), 'written': (reached - begin[9]) / 2 ** 30, 'processor': end[6] - begin[6], 'base': route,
            'commits': len(commits), 'log': any(x[2] for x in rows),
            'layers': [(x['kind'], x['where'], x['over'], *((x['states'][s] - zero) / 60 if s in x['states'] else None for s in ('building', 'ready'))) for x in new.values()]}


def phase(d, binary, name, everyone, limit, track, old, usual, more=0, early=False, reserve=0):
    """One version from its start until everything is right and at rest. With `more` (seconds) the first work follows. Returns the numbers."""
    say(f'######## {name} starts ({time.strftime("%T", time.gmtime())}), limit {limit / 60:.0f} minutes')
    d.start(binary, name)
    d.text = False
    for w in everyone:
        w.reset(d)
    watch, tracking = Watch(d), None
    if track:
        tracking = subprocess.Popen([binary, 'track', '--loading-wait', '90m', str(track)], cwd=track, env=d.env, stdin=subprocess.DEVNULL, stdout=d.out, stderr=d.out)
        # The agents come when the repository is known.
        while not (d.control('probe') or {}).get('tracked_repos') and time.time() - d.since < 120 and not tracking.poll():
            time.sleep(.2)
        if tracking.poll():
            d.fail('the repository could not be tracked')
    judged = [w for w in everyone if w.judged]
    # The new function of the first commit, and the function that isn't committed.
    probes = [Early(d, judged[0], judged[0].questions[0][1]), Early(d, judged[-1], judged[-1].questions[-1][1])] if early else []
    ended = follow(d, everyone, limit)
    if tracking and tracking.poll():
        d.fail(f'the repository could not be tracked: {tracking.poll()}')
    title, rounds = ('small project, ' if MINI else '') + name, [(w.name, 'start', w.rounds) for w in everyone]
    found = report(d, watch, everyone, title, d.since, d.since, ended, old, usual)
    found['search'] = [x.tell(title) for x in probes]
    found['search errors'] = [x.errors() for x in probes]
    if more and d.p.poll() is None:
        found['last'] = max(watch.layers, default=old)
        say(f'######## {name}, first work ({time.strftime("%T", time.gmtime())}): a new function is saved in each worktree, only questions about symbols for {ONLY_SYMBOLS} s, then text searches too')
        begin, noticed, asked, ended = work(d, everyone, min(more, 5400) if MINI else max(300, min(more, END - 300 - reserve - time.time())))
        rounds += [(w.name, 'first work', w.rounds) for w in everyone]
        # Everything counts from the text searches on, so the minutes before them are negative.
        first = report(d, watch, everyone, title + ', first work', begin, asked, ended, found['last'], found['usual'])
        fast = [x for x in noticed.values() if x is not None]
        say('noticed without a text search, seconds after the save:', ', '.join(f'{k} {"no" if x is None else round(x)}' for k, x in noticed.items()), '| there was a text search before in the first and the last one')
        say(f'RESULT {title}, first work | the saved file is noticed without a text search in {len(fast)} of {len(noticed)} worktrees', f'(after {max(fast):.0f} s)' if fast else '',
            f'within {ONLY_SYMBOLS} s | text searches from then on: all six right for good {after(first["total"])} later')
        found['work'], found['work wrong'], found['work errors'], found['noticed'] = first['total'], first['wrong'], first['errors'], len(fast)
        found['saved'] = None if first['total'] is None else first['total'] + asked - begin
    for w in everyone:
        w.close()
    watch.stop.set()
    watch.join()
    if not MINI:
        rows = 'time,log_file,log_used,log_copied,store,written,processor,memory,memory_max,disk\n' + ''.join(','.join(map(str, x)) + '\n' for x in watch.rows)
        pack(f'samples-{name}', rows.encode())
        rounds += [(w.name, 'looks in between, last part', w.looks) for w in everyone]
        answers = [(where, part, round(begin, 1), round(finish, 1), {q: (a.kind, sorted(a.hints), round(a.took, 2)) for q, a in answers.items()}) for where, part, some in rounds for begin, finish, answers in some]
        pack(f'answers-{name}', json.dumps(answers).encode())
        text = d.log.read_bytes()
        if len(text) > 60_000_000:
            often = {m for m, _ in collections.Counter(o['msg'] for _, o in log_lines(d)).most_common(5)}
            text = ''.join(t for t, o in log_lines(d) if o['msg'] not in often).encode()
        pack(f'log-{name}', text)
    since = [x for x in watch.rows]
    found['in use'] = next((t for t, base in watch.base if base), None)
    found['until'] = None if found['in use'] is None else next(((x[9] - d.disk_before) / 2 ** 30 for x in reversed(since) if x[0] <= found['in use']), 0)
    found['in use'] = found['in use'] and found['in use'] - d.since
    lines = [o for _, o in log_lines(d) if ERRORS.search(str(o.get('error', '')) + o['msg'])]
    found['failed bases'] = [o for o in lines if 'base publication failed' in o['msg']]
    found['other bases'] = [o for _, o in log_lines(d) if 'base publication failed' in o['msg'] and not ERRORS.search(str(o.get('error', '')))]
    for n, (message, error) in sorted(((n, k) for k, n in collections.Counter((o['msg'], str(o.get('error', ''))) for o in lines + found['other bases']).items()), reverse=True):
        say(f'  {n} x {message} | {error[-300:]}')
    found['errors of this kind'] = len(lines)
    say(f'{title}: stopped within {d.stop():.0f} s')
    return found | {'trouble': [w.trouble for w in everyone if w.trouble], 'limit': limit}


def verdict(where, v, n, before, first_before):
    """The rule, decided before any data. Prints one line for each condition and one with the result."""
    seconds = lambda x: 'never' if x is None else f'{x:.0f} s'
    here = min((x['first'] for x in before if x['first']), default=None)
    # The earlier version on the same machine decides. Its time from the first run is the limit when it doesn't run here, otherwise it is only printed.
    limits = {'the time of v0.64.14': v['total'], '1.10 x the earlier version': 1.1 * (here or first_before or 0)}
    ratio = n['total'] / v['total'] if n['total'] and v['total'] else None
    known, other, silent = (sum(x) for x in zip(*n['search errors'])) if n['search errors'] else (0, 0, 0)
    checks = [
        ('first right', bool(n['first']) and all(n['first'] <= x for x in limits.values() if x),
         f"all six right for the first time after {seconds(n['first'])}; limits: " + ', '.join(f'{k} {seconds(x)}' for k, x in limits.items() if x)
         + (f' (1.10 x its time in the first run: {1.1 * first_before:.0f} s)' if first_before else '')),
        ('stays right', bool(n['later']) and all(share is not None and share >= .95 and gap <= 60 for share, gap in n['later'].values()),
         'from then on until the end, right answers (at least 95 %) and longest time without a right one (at most 60 s): '
         + ', '.join(f"{k} {'-' if share is None else f'{share:.1%}'} {gap:.0f} s" for k, (share, gap) in n['later'].items())),
        ('says so', n['silent'] + n['failed'] + other + silent == 0,
         f"answers that are not right and don't say so {n['silent']}, errors {n['failed']}; text searches: errors about a changed route {known}, other errors {other}, wrong without a hint {silent}"),
        ('in time', bool(n['total']) and n['total'] <= 5400, f"right for good after {seconds(n['total'])}, limit 5400 s")]
    fast = ratio is not None and ratio <= 1.25
    for name, good, text in checks:
        say(f"RESULT rule | {where} | {name}: {'yes' if good else 'NO'} | {text}")
    say(f"RESULT rule | {where} | right for good / v0.64.14: {'not known' if ratio is None else f'{ratio:.2f}'} (limit 1.25: {'yes' if fast else 'NO'})"
        f" | GiB written by the disk: v0.64.14 {v['written']:.1f}, before {[round(x['written'], 1) for x in before]}, new {n['written']:.1f} | processor seconds: {v['processor']:.0f}, {[round(x['processor']) for x in before]}, {n['processor']:.0f}"
        f" | base of new: {n['base']}")
    passed = checks[2][1] and checks[3][1] and (fast or checks[0][1] and checks[1][1])
    say(f"RESULT {'PASSED' if passed else 'NOT PASSED'} | {where} | upgrade with six worktrees" + ('' if not n['search'] else f" | first text search right on the first call in {sum(x[1] == 0 and x[0] is not None for x in n['search'])} of {len(n['search'])} worktrees (own rule)"))
    return passed


def spans(found):
    """From which minute to which the base and the commit layers were built. A layer that was ready at the first look has no beginning."""
    minute = lambda x: '?' if x is None else f'{x:.1f}'
    return ', '.join(f"{'BASE' if kind == 'dedicated' else where} {minute(begin)}-{minute(end) if end is not None else 'never ready'}" + ('' if kind == 'dedicated' else ' (over the first index)' if not over else ' (over the base)')
                     for kind, where, over, begin, end in found['layers'] if kind != 'dirty') or 'none'


def compare(where, v, n):
    """The rule, decided before any data."""
    seconds = lambda x: 'never' if x is None else f'{x:.0f} s'
    for name, x in (('without the fix', v), ('with the fix', n)):
        say(f"RESULT {name} | {where} | base in use after {seconds(x['in use'])}, written until then {'-' if x['until'] is None else round(x['until'], 1)} GiB, in all {x['written']:.1f} GiB, processor {x['processor']:.0f} s"
            f" | all six right for the first time after {seconds(x['first'])}, for good after {seconds(x['total'])}, {x['ended']}"
            f" | failed builds of the base with one of the two errors {len(x['failed bases'])}, with another one {len(x['other bases'])}; log lines with one of the two errors {x['errors of this kind']}"
            f" | wrong without a hint {x['silent']}, errors {x['failed']} | base: {x['base']}")
        say(f"RESULT {name} | {where} | built from minute to minute: {spans(x)}")
    say(f"RESULT {'PASSED' if not n['errors of this kind'] else 'NOT PASSED'} | {where} | with the fix, failed builds of the base with one of the two errors: {len(n['failed bases'])}, other log lines with them: {n['errors of this kind'] - len(n['failed bases'])}")
    if not v['errors of this kind']:
        say(f'RESULT {where} | without the fix the errors did not show up here either, so this machine only says what the fix costs')
    for name, key in (('base in use', 'in use'), ('all six right for the first time', 'first'), ('GiB written', 'written'), ('processor time', 'processor')):
        a, b = v[key], n[key]
        good = b is not None and (a is None or b <= 1.1 * a)
        show = lambda x: 'never' if x is None else f'{x:.1f}'
        say(f"RESULT {'within the limit' if good else 'ABOVE THE LIMIT HERE, BOTH MACHINES TOGETHER DECIDE'} | {where} | {name}: without {show(a)}, with {show(b)}, ratio {f'{b / a:.3f}' if a and b else '-'}, limit 1.10")


def fill_go_cache(d, folders):
    """Compiles the Go packages of every checkout before the first version starts, with the command that both versions send to Go for their type check (the same
    flags, folder and environment). Otherwise the version that runs first compiles them all, and the second one finds the results on this machine. Where something
    isn't committed, the committed state is compiled too: the base and the commit layers read that one."""
    begin, spare = time.time(), d.root / 'go-cache-filling'
    spare.mkdir()
    for folder in folders:
        nested = [str(folder / m) + '/...' for m in re.findall(r'(?m)^(?:replace\s+)?\s*\S+(?: v\S+)? => \./(\S+)$', (folder / 'go.mod').read_text(encoding='utf-8'))
                  if (folder / m / 'go.mod').is_file()]
        replaced = {}
        for line in git(d, folder, '--no-optional-locks', 'status', '--porcelain', '-uall').splitlines():
            copy = ''
            if not line.startswith('??'):
                copy = str(spare / f'{folder.name}-{len(replaced)}.go')
                P(copy).write_text(git(d, folder, 'show', f'HEAD:{line[3:]}'), encoding='utf-8', newline='\n')
            replaced[str(folder / line[3:])] = copy
        overlay = spare / f'{folder.name}.json'
        overlay.write_text(json.dumps({'Replace': replaced}))
        for state, more in [('as it is', [])] + ([('as committed', [f'-overlay={overlay}'])] if replaced else []):
            start = time.time()
            r = subprocess.run(['go', 'list', '-e', '-compiled=true', '-test=false', '-export=true', '-deps=true', '-find=false', '-buildvcs=false', '-pgo=off', '-trimpath',
                                *more, '-f', '{{.ImportPath}}', '--', './...', *nested], cwd=folder, env={**d.env, 'PWD': str(folder)}, capture_output=True, text=True)
            say(f"filling Go's cache: {folder.name} {state}: {time.time() - start:.1f} s, {len(r.stdout.splitlines())} packages, {1 + len(nested)} patterns, end code {r.returncode}")
            if r.returncode and not MINI:
                say("RESULT not valid: filling Go's cache failed:", r.stderr[-1500:])
                os._exit(1)
    os.sync()
    say(f"filling Go's cache took {time.time() - begin:.0f} s for {len(folders)} checkouts")


def first_loads(d, name):
    """How long this version waited for Go in its first check of each checkout, from its log. Stops when the filling obviously didn't reach the daemon."""
    where, found = '', {}
    for _, o in log_lines(d):
        if o.get('scope') != 'full':
            continue
        if o['msg'] == 'go-types: package load starting':
            where = P(o.get('root', '')).name
        elif o['msg'] == 'go-types: package load done' and where:
            found.setdefault(where, float(o['elapsed']))
            where = ''
    say(f"{name}: first Go check of each checkout, seconds:", ', '.join(f'{k} {x:.1f}' for k, x in found.items()) or 'none in the log')
    if not MINI and found.get('repo', 0) > 60:
        say(f"RESULT not valid: {name} waited {found['repo']:.0f} s for Go in its first check of the main checkout, so it compiled the packages itself: filling the cache did not work")
        os._exit(1)
    return found


def same_cache(loads):
    """Proof that all versions found the same cache: no first check of the main checkout or of a worktree takes more than three times as long as in another version."""
    bad = []
    for what, pick in (('main checkout', lambda x: x.get('repo')), ('longest of the linked worktrees', lambda x: max((s for k, s in x.items() if k != 'repo'), default=None))):
        took = {name: pick(x) for name, x in loads.items()}
        known = [s for s in took.values() if s is not None]
        # Below 30 s it is no compiling: with a full cache a check takes 3 to 17 s on these machines, without it 45 to 320 s.
        if known and max(known) > 30 and (len(known) < len(took) or max(known) > 3 * min(known)):
            bad.append(what)
        say(f"RESULT Go's cache | first check, {what}: " + ', '.join(f"{name} {'not seen' if s is None else f'{s:.1f} s'}" for name, s in took.items()))
    if bad and not MINI:
        say("RESULT not valid: one version found less in Go's cache than the other:", ', '.join(bad))
        os._exit(1)


def main():
    root, changed, order = P(sys.argv[1]).resolve() / 'run', sys.argv[2] == 'changed', sys.argv[3].split(',')
    versions = {sys.argv[k]: (sys.argv[k + 1], sys.argv[k + 2]) for k in range(4, len(sys.argv), 3)}
    root.mkdir(parents=True)
    d, primary, everyone = Daemon(root), root / 'repo', []
    git(d, root, 'clone', '-q', '--no-hardlinks', os.getcwd(), str(primary))
    if MINI:
        git(d, primary, 'rm', '-q', '-r', '--', '.', ':!go.mod', ':!internal/daemon', ':!internal/config')
        git(d, primary, 'commit', '-q', '-m', 'small')
    for i, size in enumerate(SIZES, 1):
        path = root / f'tree{i}'
        git(d, primary, 'worktree', 'add', '-q', '-b', f'load-{i}', str(path), 'HEAD')
        tree, function, caller = commit(d, path, i, size)
        questions = [('new function', function, caller), ('old function', *OLD)]
        if i == len(SIZES):
            questions.append(('not committed', *loose(d, path, i)))
        everyone.append(Worktree(path.name, path, questions, size, tree))
    if changed:
        append(primary / go_files(d, primary)[1], '\nfunc NotCommitted() int {\n\treturn 1\n}\n')
    everyone.append(Worktree('main checkout', primary, [('old function', *OLD)], judged=False))
    say('main checkout:', git(d, primary, 'status', '--porcelain').strip() or 'clean', '| last worktree:', git(d, everyone[-2].path, 'status', '--porcelain').strip())
    fill_go_cache(d, [primary] + [w.path for w in everyone if w.path != primary])

    where = f"{'small project | ' if MINI else ''}main checkout {'changed' if changed else 'clean'}"
    runs, loads = {}, {}
    for k, what in enumerate(order):
        if k:
            # The second version starts like the first one: no store, an empty home folder, the same files.
            shutil.rmtree(root / 'home')
            (root / 'home').mkdir()
            for f in list(root.glob('store.sqlite*')):
                f.unlink()
            os.sync()
            say('main checkout:', git(d, primary, 'status', '--porcelain').strip() or 'clean', '| last worktree:', git(d, everyone[-2].path, 'status', '--porcelain').strip())
        left = END - time.time() - 240
        limit = 300 if MINI else min(4800, left if k else left / 2)
        runs[what] = x = phase(d, *versions[what], everyone, limit, primary, 0, frozenset())
        loads[versions[what][1]] = first_loads(d, versions[what][1])
        if MINI and (x['total'] is None or not x['log'] or x['trouble']):
            say(f'RESULT not valid: the self-test did not see everything: {x}')
            os._exit(1)
        say(f"RESULT {versions[what][1]} | {where} | empty store | all six right for good after {after(x['total'])} ({x['ended']}, limit {limit / 60:.0f} minutes)")
    same_cache(loads)
    compare(where, runs['old'], runs['new'])


main()
PY
for version in with-fix without-fix; do
  dir=$work/$version; mkdir -p "$dir"
  start=$SECONDS
  git worktree add -q --detach "$dir/src" "$new" && (cd "$dir/src" && { [ $version = without-fix ] || git apply "$work/change.patch"; } && git status --short | sed 's/^/  /' >&2 && go build -o "$dir/gortex.exe" ./cmd/gortex 2> "$dir/build.txt") || { tail -20 "$dir/build.txt"; echo "RESULT BAD build of $version"; exit 1; }
  git worktree remove --force "$dir/src"
  echo "$version is built after $((SECONDS - start)) s"
done
bin() { echo "$work/$1/gortex.exe"; }
order=old,new; [ "${PART:-1}" = 2 ] && order=new,old
# The same steps in a small project first, so that a mistake of this script shows after a few minutes.
echo "######## small project ($(date -u +%T)), order: $order"
MINI=1 "$py" "$work/load.py" "$work/small" changed $order old "$(bin without-fix)" without-fix new "$(bin with-fix)" with-fix || { echo "RESULT BAD self-test"; exit 1; }
rm -rf "$work/small"
echo "######## large project ($(date -u +%T)), order: $order"
"$py" "$work/load.py" "$work/large" changed $order old "$(bin without-fix)" without-fix new "$(bin with-fix)" with-fix || { echo "RESULT BAD the large project did not finish"; exit 1; }
echo "RESULT part ${PART:-1} is done"
