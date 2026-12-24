#!/bin/bash
# The first start of the daemon with an empty store, in a small project (two packages of this repository) with four linked worktrees
# that already exist. How long does it take until all answers are right in each worktree? v0.64.14, the commit below this branch's
# own one (main), and c6f462d25 with the change below ("tested": the first question that is asked once the daemon's start is over wakes
# a worktree), three times each, in turns on the same machine. For the first run of each version the daemon's log is printed.
# Rule, before the data: "tested" needs no longer than v0.64.14 in the middle, and no answer is wrong without saying so. Beside main it's only printed.
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/first
mkdir -p "$work"
go mod download
main=$(git rev-parse HEAD^) wake=c6f462d250d12f33a3e5c51c2e852c3b723d2b59 old=v0.64.14
cat > "$work/new.patch" <<'EOF_PATCH'
diff --git a/cmd/gortex/daemon_known_base_readiness_test.go b/cmd/gortex/daemon_known_base_readiness_test.go
index bb9719d49..46ee88d7c 100644
--- a/cmd/gortex/daemon_known_base_readiness_test.go
+++ b/cmd/gortex/daemon_known_base_readiness_test.go
@@ -4,8 +4,14 @@ import (
 	"context"
 	"errors"
 	"testing"
+	"time"
 
 	"github.com/stretchr/testify/require"
+	"go.uber.org/zap"
+
+	"github.com/zzet/gortex/internal/config"
+	"github.com/zzet/gortex/internal/graph/store_sqlite"
+	"github.com/zzet/gortex/internal/graphview"
 	"github.com/zzet/gortex/internal/indexer"
 )
 
@@ -133,3 +139,101 @@ func TestKnownStartupBaseJoinCancellationReleasesHeldGate(t *testing.T) {
 	require.ErrorIs(t, <-done, context.Canceled)
 	require.True(t, gate.IsOpen())
 }
+
+// TestAQuestionWakesAWorktreeOnceTheStartIsOver restarts a daemon that serves a
+// linked worktree, without an upgrade. A question during the start leaves the
+// worktree's coordinator stopped. The first one after the committed bases of
+// that start are published or given up starts it.
+func TestAQuestionWakesAWorktreeOnceTheStartIsOver(t *testing.T) {
+	base := startupPublicationEnv(t)
+	root := startupPublicationRepo(t, base, "tracked")
+	startupPublicationConsumer(t, base, root, "tracked-dependent")
+	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
+	defer cancel()
+
+	// boot runs one daemon's start up to the join of its committed bases.
+	boot := func(t *testing.T, prepare, atReady func(*daemonState)) (*daemonState, *indexer.ViewBuildGate, *warmupTimings) {
+		t.Helper()
+		state, err := buildDaemonState(zap.NewNop())
+		require.NoError(t, err)
+		t.Cleanup(func() {
+			state.basePublisher.Close()
+			_ = state.lifecycle.Close()
+			require.NoError(t, state.shared.Close())
+		})
+		gate := indexer.NewViewBuildGate()
+		state.lifecycle.SetBuildGate(gate)
+		prepare(state)
+		require.NoError(t, state.lifecycle.Seed(ctx))
+		mw, warmup := warmupDaemonStateContext(ctx, state, zap.NewNop(), func() { atReady(state) }, nil)
+		if mw != nil {
+			t.Cleanup(func() { _ = mw.Stop() })
+		}
+		require.NoError(t, warmup.err)
+		return state, gate, warmup
+	}
+	nothing := func(*daemonState) {}
+
+	var worktree string
+	if !t.Run("first start", func(t *testing.T) {
+		var owner indexer.RegisterResult
+		state, gate, _ := boot(t, func(state *daemonState) {
+			var err error
+			owner, err = state.lifecycle.Register(ctx, config.RepoEntry{Path: root}, indexer.TrackSourceCLI)
+			require.NoError(t, err)
+			require.NoError(t, owner.CatalogErr)
+		}, nothing)
+		_, err := joinKnownStartupBases(ctx, state.basePublisher, gate)
+		require.NoError(t, err)
+		gate.Open()
+		catalog := state.graph.(*store_sqlite.Store).Catalog()
+		checkouts, err := catalog.ListCheckouts(ctx, owner.FamilyID)
+		require.NoError(t, err)
+		for _, checkout := range checkouts {
+			if checkout.CheckoutID != owner.CheckoutID {
+				worktree = checkout.CheckoutID
+			}
+		}
+		require.NotEmpty(t, worktree)
+		require.True(t, state.lifecycle.ActivateCheckout(worktree, "test"))
+		require.Eventually(t, func() bool {
+			route, found, err := catalog.GetCheckoutRoute(ctx, worktree)
+			return err == nil && found && graphview.RouteReady(route)
+		}, time.Minute, 20*time.Millisecond, "the worktree was not routed")
+	}) {
+		return
+	}
+
+	for _, tc := range []struct {
+		name string
+		over func(*testing.T, *daemonState, *indexer.ViewBuildGate, *warmupTimings)
+	}{
+		{"base published", func(t *testing.T, state *daemonState, gate *indexer.ViewBuildGate, warmup *warmupTimings) {
+			_, err := joinKnownStartupBases(ctx, state.basePublisher, gate)
+			require.NoError(t, err)
+			publishWarmupCompletion(ctx, state, &realController{graph: state.graph}, zap.NewNop(), gate, warmup, 0, 0)
+		}},
+		{"base given up", func(t *testing.T, state *daemonState, gate *indexer.ViewBuildGate, _ *warmupTimings) {
+			_, err := joinKnownStartupBases(ctx, startupBaseJoinFunc(func(ctx context.Context) ([]indexer.InitialBasePublication, error) {
+				outcomes, err := state.basePublisher.JoinScheduled(ctx)
+				for i := range outcomes {
+					outcomes[i].Err = errors.New("the copy was given up")
+				}
+				return outcomes, err
+			}), gate)
+			require.Error(t, err)
+		}},
+	} {
+		t.Run(tc.name, func(t *testing.T) {
+			ask := func(state *daemonState) { state.lifecycle.NoteCheckoutUse(worktree, "test") }
+			state, gate, warmup := boot(t, nothing, ask)
+			ask(state)
+			require.Never(t, func() bool { return state.lifecycle.LiveCoordinators("") > 0 },
+				300*time.Millisecond, 10*time.Millisecond, "a question woke the worktree before the start was over")
+			tc.over(t, state, gate, warmup)
+			ask(state)
+			require.Eventually(t, func() bool { return state.lifecycle.LiveCoordinators("") == 1 },
+				30*time.Second, 10*time.Millisecond, "the first question after the start did not wake the worktree")
+		})
+	}
+}
diff --git a/docs/multi-repo.md b/docs/multi-repo.md
index ccb0eaa20..897a2bf89 100644
--- a/docs/multi-repo.md
+++ b/docs/multi-repo.md
@@ -395,10 +395,10 @@ automatic checkout the startup inventory sees keeps only its catalog row until a
 session or query selects it; the first selection wakes its coordinator, and the
 retry that follows finds the composed view built. A worktree already being served
 is answered from its persisted route after a restart. The first question in it
-starts its coordinator in the background, which picks up what was saved while
-nothing watched the worktree, so an answer can miss such a save until that build
-is done; a `search_text` needs the coordinator and waits up to five seconds for
-it. A `git worktree add` performed
+once warmup has completed starts its coordinator in the background, which picks
+up what was saved while nothing watched the worktree, so an answer can miss such
+a save until that build is done; a `search_text` needs the coordinator, starts it
+at any time and waits up to five seconds for it. A `git worktree add` performed
 while the daemon is running is built eagerly on discovery by default — set
 `views.lazy_worktree_activation: true` (or `GORTEX_WORKTREE_LAZY_ACTIVATION=1`,
 which overrides the file either way) to defer those too, for worktree-heavy trees
diff --git a/internal/indexer/checkout_lifecycle.go b/internal/indexer/checkout_lifecycle.go
index b277da746..8cb0f3222 100644
--- a/internal/indexer/checkout_lifecycle.go
+++ b/internal/indexer/checkout_lifecycle.go
@@ -743,9 +743,9 @@ func (l *CheckoutLifecycle) PropagateBaseAdvance(
 // checkout, so a base advance left pending for the next use is applied now;
 // that costs nothing when nothing is pending. A checkout with no coordinator
 // gets one: a parked checkout resumes (checkout_park.go), and a routed one left
-// dormant at startup is started in the background, because its route cannot
-// tell that a file was saved while nothing watched the checkout. The request
-// waits for neither.
+// dormant at startup is started in the background once the daemon's start is
+// over, because its route cannot tell that a file was saved while nothing
+// watched the checkout. The request waits for neither.
 func (l *CheckoutLifecycle) NoteCheckoutUse(checkoutID, reason string) {
 	if l == nil || checkoutID == "" {
 		return
@@ -775,10 +775,15 @@ func (l *CheckoutLifecycle) NoteCheckoutUse(checkoutID, reason string) {
 const coordinatorStartRetry = defaultCheckoutPollInterval
 
 // startDueLocked reports whether a use starts checkoutID's missing coordinator
-// now, and records that it does. A coordinator that cannot start costs its
-// checkout's readers one try per coordinatorStartRetry. Caller holds coordMu.
+// now, and records that it does. Nothing starts before the build gate opens at
+// the end of the daemon's start: until then the committed bases may still be
+// copied, and the coordinator would build a layer over the old base and make
+// the copy of the new one step aside. Such a use is not recorded, so the first
+// one afterwards starts the coordinator. A coordinator that cannot start costs
+// its checkout's readers one try per coordinatorStartRetry. Caller holds
+// coordMu.
 func (l *CheckoutLifecycle) startDueLocked(checkoutID string, now time.Time) bool {
-	if _, on := l.searchActivationWait(); !on || l.catalog == nil || l.mi == nil {
+	if _, on := l.searchActivationWait(); !on || l.catalog == nil || l.mi == nil || !l.buildGate().IsOpen() {
 		return false
 	}
 	if last, tried := l.useStarts[checkoutID]; tried && now.Sub(last) < coordinatorStartRetry {
diff --git a/internal/indexer/checkout_text_search.go b/internal/indexer/checkout_text_search.go
index 4baf8ecb7..5b72070c4 100644
--- a/internal/indexer/checkout_text_search.go
+++ b/internal/indexer/checkout_text_search.go
@@ -210,8 +210,9 @@ func pauseBefore(ctx context.Context, until time.Time) bool {
 //
 // A routed checkout left dormant at startup, or stopped with its route kept,
 // normally has a start on the way: the request's own use began it in the
-// background (NoteCheckoutUse). When that use came too soon after a start that
-// failed, the search starts the checkout itself if it qualifies: ready, served
+// background (NoteCheckoutUse). When that use started nothing, because the
+// daemon's own start is not over or a start of this checkout failed a moment
+// ago, the search starts the checkout itself if it qualifies: ready, served
 // automatically, and with a route that serves both slots
 // (searchCatalogVerdict). Any other checkout with no coordinator is refused at
 // once with no reason. The live-coordinator cap never refuses this activation:
diff --git a/internal/indexer/checkout_use_start_test.go b/internal/indexer/checkout_use_start_test.go
index 5b19f7ffb..24a9d10cf 100644
--- a/internal/indexer/checkout_use_start_test.go
+++ b/internal/indexer/checkout_use_start_test.go
@@ -106,6 +106,66 @@ func TestAUseRetriesAFailedStartAfterAPause(t *testing.T) {
 	require.True(t, f.lc.coordinatorRegistered(id))
 }
 
+// TestAUseStartsNothingWhileTheDaemonStarts: until the build gate opens, a use
+// leaves a dormant worktree alone. It does not count as a try either, so the
+// first use afterwards starts the coordinator at once.
+func TestAUseStartsNothingWhileTheDaemonStarts(t *testing.T) {
+	started := countCoordinatorStarts(t)
+	f := newLifecycleFixture(t)
+	defer f.close()
+	id := dormantRoutedFamily(t, f, CoordinatorLimits{}, "starting-wt")[0]
+	before := started(id)
+	gate := NewViewBuildGate()
+	f.lc.SetBuildGate(gate)
+	use := func() int {
+		f.lc.NoteCheckoutUse(id, "test")
+		f.lc.coordinatorStartWG.Wait()
+		return started(id) - before
+	}
+	require.Zero(t, use(), "a use started a coordinator before the daemon's start was over")
+	require.Zero(t, use())
+	gate.Open()
+	require.Equal(t, 1, use(), "the first use after the daemon's start did not start the coordinator")
+	require.True(t, f.lc.coordinatorRegistered(id))
+}
+
+// TestADormantCheckoutWakesInAStartThatFailed: after a failed start the build
+// gate stays closed, so a use starts nothing. A text search, an edit and a
+// refresh start the coordinator themselves.
+func TestADormantCheckoutWakesInAStartThatFailed(t *testing.T) {
+	f := newLifecycleFixture(t)
+	defer f.close()
+	names := []string{"searched-wt", "edited-wt", "refreshed-wt"}
+	wake := []func(id, root string){
+		func(id, _ string) {
+			_, _, err := f.lc.GrepCheckout(t.Context(), CheckoutTextQuery{CheckoutID: id, Query: dormantMarker(names[0])})
+			require.NoError(t, err)
+		},
+		func(id, root string) {
+			route, _ := f.routeOf(id)
+			m, err := f.lc.BeginCheckoutMutation(t.Context(), id, root, route.RouteEpoch)
+			require.NoError(t, err)
+			m.Close()
+		},
+		func(id, root string) {
+			_, err := f.lc.RequestCheckoutRefresh(t.Context(), id, root)
+			require.ErrorIs(t, err, ErrCheckoutMutationBusy)
+		},
+	}
+	ids := dormantRoutedFamily(t, f, CoordinatorLimits{}, names...)
+	f.lc.SetBuildGate(NewViewBuildGate())
+	// The search cannot be answered without a build, so do not wait long.
+	f.lc.SetSearchActivationWait(100 * time.Millisecond)
+	for i, id := range ids {
+		f.lc.NoteCheckoutUse(id, "test")
+		f.lc.coordinatorStartWG.Wait()
+		require.False(t, f.lc.coordinatorRegistered(id), "%s: a use started a coordinator", names[i])
+		wake[i](id, filepath.Join(f.dir, names[i]))
+		f.lc.coordinatorStartWG.Wait()
+		require.True(t, f.lc.coordinatorRegistered(id), "%s was not woken", names[i])
+	}
+}
+
 // TestAUseDoesNotStartAStoppedCheckout: a route can outlive the reason to
 // watch its worktree.
 func TestAUseDoesNotStartAStoppedCheckout(t *testing.T) {
EOF_PATCH
git fetch -q --no-tags origin "refs/tags/$old:refs/tags/$old" 2> /dev/null
echo "$old, main: $main, tested: $wake with the change, $(nproc) processors, $(free -g | awk '/^Mem/ {print $2}') GiB"
cat > "$work/asleep.py" <<'PY'
import collections, json, os, pathlib, queue, re, socket, sqlite3, subprocess, sys, threading, time, traceback

P = pathlib.Path
# Seconds: how long a question may take, how long a save may stay unnoticed, how long there are only questions about names that exist already.
PATIENCE, LIMIT, ONLY_KNOWN = 45, 30, 180
# What the agents ask about: only names that were there before the save, then the name of the new function too, then a text search too.
KNOWN, NAME, TEXT = 0, 1, 2
# The worktrees, by how the agent in them begins after the restart.
WAYS = {'symbols': 'a session that begins with questions about symbols', 'explore': 'a session that begins with explore', 'context': 'a session that begins with smart_context',
        'command': 'the command line, one program for each question'}
TASK = 'find where the daemon reads its configuration'
Record = collections.namedtuple('Record', 'at save question outcome says text')


def say(*a):
    print(*a, flush=True)


def broken(*a):
    """A mistake of this script must not look like a result."""
    say('RESULT not valid:', ''.join(traceback.format_exception(*a))[-1500:])
    os._exit(2)


sys.excepthook = broken
threading.excepthook = lambda a: broken(a.exc_type, a.exc_value, a.exc_traceback)


class Session:
    """One agent: its own `gortex mcp` process. Its parent is a shell in the worktree, as a real client would be."""

    def __init__(self, d, cwd):
        self.n, self.replies, self.gone = 0, queue.Queue(), False
        self.p = subprocess.Popen(['bash', '-c', '"$0" mcp; exit $?', d.binary], cwd=cwd, env=d.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=d.out,
                                  text=True, encoding='utf-8', bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        self.first = self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'sleep-check', 'version': '1'}})
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})
        self.rpc('tools/list', {})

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
        start = time.time()
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        while True:
            try:
                m = self.replies.get(timeout=max(.01, PATIENCE - (time.time() - start)))
            except queue.Empty:
                return {'error': {'code': 0, 'message': f'no answer in {PATIENCE} s'}}
            if m['id'] is None:
                return {'error': {'code': 0, 'message': 'the session ended'}}
            if m['id'] == self.n:
                return m

    def tool(self, name, **arguments):
        """(outcome, body, envelope): outcome is ok or error."""
        m = self.rpc('tools/call', {'name': name, 'arguments': arguments})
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


class Command:
    """The command line in the worktree."""

    def __init__(self, d, cwd):
        self.d, self.cwd = d, cwd

    def tool(self, name, **arguments):
        try:
            r = subprocess.run([self.d.binary, 'call', name, '--json', json.dumps(arguments), '--format', 'json'], cwd=self.cwd, env=self.d.env, stdin=subprocess.DEVNULL,
                               capture_output=True, text=True, timeout=PATIENCE)
        except subprocess.TimeoutExpired:
            return 'error', f'no answer in {PATIENCE} s', {}
        body = r.stdout if r.returncode == 0 else r.stdout + r.stderr
        try:
            body = json.loads(body)
        except ValueError:
            pass
        return 'error' if r.returncode else 'ok', body, {}

    def close(self):
        pass


class Daemon:
    def __init__(self, root, binary):
        self.root, self.binary = root, binary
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
        self.starts = 0

    def start(self):
        self.starts += 1
        self.log = self.root / f'log-{self.starts}.txt'
        self.out = open(self.log, 'a')
        self.since = time.time()
        self.p = subprocess.Popen([self.binary, 'daemon', 'start', '--backend-path', str(self.root / 'store.sqlite')], cwd=self.root, env=self.env,
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        while self.control('probe') is None:
            if time.time() - self.since > 300 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(.2)

    def fail(self, why):
        say('RESULT not valid:', why, '\n' + '\n'.join(t[:400] for t in self.log.read_text(errors='replace').split('\n')[-20:]))
        os._exit(2)

    def control(self, kind):
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(60)
        try:
            s.connect(str(self.root / 'd.sock'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'sleep-check'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def ready(self, limit=300):
        while not all((self.control('probe') or {}).get(k) for k in ('ready', 'enriched')):
            if time.time() - self.since > limit or self.p.poll() is not None:
                self.fail('the daemon did not get ready')
            time.sleep(.2)

    def rest(self, seconds=10, limit=240):
        """Waits until the daemon has used little processor time for some seconds."""
        begin = calm = time.time()
        used = self.busy()
        while time.time() - calm < seconds and time.time() - begin < limit:
            time.sleep(1)
            before, used = used, self.busy()
            if used - before > .3:
                calm = time.time()

    def busy(self):
        f = open(f'/proc/{self.p.pid}/stat').read().rsplit(')', 1)[1].split()
        return sum(map(int, f[11:15])) / os.sysconf('SC_CLK_TCK')

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=300)
        self.p.wait(300)
        self.out.close()


SAYS = ('fallback_reason', 'base_changed', 'stale', 'missing', 'index_frozen', 'worktree_mismatch', 'extractor_stale_langs', 'relations_pending', 'background_state',
        'warming', 'pending_file_count', 'data_state', 'incomplete', 'index_warning', 'stale_files', 'warmup_incomplete', 'graph_freshness')


def says(body, envelope):
    """What an answer says about itself: which view it comes from, whether it is exact and complete, and every warning."""
    places = [x for x in (body, body.get('freshness') if isinstance(body, dict) else None, envelope, envelope.get('freshness')) if isinstance(x, dict)]
    said = {}
    for x in places:
        for k, v in x.items():
            if k in ('exact', 'complete') or k in SAYS and v not in (None, False, '', 0, [], {}):
                said.setdefault(k, v if isinstance(v, (str, bool, int)) else 'yes')
            elif k == 'actual_view':
                said.setdefault('view', str(v).split(':')[0])
            elif k == 'caveat' and isinstance(v, dict):
                said.setdefault('caveat', v.get('class'))
    return ' '.join([f'exact={said.pop("exact", "-")}', f'complete={said.pop("complete", "-")}', f'view={said.pop("view", "-")}'] + [f'{k}={v}' for k, v in sorted(said.items())])


def strings(x):
    if isinstance(x, str):
        yield x
    for y in x.values() if isinstance(x, dict) else x if isinstance(x, list) else ():
        yield from strings(y)


class Save:
    """What an editor saves in one file: a function has one more line, and there is a new function, which calls one that was there before, and one that calls the new one."""

    def __init__(self, tree, number, name):
        self.path, self.name, self.number = tree.path / name, name, number
        self.function, self.caller = f'Saved{tree.number}S{number}N0', f'Saved{tree.number}S{number}N1'
        text = self.path.read_text(encoding='utf-8')
        self.changed, old = inner(text)
        first, rest = old.split('\n', 1)
        self.body = f'{first}\n\t_ = "saved {tree.number} {number}"\n{rest}'.rstrip('\n')
        above, below = text.split(old)
        comment = len(above)
        while above[:comment].endswith('\n') and above[:comment].rstrip('\n').rsplit('\n', 1)[-1].startswith('//') and not above[:comment].endswith('\n\n'):
            comment = above[:comment].rstrip('\n').rfind('\n') + 1
        pair = f'func {self.function}() int {{\n\treturn {tree.helper}()\n}}\n\nfunc {self.caller}() int {{\n\treturn {self.function}() + 1\n}}\n\n'
        self.text = above[:comment] + pair + above[comment:] + self.body + '\n' + below

    def write(self):
        self.path.write_text(self.text, encoding='utf-8', newline='\n')
        self.at = time.time()


def inner(text):
    """The first function without a receiver that has 5 to 40 lines and nothing that could be hidden as a secret: (its name, its text)."""
    for m in re.finditer(r'(?m)^func ([A-Za-z]\w*)\([^\n]*\{\n(?:.*\n)*?\}\n', text):
        if 5 <= m[0].count('\n') <= 40 and not re.search('token|secret|passw|key|auth|cred', m[0], re.I) and text.count(m[0]) == 1:
            return m[1], m[0]
    return None, ''


class Tree:
    """A worktree and the agent in it."""

    def __init__(self, d, number, way, path):
        self.d, self.number, self.way, self.path, self.agent, self.records, self.saves, self.prefix, self.rounds = d, number, way, path, None, [], [], '', []
        self.start, self.found, self.stage, self.helper, self.home = 'nothing', None, NAME, f'Helper{number}', ''

    def begin(self, first=False):
        self.agent = Command(self.d, self.path) if self.way == 'command' else Session(self.d, self.path)
        if first and self.way in ('explore', 'context'):
            start = time.time()
            outcome, body, envelope = self.agent.tool('explore', operation='task' if self.way == 'explore' else 'context', task=TASK, output={'format': 'json'})
            self.start = f'{outcome} after {time.time() - start:.1f} s, {says(body, envelope)}'

    def end(self):
        self.agent.close()

    def refused(self, body):
        text = body if isinstance(body, str) else json.dumps(body)
        code = re.search(r'"(?:error_)?code": "([a-z_]+)"', text)
        return 'no answer' if 'no answer in' in text else f'refused or failed: {code[1] if code else text[:120]}'

    def judge(self, answer, good, bad):
        """(outcome, what the answer says about itself, its text)"""
        outcome, body, envelope = answer
        text = json.dumps(body)
        return (('right' if good(body, text) else bad(text)) if outcome == 'ok' else self.refused(body)), says(body, envelope), text

    def callers(self, symbol, name, missing):
        answer = self.agent.tool('relations', operation='callers', target={'symbol': symbol}, options={'depth': 1, 'limit': 20}, output={'format': 'json'})
        return self.judge(answer, lambda body, text: re.search(rf'::{name}\b', text), lambda text: missing)

    def find(self, file, name):
        """Is this function found by its name? The answer also shows how the daemon calls the file."""
        def found(body, text):
            hit = re.search(rf'"([^"]*){re.escape(file)}::{name}"', text)
            if hit:
                self.prefix = hit[1]
            return hit
        return self.judge(self.agent.tool('search', operation='symbols', query=name, output={'format': 'json'}), found, lambda text: 'wrong: not found')

    def ask(self, save):
        """The questions about one save."""
        answer = self.agent.tool('read', operation='source', target={'symbol': f'{self.prefix}{save.name}::{save.changed}'}, output={'format': 'json'})
        part = f'saved {self.number} {save.number}'
        yield 'callers of the function that was there before', self.callers(f'{self.prefix}{self.home}::{self.helper}', save.function, 'wrong: the new caller is missing')
        yield 'source of the changed function', self.judge(answer, lambda body, text: any(save.body in s for s in strings(body)),
                                                           lambda text: 'wrong: only a part of the new text' if part in text else 'wrong: the old text')
        if self.stage != KNOWN:
            yield 'new function', self.find(save.name, save.function)
            yield 'callers of the new function', self.callers(f'{self.prefix}{save.name}::{save.function}', save.caller, 'wrong: no caller')

    def round(self, saves):
        begin, good = time.time(), True
        for number, question, (outcome, own, text) in [(-1, 'search for the function that was there before', self.find(self.home, self.helper))] + [(x.number, *q) for x in saves for q in self.ask(x)]:
            self.records.append(Record(time.time(), number, question, outcome, own, text))
            good = good and outcome == 'right'
        self.rounds.append((begin, time.time(), good))

    def text_search(self, save):
        outcome, body, envelope = self.agent.tool('search', operation='text', query=save.function, output={'format': 'json'})
        text = json.dumps(body)
        outcome = ('right' if f'{save.function}() int' in text else 'wrong: not found') if outcome == 'ok' else self.refused(body)
        self.records.append(Record(time.time(), save.number, 'text search', outcome, says(body, envelope), text))
        return outcome == 'right'

    def right_since(self, begin):
        """The end of the first round since then after which every round was right, or None."""
        good = None
        for start, end, right in reversed([r for r in self.rounds if r[0] >= begin]):
            if not right:
                break
            good = end
        return good


def together(trees, what):
    threads = [threading.Thread(target=what, args=(t,)) for t in trees]
    for t in threads:
        t.start()
    for t in threads:
        t.join()


def follow(trees, saves, begin, limit, pause, enough, stage=NAME):
    """Every agent asks about the last saves until its answers were right in some rounds one after the other, or until the limit. Returns the seconds per tree."""
    def one(tree):
        last, good, tree.stage, tree.found = 0, 0, stage, None if stage == TEXT else begin
        while time.time() - begin < limit and good < enough:
            if not tree.found and time.time() - last > 10:
                last = time.time()
                if tree.text_search(tree.saves[-1]):
                    tree.found = time.time()
            tree.round(tree.saves[-saves:])
            good = good + 1 if tree.rounds[-1][2] and tree.found else 0
            time.sleep(pause)
    together(trees, one)
    return {t.way: round(max(t.right_since(begin), t.found) - begin, 1) if t.right_since(begin) and t.found else None for t in trees}


def tell(tree, title, begin, end):
    """The answers of one step; equal ones that follow each other are one line."""
    groups, shown = {}, set()
    for r in tree.records:
        if begin <= r.at < end:
            rows = groups.setdefault((r.save, r.question), [])
            if rows and rows[-1][:2] == [r.outcome, r.says]:
                rows[-1][3:] = r.at, rows[-1][4] + 1, rows[-1][5]
            else:
                rows.append([r.outcome, r.says, r.at, r.at, 1, r.text])
    say(f'  {title}, worktree {tree.number} ({WAYS[tree.way]})')
    for (save, question), rows in sorted(groups.items()):
        for outcome, own, first, last, n, text in rows[:12]:
            say(f'    {f"save {save}" if save >= 0 else "no save"}, {question}: {outcome} | {own} | {n} x, {first - begin:.0f} to {last - begin:.0f} s')
            if outcome != 'right' and (question, outcome, own) not in shown:
                shown.add((question, outcome, own))
                say('       ', text[:420])


def journal(d, begin, title, pattern, most=60):
    """What the daemon wrote about its worktrees and builds."""
    say(f'  {title}')
    n = 0
    for text in open(d.log, errors='replace'):
        try:
            o = json.loads(text)
        except ValueError:
            continue
        if isinstance(o, dict) and 'ts' in o and re.search(pattern, o.get('msg', '')) and n < most:
            n += 1
            say(f"  {o['ts'] - begin:7.1f} s | {o['msg'][:120]} |", ' '.join(f'{k}={v}' for k, v in o.items() if k not in ('ts', 'level', 'msg', 'caller', 'logger', 'stacktrace', 'repo'))[:260])


class Watch(threading.Thread):
    """Once a second: which layers each worktree is served from."""

    def __init__(self, d):
        super().__init__(daemon=True)
        self.d, self.stop, self.routes = d, threading.Event(), {}
        self.start()

    def run(self):
        while not self.stop.wait(1):
            try:
                db = sqlite3.connect(f'file:{self.d.root}/store.sqlite?mode=ro', uri=True, timeout=5)
                rows = db.execute('SELECT c.root_path, r.state, coalesce(r.commit_generation_id, 0), coalesce(r.dirty_generation_id, 0)'
                                  ' FROM checkout_routes r JOIN checkouts c ON c.checkout_id = r.checkout_id').fetchall()
                db.close()
            except sqlite3.Error:
                continue
            for path, *route in rows:
                history = self.routes.setdefault(P(path).name, [])
                if not history or history[-1][1] != route:
                    history.append((time.time(), route))


def go_files(d, tree):
    found = []
    for n in subprocess.run(['git', 'ls-files', 'internal'], cwd=tree, env=d.env, check=True, capture_output=True, text=True).stdout.split('\n'):
        if n.endswith('.go') and not n.endswith('_test.go') and 'testdata/' not in n:
            text = (tree / n).read_text(encoding='utf-8')
            if text.count('\n') >= 60 and 'Code generated' not in text and 'import "C"' not in text and inner(text)[0]:
                found.append(n)
    return sorted(found)


def version(root, binary, name):
    """The whole course with one version. Returns the worktrees in which a save stayed unnoticed for too long."""
    say(f'######## {name} ({time.strftime("%T", time.gmtime())})')
    d = Daemon(root, binary)

    def git(cwd, *a):
        subprocess.run(['git', *a], cwd=cwd, env=d.env, check=True, capture_output=True)

    primary, trees = root / 'repo', []
    git(root, 'clone', '-q', '--no-hardlinks', os.getcwd(), str(primary))
    git(primary, 'rm', '-q', '-r', '--', '.', ':!go.mod', ':!internal/daemon', ':!internal/config')
    git(primary, 'commit', '-q', '-m', 'small')
    names = [n for n in go_files(d, primary) if n.startswith('internal/daemon/') and not re.search(r'_(windows|darwin|linux|unix|other|stub)\.go$', n)]
    for i, way in enumerate(WAYS, 1):
        path = root / f'tree{i}'
        git(primary, 'worktree', 'add', '-q', '-b', f'sleep-{i}', str(path), 'HEAD')
        tree = Tree(d, i, way, path)
        own = [names[(k * len(names) // 8 + i) % len(names)] for k in range(8)]
        assert len(set(own)) == 8, own
        tree.home = own[0]
        for k, n in enumerate(own[:3]):
            with open(path / n, 'a', encoding='utf-8', newline='\n') as f:
                f.write(f'\nfunc {tree.helper if k == 0 else f"Committed{i}F{k}"}() int {{\n\treturn {k if k != 1 else tree.helper + "()"}\n}}\n')
        git(path, 'commit', '-q', '-a', '-m', 'the branch')
        tree.saves = []
        tree.coming = [Save(tree, k, n) for k, n in enumerate(own[3:])]
        trees.append(tree)

    def save(number):
        for t in trees:
            t.coming[number].write()
            t.saves.append(t.coming[number])
        return time.time()

    # The first start: layers for each worktree, with a change that isn't committed. Then a save, while the daemon follows the worktrees.
    save(0)
    d.start()
    track = subprocess.run([binary, 'track', '--loading-wait', '10m', str(primary)], cwd=primary, env=d.env, stdin=subprocess.DEVNULL, stdout=d.out, stderr=d.out, timeout=700)
    if track.returncode:
        d.fail('the repository could not be tracked')
    d.ready()
    begin = time.time()
    together(trees, lambda t: t.begin())
    built = follow(trees, 1, begin, 240, 2, 3)
    say(f'RESULT {name} | first start, ready {begin - d.since:.0f} s after the start of the daemon, then seconds until each worktree has its layers and all answers are right:', built)
    journal(d, d.since, 'the first start, seconds after the start of the daemon', r'(?i)checkout|worktree|generation|base|enrich|layer|build', 90)
    for t in [t for t in trees if built[t.way] is None]:
        tell(t, 'first start', begin, time.time())
        say(f'RESULT {name} | worktree {t.number} ({t.way}) did not become right in the first start, so it is left out')
        t.end()
        trees.remove(t)
    if not trees:
        d.fail('no worktree became right in the first start')
    d.rest()
    say(f'RESULT {name} | a save while the daemon follows the worktree: right after', follow(trees, 1, save(1), 60, 1, 3))
    d.rest()
    together(trees, lambda t: t.end())
    d.stop()

    # A plain restart. One file is saved while no daemon runs, another one as soon as the new one is ready.
    save(2)
    d.start()
    watch = Watch(d)
    d.ready()
    loaded = time.time() - d.since
    begin = save(3)
    together(trees, lambda t: t.begin(first=True))
    first = follow(trees, 2, begin, ONLY_KNOWN, 5, 6, KNOWN)
    middle = time.time()
    say(f'RESULT {name} | plain restart, ready after {loaded:.0f} s | two saves (2: while it was stopped, 3: right after it was ready), only questions about names that existed before: right after', first)
    named = follow(trees, 2, middle, 60, 2, 3, NAME)
    middle2 = time.time()
    say(f'RESULT {name} | then questions about the new functions too: right after', named)
    then = follow(trees, 2, middle2, 60, 2, 3, TEXT)
    end = time.time()
    say(f'RESULT {name} | then a text search in each worktree too: right after', then)
    if None not in then.values():
        d.rest(5, 60)
        say(f'RESULT {name} | one more save after that: right after', follow(trees, 1, save(4), 60, 1, 3))
    for t in trees:
        say(f'  worktree {t.number}: first call of the session after the restart: {t.start}')
        tell(t, 'only names that existed before', begin, middle)
        tell(t, 'the new names too', middle, middle2)
        tell(t, 'a text search too', middle2, end)
    watch.stop.set()
    for where, history in sorted(watch.routes.items()):
        say(f'  {where} is served from (state, commit layer, layer of open changes), seconds after the second save:', '; '.join(f'{at - begin:.0f} {state} {a} {b}' for at, (state, a, b) in history))
    journal(d, begin, 'the start with the stored layers, seconds after the second save', 'checkout|worktree')
    wrong = [r for t in trees for r in t.records if begin <= r.at < middle and r.outcome.startswith('wrong')]
    silent = collections.Counter('caveat=' in r.says for r in wrong if 'exact=True' in r.says and 'complete=False' not in r.says and not re.search(' (?!caveat|complete|view)[a-z_]+=', r.says))
    red = [t for t in trees if first[t.way] is None or first[t.way] > LIMIT]
    say(f'RESULT {name} | {"RED" if red else "GREEN"} | a save has to be noticed within {LIMIT} s, with questions about names that existed before; not so in {len(red)} of {len(trees)} worktrees:',
        ', '.join(f'{t.number} ({t.way})' for t in red) or 'none', f'| wrong answers in that time {len(wrong)}, of these called exact and without a warning {silent[False] + silent[True]} ({silent[True]} of them say that the name may be mistyped)')
    together(trees, lambda t: t.end())
    d.stop()
    return red


if __name__ == '__main__':
    red = {name: version(P(sys.argv[1]).resolve() / name, binary, name) for name, binary in (x.split('=', 1) for x in sys.argv[2:])}
    sys.exit(1 if red['tested'] else 0)
PY
cat > "$work/first.py" <<'PY'
"""Only the first start: an empty store, a small project and four linked worktrees that already exist, each with a commit and a change that isn't committed.
How long does it take until all answers are right in each of them, and what does the daemon do in that time?"""
import collections, json, os, pathlib, re, sqlite3, struct, subprocess, sys, threading, time
import asleep
from asleep import P, WAYS, Daemon, Save, Tree, follow, go_files, say, tell, together

# Lines that say nothing about the order of events.
QUIET = re.compile('semantic provider registered|identified MCP client|schema migration|checkout lifecycle seed stage')


class Look(threading.Thread):
    """Twice a second: processor time, the size of the store's log file, the layers and what each worktree is served from."""

    def __init__(self, d):
        super().__init__(daemon=True)
        self.d, self.over, self.rows, self.layers, self.routes = d, threading.Event(), [], {}, {}
        self.start()

    def run(self):
        store = str(self.d.root / 'store.sqlite')
        while not self.over.wait(.5):
            now = time.time()
            try:
                size = os.path.getsize(store + '-wal')
                with open(store + '-shm', 'rb') as f:
                    head = f.read(100)
                page, used = struct.unpack_from('<HI', head, 14)
                copied, = struct.unpack_from('<I', head, 96)
                frame = (65536 if page == 1 else page) + 24
                io = dict(x.split(': ') for x in open(f'/proc/{self.d.p.pid}/io').read().strip().split('\n'))
                self.rows.append((now, self.d.busy(), size, used * frame, copied * frame, int(io['write_bytes'])))
            except (OSError, struct.error, KeyError, ValueError):
                pass
            try:
                db = sqlite3.connect(f'file:{store}?mode=ro', uri=True, timeout=5)
                layers = db.execute('SELECT g.generation_id, g.generation_kind, g.state, coalesce(g.base_generation_id, 0), g.error, c.root_path'
                                    ' FROM view_generations g LEFT JOIN checkouts c ON c.checkout_id = g.checkout_id').fetchall()
                routes = db.execute('SELECT c.root_path, r.state, coalesce(r.commit_generation_id, 0), coalesce(r.dirty_generation_id, 0)'
                                    ' FROM checkout_routes r JOIN checkouts c ON c.checkout_id = r.checkout_id').fetchall()
                db.close()
            except sqlite3.Error:
                continue
            for number, kind, state, over, error, path in layers:
                x = self.layers.setdefault(number, [kind, P(path).name if path else '-', over, '', {}])
                x[3] = error or x[3]
                x[4].setdefault(state, now)
            for number in set(self.layers) - {x[0] for x in layers}:
                self.layers[number][4].setdefault('removed', now)
            for path, *route in routes:
                history = self.routes.setdefault(P(path).name, [])
                if not history or history[-1][1] != route:
                    history.append((now, route))


def entries(d):
    for text in open(d.log, errors='replace'):
        try:
            o = json.loads(text)
        except ValueError:
            continue
        if isinstance(o, dict) and 'ts' in o and 'msg' in o:
            yield o


def line(o, begin, width):
    rest = ' '.join(f'{k}={v}' for k, v in o.items() if k not in ('ts', 'level', 'msg', 'caller', 'logger', 'stacktrace', 'repo', 'family'))
    return f"  {o['ts'] - begin:7.1f} s | {o['msg'][:130]} | {rest[:width]}"


def one(root, binary, name, long):
    say(f'######## {name} ({time.strftime("%T", time.gmtime())})')
    d = Daemon(root, binary)

    def git(cwd, *a):
        subprocess.run(['git', *a], cwd=cwd, env=d.env, check=True, capture_output=True)

    primary, trees = root / 'repo', []
    git(root, 'clone', '-q', '--no-hardlinks', os.getcwd(), str(primary))
    git(primary, 'rm', '-q', '-r', '--', '.', ':!go.mod', ':!internal/daemon', ':!internal/config')
    git(primary, 'commit', '-q', '-m', 'small')
    names = [n for n in go_files(d, primary) if n.startswith('internal/daemon/') and not re.search(r'_(windows|darwin|linux|unix|other|stub)\.go$', n)]
    for i, way in enumerate(WAYS, 1):
        path = root / f'tree{i}'
        git(primary, 'worktree', 'add', '-q', '-b', f'first-{i}', str(path), 'HEAD')
        tree = Tree(d, i, way, path)
        own = [names[(k * len(names) // 8 + i) % len(names)] for k in range(8)]
        tree.home = own[0]
        for k, n in enumerate(own[:3]):
            with open(path / n, 'a', encoding='utf-8', newline='\n') as f:
                f.write(f'\nfunc {tree.helper if k == 0 else f"Committed{i}F{k}"}() int {{\n\treturn {k if k != 1 else tree.helper + "()"}\n}}\n')
        git(path, 'commit', '-q', '-a', '-m', 'the branch')
        tree.saves = [Save(tree, 0, own[3])]
        tree.saves[0].write()
        trees.append(tree)
    d.start()
    look = Look(d)
    track = subprocess.run([binary, 'track', '--loading-wait', '10m', str(primary)], cwd=primary, env=d.env, stdin=subprocess.DEVNULL, stdout=d.out, stderr=d.out, timeout=700)
    if track.returncode:
        d.fail('the repository could not be tracked')
    tracked = time.time() - d.since
    d.ready()
    begin = time.time()
    together(trees, lambda t: t.begin())
    right = {t: x and round(x + begin - d.since, 1) for t, x in follow(trees, 1, begin, 300, 2, 3).items()}
    end = time.time()
    last = max(right.values()) if None not in right.values() else None
    log = list(entries(d))
    first = lambda words: next((round(o['ts'] - d.since, 1) for o in log if words in o['msg']), None)
    bases = [o for o in log if o['msg'] == 'claimed dedicated base source plan']
    result = {'indexed': tracked, 'right': last, 'routes': [(round(o['ts'] - d.since, 1), o.get('route'), o.get('reason')) for o in bases], 'base ready': first('committed base published'),
              'paused': sum('WAL headroom' in o['msg'] for o in log), 'log': max((x[2] for x in look.rows), default=0) / 2 ** 20, 'processor': look.rows[-1][1] if look.rows else None,
              'written': (look.rows[-1][5] if look.rows else 0) / 2 ** 20}
    say(f'RESULT {name} | first index {tracked:.1f} s after the start of the daemon | all answers right (seconds after the start of the daemon): {right} | base: {result["routes"]}, published at {result["base ready"]} s'
        f' | "paused for WAL headroom" {result["paused"]} times | largest log file {result["log"]:.0f} MiB | written {result["written"]:.0f} MiB | processor time {result["processor"]} s')
    say('  every 5 seconds: seconds after the start | processor seconds used in them | log file, MiB | of it in use, copied to the store | written since the start, MiB')
    rows, at = look.rows, 0
    for t in range(5, int(end - d.since) + 6, 5):
        some = [x for x in rows if x[0] - d.since <= t]
        if some:
            x = some[-1]
            say(f'    {t:4d} | {x[1] - at:5.1f} | {x[2] / 2 ** 20:5.0f} | {x[3] / 2 ** 20:5.0f} {x[4] / 2 ** 20:5.0f} | {x[5] / 2 ** 20:6.0f}')
            at = x[1]
    say('  layers: number, kind, worktree, on which layer | seconds after the start in each state | error')
    for number, (kind, where, over, error, states) in sorted(look.layers.items()):
        say(f'    {number} {kind} {where} on {over} | ' + ', '.join(f'{k} {v - d.since:.1f}' for k, v in states.items()) + (f' | {error[:200]}' if error else ''))
    for where, history in sorted(look.routes.items()):
        say(f'    {where} is served from (state, commit layer, layer of open changes):', '; '.join(f'{t - d.since:.1f} {state} {a} {b}' for t, (state, a, b) in history))
    if long:
        say('  the log of the daemon, seconds after its start')
        for o in log:
            if not QUIET.search(o['msg']):
                say(line(o, d.since, 420))
        for t in trees:
            tell(t, 'first start', begin, end)
    else:
        say('  what the daemon wrote: how often, first and last time in seconds after its start')
        seen = {}
        for o in log:
            if not QUIET.search(o['msg']):
                x = seen.setdefault(o['msg'], [0, o['ts'], 0])
                x[0], x[2] = x[0] + 1, o['ts']
        for text, (n, a, b) in sorted(seen.items(), key=lambda x: x[1][1]):
            say(f'    {n:4d} x {a - d.since:6.1f} to {b - d.since:6.1f} s | {text[:150]}')
        for o in bases:
            say(line(o, d.since, 400))
    together(trees, lambda t: t.end())
    look.over.set()
    look.join()
    d.stop()
    return result


def main():
    root, versions = P(sys.argv[1]).resolve(), [x.split('=', 1) for x in sys.argv[2:]]
    found = collections.defaultdict(list)
    for k in range(3):
        for name, binary in versions if k % 2 == 0 else versions[::-1]:
            found[name].append(one(root / f'{name}-{k}', binary, f'{name}, run {k + 1}', k == 0))
            subprocess.run(['rm', '-rf', str(root / f'{name}-{k}')])
    for name, some in found.items():
        say(f'RESULT {name} | seconds until all four worktrees are right: {[x["right"] for x in some]} | first index done: {[round(x["indexed"], 1) for x in some]} | base published: {[x["base ready"] for x in some]}'
            f' | routes: {[[r[1] for r in x["routes"]] for x in some]} | log file, MiB: {[round(x["log"]) for x in some]} | processor seconds: {[x["processor"] for x in some]}')


main()
PY
build() { # name, commit, patch
  local dir=$work/$1; mkdir -p "$dir"
  git worktree add -q --detach "$dir/src" "$2" && (cd "$dir/src" && { [ -z "${3:-}" ] || git apply "$3"; } && git diff --shortstat && go build -o "$dir/gortex.exe" ./cmd/gortex 2> "$dir/build.txt") || { tail -20 "$dir/build.txt"; echo "RESULT BAD build of $1"; exit 2; }
  git worktree remove --force "$dir/src"
  echo "built $1 ($(date -u +%T))"
}
build "$old" "$old"
build main "$main"
build tested "$wake" "$work/new.patch"
python3 "$work/first.py" "$work/run" "v0.64.14=$work/$old/gortex.exe" "main=$work/main/gortex.exe" "tested=$work/tested/gortex.exe" || { echo "RESULT not valid, code $?"; exit 2; }
