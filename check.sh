#!/bin/bash
# The file watcher writes an empty file into the root of the main checkout when it starts, and removes it again. A `git status`
# in that moment lists it. This check starts the daemon many times after an upgrade from v0.64.14, with six linked worktrees,
# on the commit below this branch's own one, with and without the change that leaves the file out, in turns. In half of the starts
# such a file lies in the checkout all the time, so the result doesn't depend on the moment.
# Before that: a test for what else depends on that status, the recorded Go check.
# The rule, fixed before the first run: GREEN if, with the change, the committed base is copied in every start, and if, without it,
# the base is read again in every start with such a file (otherwise the check shows nothing: BAD).
set -uo pipefail
export BEGIN=$(date +%s) MINI=1
work=${RUNNER_TEMP:-/tmp}/clean
mkdir -p "$work"
go mod download
new=$(git rev-parse HEAD^) old=v0.64.14
git fetch -q --no-tags origin "refs/tags/$old:refs/tags/$old" 2> /dev/null
echo "$old, tested: $new, $(nproc) processors, $(free -g | awk '/^Mem/ {print $2}') GiB, $(git --version)"
cat > "$work/fix.patch" <<'EOF_PATCH'
diff --git a/internal/indexer/builder_dedicated_claimed.go b/internal/indexer/builder_dedicated_claimed.go
index adfb89c42..2f450c26b 100644
--- a/internal/indexer/builder_dedicated_claimed.go
+++ b/internal/indexer/builder_dedicated_claimed.go
@@ -1062,15 +1062,11 @@ func claimedBaseWorkingTreeState(ctx context.Context, rootPath string) (head str
 	if err != nil || head == "" {
 		return "", false, false
 	}
-	// --no-optional-locks for the same reason the indexer uses it: status would
-	// otherwise refresh Git's cached stat data under the worktree index lock,
-	// and indexing is a read-only observer that must not compete with a user's
-	// own git add.
-	status, err := gitcmd.Output(probe, rootPath, "--no-optional-locks", "status", "--porcelain")
+	changed, err := workingTreeChanged(probe, rootPath)
 	if err != nil {
 		return head, false, false
 	}
-	return head, status == "", true
+	return head, !changed, true
 }
 
 // claimedBaseGitProbeTimeout bounds the predicate's own shell-outs. It matches
diff --git a/internal/indexer/builder_dedicated_claimed_copy_test.go b/internal/indexer/builder_dedicated_claimed_copy_test.go
index e6518eb6d..02311ceff 100644
--- a/internal/indexer/builder_dedicated_claimed_copy_test.go
+++ b/internal/indexer/builder_dedicated_claimed_copy_test.go
@@ -309,6 +309,30 @@ func TestClaimedDedicatedBaseReparsesWhenTheWorkingTreeStateIsUnreadable(t *test
 	}
 }
 
+// The file watcher's probe file is no uncommitted change. A checkout that is
+// indexed and claimed while the file lies in its root still has its base
+// copied.
+func TestClaimedDedicatedBaseCopiesBesideTheWatcherProbeFile(t *testing.T) {
+	builder, request, claim, logs := claimedCopyFixture(t)
+	if err := os.WriteFile(filepath.Join(request.RootPath, nextProbeBase(0)), nil, 0o600); err != nil {
+		t.Fatal(err)
+	}
+	indexGenerationZero(t, builder, request)
+	probe := &copyProbe{store: builder.Store}
+
+	buildClaimedBase(t, builder, ClaimedDedicatedBaseRequest{
+		Claim: claim, RootPath: request.RootPath, WorkspaceID: request.WorkspaceID,
+		ProjectID: request.ProjectID, CopySource: probe,
+	})
+
+	if route, reason := claimedRoute(t, logs); route != "copy_generation_zero" {
+		t.Fatalf("route = %q (%s), want the copy plan beside the watcher's probe file", route, reason)
+	}
+	if len(probe.calls) != 1 {
+		t.Fatalf("copy calls = %+v, want one", probe.calls)
+	}
+}
+
 // A working tree that is dirty NOW is the case the copy must refuse even when
 // generation zero was indexed clean: the working-copy view is continuously
 // re-indexed, so a base copied out of it could carry an edit that was never
diff --git a/internal/indexer/deferred_enrich_resume_scope_test.go b/internal/indexer/deferred_enrich_resume_scope_test.go
index a646e919b..f2568570c 100644
--- a/internal/indexer/deferred_enrich_resume_scope_test.go
+++ b/internal/indexer/deferred_enrich_resume_scope_test.go
@@ -64,6 +64,37 @@ func TestRunDeferredEnrich_ResumeScopeFollowsReparseKind(t *testing.T) {
 	})
 }
 
+// The whole-repository completion marker is written and trusted on a clean
+// checkout only. The file watcher's probe file must not get in its way: a pass
+// that runs while the file exists is recorded, so the next start does not
+// repeat it, and a start that meets the file still resumes a pass that is owed.
+func TestDeferredEnrichMarkerBesideTheWatcherProbeFile(t *testing.T) {
+	restart := func(store graph.Store, repo string) *Indexer {
+		idx := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
+		idx.SetRepoPrefix("r")
+		idx.SetRootPath(repo)
+		attachScopeSpy(idx, &scopeSpyProvider{})
+		return idx
+	}
+	t.Run("a finished pass is recorded", func(t *testing.T) {
+		idx, spy, repo := newScopeSpyIndexer(t)
+		_, err := idx.Index(repo)
+		require.NoError(t, err)
+		attachScopeSpy(idx, spy)
+		probe := filepath.Join(repo, nextProbeBase(0))
+		require.NoError(t, os.WriteFile(probe, nil, 0o600))
+		idx.runDeferredEnrich()
+		require.Len(t, spy.recorded(), 1, "the pass has to run")
+		require.NoError(t, os.Remove(probe))
+		assert.False(t, restart(idx.graph, repo).MaybeSeedPendingEnrich(), "the next start repeats the finished pass")
+	})
+	t.Run("an owed pass is resumed", func(t *testing.T) {
+		idx, _, repo := newScopeSpyIndexer(t)
+		require.NoError(t, os.WriteFile(filepath.Join(repo, nextProbeBase(0)), nil, 0o600))
+		assert.True(t, restart(idx.graph, repo).MaybeSeedPendingEnrich(), "the start leaves the owed pass undone")
+	})
+}
+
 // The whole-repo re-parse distrusts only points recorded before it. A first
 // pass that is cut records its own points over the re-parsed graph, so the
 // next pass in the same run resumes them — while still being forced past
diff --git a/internal/indexer/index_state.go b/internal/indexer/index_state.go
index aa82f18b4..0864c63f1 100644
--- a/internal/indexer/index_state.go
+++ b/internal/indexer/index_state.go
@@ -4,6 +4,7 @@ import (
 	"context"
 	"encoding/json"
 	"fmt"
+	"strings"
 	"time"
 
 	"go.uber.org/zap"
@@ -255,14 +256,36 @@ func repoHeadAndDirty(rootAbs string) (sha string, dirty bool) {
 	if err != nil {
 		return "", false
 	}
+	changed, err := workingTreeChanged(ctx, rootAbs)
+	if err != nil {
+		return sha, false
+	}
+	return sha, changed
+}
+
+// workingTreeChanged reports whether git lists an uncommitted change in the
+// checkout at root.
+//
+// The file watcher's own probe file does not count. When a watch starts,
+// confirmBackendWatchActive writes an empty file into the root and removes it
+// again, and a status read in that moment lists it as untracked. Everything
+// else counts, also a file with such a name that is staged, tracked or in a
+// subdirectory.
+func workingTreeChanged(ctx context.Context, root string) (bool, error) {
 	// Status may otherwise refresh Git's cached stat data by taking the
 	// worktree index lock. Indexing is a read-only observer and can run beside
 	// user commands such as git add, so it must not compete for index.lock.
-	status, err := gitcmd.Output(ctx, rootAbs, "--no-optional-locks", "status", "--porcelain")
+	status, err := gitcmd.Output(ctx, root, "--no-optional-locks", "status", "--porcelain")
 	if err != nil {
-		return sha, false
+		return false, err
 	}
-	return sha, status != ""
+	for line := range strings.SplitSeq(status, "\n") {
+		probe, untracked := strings.CutPrefix(line, "?? "+probeMarker)
+		if line != "" && (!untracked || strings.Contains(probe, "/")) {
+			return true, nil
+		}
+	}
+	return false, nil
 }
 
 // repoHeadProvenance is a HEAD commit and dirty bit a caller already holds.
diff --git a/internal/indexer/index_state_test.go b/internal/indexer/index_state_test.go
index 2313ac1ba..9d6c0055f 100644
--- a/internal/indexer/index_state_test.go
+++ b/internal/indexer/index_state_test.go
@@ -13,9 +13,14 @@ import (
 	"testing"
 	"time"
 
+	"github.com/stretchr/testify/assert"
 	"github.com/stretchr/testify/require"
+	"go.uber.org/zap"
 
+	"github.com/zzet/gortex/internal/config"
 	"github.com/zzet/gortex/internal/gitcmd"
+	"github.com/zzet/gortex/internal/graph"
+	"github.com/zzet/gortex/internal/thirdparty/fswatcher"
 )
 
 func TestRepoHeadAndDirtyDoesNotRefreshLinkedWorktreeIndex(t *testing.T) {
@@ -80,3 +85,114 @@ func requireIndexBytesEqual(t *testing.T, indexPath string, want []byte) {
 func sha256String(content []byte) string {
 	return fmt.Sprintf("%x", sha256.Sum256(content))
 }
+
+// probeFileCheckout is a clean checkout with one committed file in its root
+// and one in a subdirectory.
+func probeFileCheckout(t *testing.T) string {
+	t.Helper()
+	if _, err := exec.LookPath("git"); err != nil {
+		t.Skip("git binary not available in PATH")
+	}
+	root := canonicalTempRoot(t)
+	require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
+	for _, name := range []string{"tracked.go", filepath.Join("sub", "tracked.go")} {
+		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("package fixture\n"), 0o644))
+	}
+	runGit(t, root, "init", "-q", "-b", "main")
+	runGit(t, root, "config", "user.email", "test@example.invalid")
+	runGit(t, root, "config", "user.name", "Test")
+	runGit(t, root, "config", "commit.gpgsign", "false")
+	runGit(t, root, "add", ".")
+	runGit(t, root, "commit", "-q", "-m", "initial")
+	return root
+}
+
+// The file watcher's probe file leaves a clean checkout clean for both readers
+// of git status. A real change beside it still counts, and so does everything
+// that only looks like the probe file.
+func TestWatcherProbeFileIsNoUncommittedChange(t *testing.T) {
+	probe := nextProbeBase(0)
+	for _, tc := range []struct {
+		name    string
+		files   map[string]string
+		stage   bool
+		changed bool
+	}{
+		{name: "probe file", files: map[string]string{probe: ""}},
+		{name: "two probe files", files: map[string]string{probe: "", nextProbeBase(1): ""}},
+		{name: "probe file and a changed file", files: map[string]string{probe: "", "tracked.go": "package fixture\n\nfunc Changed() {}\n"}, changed: true},
+		{name: "probe file and a new file", files: map[string]string{probe: "", "new.go": "package fixture\n"}, changed: true},
+		{name: "staged file of that name", files: map[string]string{probe: ""}, stage: true, changed: true},
+		{name: "file of that name in a subdirectory", files: map[string]string{"sub/" + probe: ""}, changed: true},
+		{name: "directory of that name", files: map[string]string{probe + "/new.go": "package fixture\n"}, changed: true},
+		{name: "longer name", files: map[string]string{"notes" + probe: ""}, changed: true},
+	} {
+		t.Run(tc.name, func(t *testing.T) {
+			root := probeFileCheckout(t)
+			requireCheckoutChanged(t, root, false)
+			for name, content := range tc.files {
+				path := filepath.Join(root, filepath.FromSlash(name))
+				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
+				require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
+			}
+			if tc.stage {
+				runGit(t, root, "add", ".")
+			}
+			requireCheckoutChanged(t, root, tc.changed)
+		})
+	}
+}
+
+// requireCheckoutChanged asks both readers of git status whether root has
+// uncommitted changes.
+func requireCheckoutChanged(t *testing.T, root string, want bool) {
+	t.Helper()
+	head, err := gitcmd.Output(t.Context(), root, "rev-parse", "HEAD")
+	require.NoError(t, err)
+
+	sha, dirty := repoHeadAndDirty(root)
+	assert.Equal(t, head, sha)
+	assert.Equal(t, want, dirty, "the index's freshness stamp")
+
+	sha, clean, proved := claimedBaseWorkingTreeState(t.Context(), root)
+	assert.Equal(t, head, sha)
+	assert.True(t, proved, "the claimed base could not read git status")
+	assert.Equal(t, want, !clean, "the claimed base")
+}
+
+// Both readers are asked at the moment that matters: after a starting watcher
+// has written its probe file and before it removes it.
+func TestCheckoutStaysCleanWhileTheWatcherStarts(t *testing.T) {
+	root := probeFileCheckout(t)
+	idx := newTestIndexer(graph.New())
+	idx.SetRootPath(root)
+	w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
+	require.NoError(t, err)
+	w.startupBarrierMode = startupBarrierProbeConfirm
+
+	var backend *controllableBackend
+	w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
+		backend = newControllableBackend(func(ctx context.Context) error {
+			close(ready)
+			<-ctx.Done()
+			return ctx.Err()
+		})
+		return backend, nil
+	}
+	asked := false
+	w.confirmProbeWritten = func(probe string) {
+		if !asked {
+			asked = true
+			status, err := gitcmd.Output(t.Context(), root, "--no-optional-locks", "status", "--porcelain")
+			assert.NoError(t, err)
+			assert.Equal(t, "?? "+filepath.Base(probe), status, "git has to list the probe file here")
+			requireCheckoutChanged(t, root, false)
+		}
+		backend.events <- fswatcher.WatchEvent{Path: probe, Types: []fswatcher.EventType{fswatcher.EventCreate}}
+	}
+
+	require.NoError(t, w.Start([]string{root}))
+	t.Cleanup(func() { _ = w.Stop() })
+	assert.True(t, asked, "the watcher wrote no probe file")
+	assert.Equal(t, WatchModeLive, w.WatchStatus().Mode)
+}
EOF_PATCH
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
                self.rows.append((round(now, 1), *self.log(), os.path.getsize(self.store), *self.d.counters()))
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
    say('written during each step (steps can overlap): from minute, to minute, GiB, step')
    for begin, end, name in sorted(steps)[:70]:
        say(f'  {(begin - zero) / 60:.2f} | {(end - zero) / 60:.2f} | {(at(end) - at(begin)) / 2 ** 30:.1f} | {name}')
    minutes = {}
    for x in rows:
        minutes[int((x[0] - zero) // 60)] = x[5]
    say('written up to the end of each minute, GiB:', ' '.join(f'{m}:{(x - start) / 2 ** 30:.1f}' for m, x in sorted(minutes.items())))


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
    judged, shift = [w for w in everyone if w.judged], zero - d.since
    rows = [x for x in watch.rows if x[0] >= since]
    begin, end = (rows[0], rows[-1]) if rows else ((0,) * 9,) * 2
    if not shift:
        begin = (0,) * 9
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
        f' | builds stopped for the log {stops}, without a memory slot {disk} | written {end[5] - begin[5] >> 20} MiB | processor {end[6] - begin[6]:.0f} s | log at most {max((x[2] for x in rows), default=0) >> 20} MiB in use,'
        f' file {max((x[1] for x in rows), default=0) >> 20} MiB | memory at most {(max((x[7] for x in rows), default=0) if shift else end[8]) >> 10} MiB | store {end[4] >> 20} MiB | disk at least {watch.free >> 30} GiB free'
        f' | a right answer took {took[len(took) // 2] if took else 0:.2f} s in the middle, {took[-1] if took else 0:.1f} s at most | base: {route}')
    say(f'RESULT {title} | answers in the six worktrees:', ', '.join(f'{kind} {counts[True, kind]}' for kind in KINDS), '| in the main checkout:', ', '.join(f'{kind} {counts[False, kind]}' for kind in KINDS))
    both = counts + looks
    return {'total': total, 'ended': ended, 'wrong': counts[True, KINDS[-1]] + counts[False, KINDS[-1]], 'errors': counts[True, 'error'] + counts[False, 'error'], 'usual': usual, 'last': max(watch.layers, default=old),
            'first': first, 'later': {w.name: later[w.name] for w in judged} if later else {}, 'silent': sum(both[j, k] for j in (True, False) for k in (KINDS[-1], KINDS[2])),
            'failed': sum(both[j, k] for j in (True, False) for k in ('error', 'no answer')), 'written': (end[5] - begin[5]) / 2 ** 30, 'processor': end[6] - begin[6], 'base': route,
            'commits': len(commits), 'log': any(x[2] for x in rows)}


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
        rows = 'time,log_file,log_used,log_copied,store,written,processor,memory,memory_max\n' + ''.join(','.join(map(str, x)) + '\n' for x in watch.rows)
        pack(f'samples-{name}', rows.encode())
        rounds += [(w.name, 'looks in between, last part', w.looks) for w in everyone]
        answers = [(where, part, round(begin, 1), round(finish, 1), {q: (a.kind, sorted(a.hints), round(a.took, 2)) for q, a in answers.items()}) for where, part, some in rounds for begin, finish, answers in some]
        pack(f'answers-{name}', json.dumps(answers).encode())
        text = d.log.read_bytes()
        if len(text) > 60_000_000:
            often = {m for m, _ in collections.Counter(o['msg'] for _, o in log_lines(d)).most_common(5)}
            text = ''.join(t for t, o in log_lines(d) if o['msg'] not in often).encode()
        pack(f'log-{name}', text)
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
        f" | GiB written: v0.64.14 {v['written']:.1f}, before {[round(x['written'], 1) for x in before]}, new {n['written']:.1f} | processor seconds: {v['processor']:.0f}, {[round(x['processor']) for x in before]}, {n['processor']:.0f}"
        f" | base of new: {n['base']}")
    passed = checks[2][1] and checks[3][1] and (fast or checks[0][1] and checks[1][1])
    say(f"RESULT {'PASSED' if passed else 'NOT PASSED'} | {where} | upgrade with six worktrees" + ('' if not n['search'] else f" | first text search right on the first call in {sum(x[1] == 0 and x[0] is not None for x in n['search'])} of {len(n['search'])} worktrees (own rule)"))
    return passed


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

    where = f"{'small project | ' if MINI else ''}main checkout {'changed' if changed else 'clean'}"
    if order == ['empty']:
        v = phase(d, *versions['empty'], everyone, 300 if MINI else 5400, primary, 0, frozenset())
        if MINI and (v['total'] is None or not v['log'] or v['trouble']):
            say(f'RESULT not valid: the self-test did not see everything: {v}')
            os._exit(1)
        say(f"RESULT machine | {where} | empty store, {versions['empty'][1]} | all six right for good after {after(v['total'])} ({v['ended']}) | answers that are wrong without a hint {v['wrong']}, errors {v['errors']}")
        return
    v = phase(d, *versions['old'], everyone, 300 if MINI else 3000, primary, 0, frozenset())
    if MINI and (v['total'] is None or v['commits'] < len(SIZES) or not v['log'] or v['trouble']):
        say(f'RESULT not valid: the self-test did not see everything: {v}')
        os._exit(1)
    d.keep()
    runs, last = collections.defaultdict(list), max(k for k, x in enumerate(order) if x == 'new')
    for k, what in enumerate(order):
        binary, name = versions[what]
        name += ', again' if runs[what] else ''
        d.back()
        # `before` is stopped when everything has been right for a while, `new` runs until it rests and gets the first work as well.
        left, reserve = END - time.time(), 0 if MINI else sum({'before': 1500, 'new': 5400}[x] for x in order[k + 1:])
        limit = 300 if MINI else min(1200, left - 240 - reserve) if what == 'before' else max(600, min(5400, left - 1800 - reserve))
        if limit < 300:
            say('RESULT no time left for', name)
            continue
        n = phase(d, binary, name, everyone, limit, None, v['last'], v['usual'], (300 if MINI else 5400) if k == last else 0, what == 'new', reserve)
        undo(everyone)
        if MINI and (not n['log'] or n['trouble']):
            say(f'RESULT not valid: the self-test did not see everything after the upgrade: {n}')
            os._exit(1)
        runs[what].append(n)
    for x in runs['new']:
        verdict(where, v, x, runs['before'], None if MINI else float(os.environ.get('FIRST_BEFORE') or 0))
    n = runs['new'][-1]
    calls = [y for x in runs['new'] for y in x['search']]
    say(f"RESULT {'PASSED' if all(took is not None and not bad for took, bad in calls) else 'NOT PASSED'} | {where} | first text search after the upgrade in worktrees where nothing has changed: right on the first call in"
        f" {sum(took is not None and not bad for took, bad in calls)} of {len(calls)}")
    if 'noticed' in n:
        say(f"RESULT {'PASSED' if n['noticed'] == len(SIZES) and n['work'] is not None and not n['work errors'] else 'NOT PASSED'} | {where} | first work: a saved file is noticed without a text search in {n['noticed']} of {len(SIZES)} worktrees"
            f" within {ONLY_SYMBOLS} s, all right for good {after(n['saved'])} after the save, errors {n['work errors']}")
    ratio, share = (f"{x / v['total']:.2f}" if x and v['total'] else 'not known' for x in (n['total'], n.get('work')))
    say(f"RESULT machine | {where} | order {', '.join(order)} | V {after(v['total'])} ({v['ended']}) | N before {', '.join(after(x['total']) for x in runs['before'])}"
        f" | N new {', '.join(after(x['total']) for x in runs['new'])} ({n['ended']}, limit {n['limit'] / 60:.0f} minutes) | N new / V {ratio}"
        f" | answers after the upgrade that are wrong without a hint, and errors: before {[(x['wrong'], x['errors']) for x in runs['before']]}, new {[(x['wrong'], x['errors']) for x in runs['new']]} (v0.64.14: {v['wrong'], v['errors']})"
        f" | new: first text search where nothing has changed (seconds, answers before that were not right) {[x['search'] for x in runs['new']]}"
        f" | new, first work: a save is noticed without a text search in {n.get('noticed')} of 6, W {after(n.get('work'))} from the text searches on, {after(n.get('saved'))} from the save on, W / V {share},"
        f" answers that are wrong without a hint {n.get('work wrong')}, errors {n.get('work errors')}")
PY
cat > "$work/clean.py" <<'PY'
import collections, ctypes, os, re, shutil, sqlite3, statistics, struct, subprocess, sys, threading, time
import load
from load import P, say, git

OWN = 'gortex-watcher-handshake'


class Folder(threading.Thread):
    """Every file that appears in the main checkout or goes away, with the time, as the kernel reports it."""

    def __init__(self, root):
        super().__init__(daemon=True)
        libc = ctypes.CDLL(None, use_errno=True)
        self.fd, self.where, self.seen = libc.inotify_init1(os.O_CLOEXEC), {}, []
        for folder, names, _ in os.walk(root):
            if '.git' in names:
                names.remove('.git')
            # created, deleted, moved away, moved here, closed after writing
            number = libc.inotify_add_watch(self.fd, os.fsencode(folder), 0x100 | 0x200 | 0x40 | 0x80 | 0x8)
            if number < 0:
                raise OSError(ctypes.get_errno(), 'inotify_add_watch')
            self.where[number] = os.path.relpath(folder, root)
        self.start()

    def run(self):
        while True:
            try:
                data = os.read(self.fd, 1 << 16)
            except OSError:
                return
            now, at = time.time(), 0
            while at < len(data):
                number, mask, _, size = struct.unpack_from('iIII', data, at)
                name = os.fsdecode(data[at + 16:at + 16 + size].rstrip(b'\0'))
                at += 16 + size
                self.seen.append((now, mask, os.path.normpath(os.path.join(self.where.get(number, '?'), name))))

    def lives(self):
        """{file: (appeared, went away or None)}"""
        found = {}
        for at, mask, name in self.seen:
            if mask & (0x100 | 0x80):
                found[name] = (at, None)
            elif mask & (0x200 | 0x40):
                found[name] = (found.get(name, (None, None))[0], at)
            elif name not in found:
                found[name] = (at, None)
        return found


class Status(threading.Thread):
    """`git status` of the main checkout, once a second."""

    def __init__(self, primary, env):
        super().__init__(daemon=True)
        self.primary, self.env, self.over, self.found, self.calls = primary, env, threading.Event(), [], 0
        self.start()

    def ask(self):
        self.calls += 1
        return subprocess.run(['git', '--no-optional-locks', 'status', '--porcelain', '--untracked-files=all'], cwd=self.primary, env=self.env,
                              capture_output=True, text=True).stdout.strip()

    def run(self):
        while not self.over.wait(1):
            text = self.ask()
            if text:
                self.found.append((time.time(), text))


def wrap(d):
    """Puts a git and a go in front of the real ones that write down what the daemon asks. What `git status` answers is written down too."""
    folder = d.root / 'bin'
    folder.mkdir()
    d.plain = dict(d.env)
    d.gits, d.gos = d.root / 'git-calls.txt', d.root / 'go-calls.txt'
    for name, text in (('git', f'''#!/bin/bash
case " $* " in
  *" status "*|*" ls-files "*)
    read -r who < /proc/$PPID/comm; t=$(mktemp); b=$EPOCHREALTIME; "{shutil.which('git')}" "$@" > "$t"; code=$?; e=$EPOCHREALTIME
    if [[ " $* " == *" status "* ]] || grep -q {OWN} "$t"; then
      printf '%s\\t%s\\t%s\\t%s\\t%s\\t%s\\n' "$b" "$e" "$who" "$PWD" "$*" "$(head -c 1500 "$t" | tr '\\0\\n\\t' ';; ')" >> "{d.gits}"
    fi
    cat "$t"; rm -f "$t"; exit $code ;;
esac
exec "{shutil.which('git')}" "$@"
'''), ('go', f'''#!/bin/bash
printf '%s\\t%s\\t%s\\n' "$EPOCHREALTIME" "$PWD" "$*" >> "{d.gos}"
exec "{shutil.which('go')}" "$@"
''')):
        (folder / name).write_text(text)
        (folder / name).chmod(0o755)
    d.env = d.plain | {'PATH': f'{folder}:' + d.plain['PATH']}


def rows(path, n):
    try:
        found = [x.split('\t') for x in open(path, errors='replace').read().split('\n') if x]
    except OSError:
        return []
    return [x + [''] * (n - len(x)) for x in found]


def keep(d, name):
    shutil.rmtree(d.root / name, ignore_errors=True)
    d.keep()
    d.kept.rename(d.root / name)


def back(d, name):
    d.kept = d.root / name
    d.back()


def short(name):
    return re.sub(r'\d+', 'N', name)


def one(d, binary, name, primary, everyone, track=False, rest=False, limit=170, tell=False):
    """One start of the daemon, until the committed base is published (`rest`: until all answers are right and the daemon has nothing to do)."""
    for f in (d.gits, d.gos):
        f.unlink(missing_ok=True)
    look = Status(primary, d.plain)
    before, folder = look.ask(), Folder(primary)
    d.start(binary, name)
    d.text = False
    for w in everyone:
        w.reset(d)
    if track:
        tracking = subprocess.Popen([binary, 'track', '--loading-wait', '5m', str(primary)], cwd=primary, env=d.env, stdin=subprocess.DEVNULL, stdout=d.out, stderr=d.out)
    published, calm = None, 0
    while time.time() - d.since < limit:
        asking = [threading.Thread(target=w.round) for w in everyone]
        for t in asking:
            t.start()
        for t in asking:
            t.join()
        used = d.busy()
        time.sleep(1)
        calm = calm + 1 if d.busy() - used < .1 else 0
        published = published or next((o['ts'] for _, o in load.log_lines(d) if o['ts'] >= d.since and 'committed base published' in o['msg']), None)
        if track and tracking.poll():
            d.fail('the repository could not be tracked')
        probe = d.control('probe') or {}
        right = all(w.right(2) for w in everyone if w.judged)
        if rest and calm >= 6 and right and probe.get('ready') and probe.get('enriched') and (not track or tracking.poll() == 0) or not rest and published and time.time() - published > 2:
            break
    look.over.set()
    look.join()
    after = look.ask()
    for w in everyone:
        w.close()
    d.stop()
    time.sleep(.2)
    lives, zero = folder.lives(), d.since
    plans = [(o['ts'], o.get('route'), o.get('reason')) for _, o in load.log_lines(d) if o['ts'] >= zero and 'claimed dedicated base source plan' in o['msg']]
    main = str(primary)
    asked = [(float(x[0]), float(x[1]), f'{x[4]}` (asked by {x[2]})', x[5], x[3], x[3] == main or f'-C {main} ' in f'{x[4]} ') for x in rows(d.gits, 6)]
    calls = [x for x in asked if x[5]]
    others = [x for x in asked if OWN in x[3] and not x[5]]
    dirty = [x for x in calls if x[3]]
    try:
        db = sqlite3.connect(f'file:{d.root}/store.sqlite?mode=ro', uri=True)
        stamp = db.execute('SELECT dirty, substr(indexed_sha, 1, 9) FROM repo_index_state WHERE view_gen = 0').fetchall()
        db.close()
    except sqlite3.Error as e:
        stamp = str(e)
    say(f'  {name} | base:', '; '.join(f'{at - zero:.3f} s {route} ({why})' for at, route, why in plans) or 'not claimed', '| published', f'{published - zero:.1f} s' if published else 'no',
        '| git status before the start:', before or 'empty', '| at the end:', after or 'empty', f'| {look.calls} times in between, not empty in {len(look.found)}',
        f"| the daemon's own git status of the main checkout: {len(calls)} calls, not empty in {len(dirty)}", f'| (dirty, commit) in the store: {stamp}')
    for x in look.found[:6]:
        say(f'      my git status at {x[0] - zero:.3f} s: {x[1][:300]}')
    for x in (calls if tell else dirty)[:30]:
        say(f"      the daemon's `git {x[2]} from {x[0] - zero:.3f} to {x[1] - zero:.3f} s: {x[3][:300] or 'empty'}")
    for file, (a, b) in list(lives.items())[:12]:
        say(f'      file in the main checkout: {file} |', 'was there before' if a is None else f'from {a - zero:.3f} s', '|', 'stays' if b is None else f'until {b - zero:.3f} s')
    if others:
        say(f"      in linked worktrees: {len(others)} answers of git with such a file, for example `git {others[0][2]} in {P(others[0][4]).name}: {others[0][3][:200]}")
    if tell:
        said = collections.Counter((P(x[1]).name, x[2][:230]) for x in rows(d.gos, 3))
        for (where, text), n in said.most_common(12):
            say(f'      {n} x `go {text}` in {where}')
    return {'plans': plans, 'dirty': dirty, 'lives': lives, 'calls': calls, 'others': len(others), 'mine': look.found, 'stamp': stamp, 'changed': before != after}


def tell(title, some):
    """One line for all starts of one kind."""
    first = collections.Counter(f'{x["plans"][0][1]} ({x["plans"][0][2]})' if x['plans'] else 'not claimed' for x in some)
    ours = [(b - a) * 1000 for x in some for n, (a, b) in x['lives'].items() if OWN in n and a and b]
    say(f'RESULT {title} | {len(some)} starts | first plan for the base: {dict(first)}'
        f" | the daemon's own git status of the main checkout listed a file in {sum(bool(x['dirty']) for x in some)} starts: {dict(collections.Counter(short(y[3]) for x in some for y in x['dirty']))}"
        f" | files that appeared in the main checkout: {dict(collections.Counter(short(n) for x in some for n in x['lives']))}"
        + (f' | each `{OWN}` file existed {min(ours):.0f} to {max(ours):.0f} ms, {statistics.median(ours):.0f} in the middle' if ours else '')
        + f" | git status differs between before the start and the end: {sum(x['changed'] for x in some)} | answers of git with such a file in linked worktrees: {sum(x['others'] for x in some)}")


def project(root, sums):
    """A small project: two packages of this repository. `sums`: with go.sum."""
    root.mkdir(parents=True)
    d, primary = load.Daemon(root), root / 'repo'
    git(d, root, 'clone', '-q', '--no-hardlinks', os.getcwd(), str(primary))
    git(d, primary, 'rm', '-q', '-r', '--', '.', ':!go.mod', *([':!go.sum'] if sums else []), ':!internal/daemon', ':!internal/config')
    git(d, primary, 'commit', '-q', '-m', 'small')
    return d, primary


def worktrees(d, primary):
    everyone = []
    for i, size in enumerate(load.SIZES, 1):
        path = d.root / f'tree{i}'
        git(d, primary, 'worktree', 'add', '-q', '-b', f'load-{i}', str(path), 'HEAD')
        tree, function, caller = load.commit(d, path, i, size)
        questions = [('new function', function, caller), ('old function', *load.OLD)]
        if i == len(load.SIZES):
            questions.append(('not committed', *load.loose(d, path, i)))
        everyone.append(load.Worktree(path.name, path, questions, size, tree))
    return everyone + [load.Worktree('main checkout', primary, [('old function', *load.OLD)], judged=False)]

COPY = 'copy_generation_zero'


def first(x):
    return x['plans'][0][1:] if x['plans'] else ('not claimed', '')


def main():
    root, end = P(sys.argv[1]).resolve(), time.time() + 60 * float(sys.argv[2])
    old, plain, fixed = (tuple(x.split('=', 1)) for x in sys.argv[3:6])
    d, primary = project(root / 'one', False)
    wrap(d)
    everyone = worktrees(d, primary)
    say(f'######## {old[0]}: first index with six worktrees ({time.strftime("%T", time.gmtime())})')
    tell(f'{old[0]}, first index with six worktrees', [one(d, old[1], 'set-up', primary, everyone, track=True, rest=True, tell=True)])
    keep(d, 'kept-six')
    say(f'######## the upgrade, always from the same copy of that store, with and without the change in turns ({time.strftime("%T", time.gmtime())})')
    found, k, extra = collections.defaultdict(list), 0, primary / f'.{OWN}-1-1-1-0'
    while time.time() < end - 6 * 60 and k < 12:
        turn = [(v, there) for there in (False, True) for v in (fixed, plain)]
        for (label, binary), there in turn if k % 2 == 0 else turn[::-1]:
            back(d, 'kept-six')
            if there:
                extra.write_bytes(b'')
            found[label, there].append(one(d, binary, f'{label} {"with the file " if there else ""}{k + 1}', primary, everyone, tell=not k))
            extra.unlink(missing_ok=True)
        k += 1
    for (label, there), x in found.items():
        tell(f'{label}, {"such a file lies there all the time" if there else "nothing done to the checkout"}', x)
    good = found[fixed[0], True] + found[fixed[0], False]
    met = sum(bool(x['dirty']) for x in found[fixed[0], False])
    copied, other = sum(first(x)[0] == COPY for x in good), collections.Counter(' '.join(map(str, first(x))) for x in good if first(x)[0] != COPY)
    without = [first(x) for x in found[plain[0], True]]
    refused = sum(r == 'reparse_git_tree' and why == 'the working tree has uncommitted changes' for r, why in without)
    say(f'RESULT with the change: the base was copied in {copied} of {len(good)} starts, otherwise: {dict(other)}'
        f' | in {met} of the {len(found[fixed[0], False])} starts without a file put there, the daemon still saw its own file in git status')
    say(f'RESULT without the change: with such a file the base was read again because of uncommitted changes in {refused} of {len(without)} starts (has to be all of them, otherwise this check shows nothing)')
    proves = len(without) >= 3 and refused == len(without)
    say(f'RESULT {"BAD, shows nothing" if not proves else "GREEN" if copied == len(good) else "RED"}')
    sys.exit(0 if proves and copied == len(good) else 1)


main()
PY
build() { # name, commit, patch
  local dir=$work/$1; mkdir -p "$dir"
  git worktree add -q --detach "$dir/src" "$2" && (cd "$dir/src" && { [ -z "${3:-}" ] || git apply "$3"; } && git diff --stat && go mod download && go build -o "$dir/gortex.exe" ./cmd/gortex 2> "$dir/build.txt") || { tail -20 "$dir/build.txt"; echo "RESULT BAD build of $1"; exit 2; }
  git worktree remove --force "$dir/src"
  echo "built $1 ($(date -u +%T))"
}
# The recorded Go check: a pass that finishes while the file exists is recorded, and an owed pass is resumed. With the change both
# cases have to pass, without it both have to fail.
flags=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
recorded() { go test -v -count="$1" "${flags[@]}" ./internal/indexer -run '^TestDeferredEnrichMarkerBesideTheWatcherProbeFile$' > "$work/test.txt" 2>&1; code=$?; }
git apply "$work/fix.patch" || { echo "RESULT BAD the change doesn't apply"; exit 2; }
recorded 3
if [ $code = 0 ] && [ "$(grep -c '^    --- PASS' "$work/test.txt")" = 6 ]; then echo "RESULT the recorded Go check, with the change: PASS, both cases three times"; else echo "RESULT the recorded Go check, with the change: FAIL, code $code"; tail -60 "$work/test.txt" | cut -c1-400; fi
git show HEAD:internal/indexer/index_state.go > internal/indexer/index_state.go; git show HEAD:internal/indexer/builder_dedicated_claimed.go > internal/indexer/builder_dedicated_claimed.go
recorded 1
if grep -q 'build failed' "$work/test.txt"; then echo "RESULT the recorded Go check, without the change: BAD, does not compile"; tail -20 "$work/test.txt"
else echo "RESULT the recorded Go check, without the change: $(grep -c '^    --- FAIL' "$work/test.txt") of 2 cases fail (has to be 2): $(grep -oE 'Messages: .*' "$work/test.txt" | cut -c11- | sort -u | tr '
' ';')"; fi
git checkout -q -- internal
build before "$old"; build without "$new"; build with "$new" "$work/fix.patch"
python3 "$work/clean.py" "$work/run" 40 "$old=$work/before/gortex.exe" "without the change=$work/without/gortex.exe" "with the change=$work/with/gortex.exe"
code=$?; echo "end, code $code"; exit $code
