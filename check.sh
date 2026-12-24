#!/bin/bash
# After an upgrade nobody watches a worktree until it is used. Here the first question that is asked in it once the daemon's start is over wakes it. What does that
# cost after an upgrade with six open worktrees, and does it find what was saved while no daemon ran?
# v0.64.14 indexes the project (two packages of this repository) in an empty store, with six linked worktrees. Each has one commit: three with 3 changed files,
# three with 8. The last one also has a change that isn't committed. Then two versions start in turn, one at a time, always from a copy of that same store:
#   without: the commit below this branch's own one (main): only a text search, an edit or a refresh wakes a worktree
#   new: the same, and a question wakes it too, but not before the start is over (c6f462d25 with the change below)
# An agent sits in each worktree and asks every 4 seconds whether the new function of its commit is found and its caller listed, and the same for a function that
# nobody changed. When everything rests, each worktree gets one text search, so that every worktree is awake in both versions and both have the same work to do:
# renew the six layers, remove the old ones and the old base. A start ends when that is done and nothing has been written for 15 s, or after 7 minutes. If the old
# base is still there then although everything else is done, later starts don't wait for it.
# One more agent asks for the function that nobody changed, one question at a time, about four times a second. From the moment on when all six layers are renewed and the old ones are being
# removed, three new functions are saved in one worktree, one after the other.
# In another worktree a file is saved before the upgrade, while no daemon runs; that is only printed. After each start of "new" (and the first one of "without") the
# same version starts again on the store it left, an ordinary restart, and before that a file is saved in all six worktrees.
# Parts: 1 main checkout clean, 2 one changed file in it, so that its base isn't copied but read again.
#   3: v0.64.13 instead of v0.64.14 at the beginning. Then v0.64.14, main, and main with the new layout of the links' table (#2802) upgrade that same store and
#   remove the same rows. How much do they write for a removed row, and for giving space back to the disk?
# Rule for parts 1 and 2, fixed on 24 December 2026, 18:15 CET, before the data. "new" against "without", the middles of all starts on the machine:
#   1. the new base is in use no later than 1.10 x;
#   2. all six worktrees are right for the first time no later than 1.10 x;
#   3. from its first right answer on, no worktree waits longer than 10 s for a right answer, in any start;
#   4. from its first right answer until all layers are renewed, at least 95 % of the answers in each worktree are right (all starts together);
#   5. every answer that isn't right says so, and there are no errors (the function saved while no daemon ran is asked for separately and doesn't count here);
#   6. written in all, for the same work: no more than 1.10 x. This limit was changed before any data: it used to count only what was written until everything
#      rested. In that time only "new" renews all layers and removes the old ones; "without" does the same work later, at the first text search in each worktree;
#   7. no start stands still, and as many get done as with "without";
#   8. after each ordinary restart, the file saved meanwhile is found within 15 s after the first question that is asked once the start is over, in every worktree;
#   9. at least 8 starts of each version;
#   10. while old layers are removed, the agent who asks one question at a time doesn't wait longer than with "without" during its own removal: 95 % of the
#       answers come within 1.25 x the time, or at most 0.05 s more. It counts from the first right answers on, and each version needs at least 30 such answers.
#       In the first run this limit compared all answers after the last layer was renewed: 36 against 4 on one machine. 30 of the 36 came from two
#       starts in which a round of all worktrees at once fell into that time, the 4 were single questions. Everything else is as in the first run;
#   11. a save that begins with the removal is found within 1.25 x the time, or at most 1 s more, in the middle.
# Printed without a limit: when the last worktree's layer is renewed, GiB written until all six are right and the base is in use, GiB written afterwards, rows
# removed, processor time, the longest answer during the removal.
# Rule for part 3, fixed at the same time: no more than 1.25 x the log per removed row of v0.64.14 is fine; above that we look for the table or index.
# Decides: the lines that begin with "RESULT PASSED", "RESULT NOT PASSED", "RESULT FINE" or "RESULT MORE".
# In the first run part 1 passed all of these limits, the 10th one with 253 against 36 answers. So only part 2 runs again.
set -uo pipefail
PART=2
export BEGIN=$(date +%s) MINI=1
work=${RUNNER_TEMP:-/tmp}/pair
mkdir -p "$work"
go mod download
main=$(git rev-parse HEAD^) wake=c6f462d250d12f33a3e5c51c2e852c3b723d2b59
for old in v0.64.13 v0.64.14; do git fetch -q --no-tags origin "refs/tags/$old:refs/tags/$old" 2> /dev/null; done
echo "$(nproc) processors, $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2), $(free -g | awk '/^Mem/ {print $2}') GiB, $(df -h --output=avail "$work" | tail -1 | tr -d ' ') free"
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
cat > "$work/pair.py" <<'PY'
import base64, bisect, collections, gzip, json, os, pathlib, queue, re, shutil, signal, socket, sqlite3, statistics, struct, subprocess, sys, threading, time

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
        while not self.stop.wait(.4 if MINI else 1):
            now, n = time.time(), n + 1
            try:
                self.rows.append((round(now, 1), *self.log(), os.path.getsize(self.store), *self.d.counters()))
                self.free = min(self.free, shutil.disk_usage(self.d.root).free)
            except (OSError, TypeError):
                pass
            if n % 2 and not MINI:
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


def twice(d, watch, title, since, zero, old):
    """Commit layers over the earlier base are built again over the new one. Who began one, how long did it take, and how much did the daemon write meanwhile (all of it)?"""
    rows = [x for x in watch.rows if x[0] >= since]
    layers = [x for number, x in sorted(watch.layers.items()) if number > old and x['kind'] == 'commit' and 'building' in x['states']]
    used = next((t for t, number in watch.base if number > old), None)

    def at(t):
        return next((x[5] for x in reversed(rows) if x[0] <= t), rows[0][5] if rows else 0)

    def spent(x):
        begin = x['states']['building']
        end, how = min(((t, state) for state, t in x['states'].items() if state != 'building' and t >= begin), default=(rows[-1][0] if rows else begin, 'not finished'))
        return end - begin, (at(end) - at(begin)) / 2 ** 20, f"{x['where']} from {(begin - zero) / 60:.2f} to {(end - zero) / 60:.2f} min, {end - begin:.1f} s, {(at(end) - at(begin)) / 2 ** 20:.0f} MiB, {how}"
    early, later = ([spent(x) for x in layers if (x['over'] <= old) == wanted] for wanted in (True, False))
    lines = collections.Counter(o['msg'].split(': ', 1)[-1] for _, o in log_lines(d) if o['ts'] >= since and 'the copy of the committed base' in o['msg'])
    plans = sum('claimed dedicated base source plan' in o['msg'] for _, o in log_lines(d) if o['ts'] >= since)
    for name, some in ('the earlier', early), ('the new', later):
        for *_, text in some:
            say(f'  commit layer over {name} base: {text}')
        say(f"RESULT {title} | commit layers begun over {name} base: {len(some)}, {sum(x[0] for x in some):.0f} s, {sum(x[1] for x in some):.0f} MiB written meanwhile")
    say(f"RESULT {title} | new base planned {plans} times, in use after {after(None if used is None else used - zero)} | layers and the copy: {', '.join(f'{n} x {text}' for text, n in lines.items()) or 'nobody waited'}")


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
    twice(d, watch, title, since, zero, old)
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




# Seconds after which a start whose new base isn't in use is looked at, after which it is ended, and how old the last step may be.
LOOK, ENOUGH, SILENT = 120, 240, 75
STEPS = ('daemon: warmup', 'committed base', 'dedicated base', 'daemon: ready', 'watcher')
OVER = 'daemon: enrichment complete'
# Seconds after its start until which a daemon has to have renewed all layers and removed the old ones, seconds without a write after that, seconds a restart is watched.
DONE, STILL, RESTART = 420, 15, 90
# How many new functions are saved while the old layers are removed, and the pause of the agent who asks all the time.
SAVES, TICK = 3, .2
# So many of that agent's answers during the removal are needed in each version before they are compared.
ENOUGH_ANSWERS = 30
# Is it worth waiting until the old base is removed? No longer after a start in which it was still there at the end although everything else was done; then a start ends
# so many seconds after the last layer was renewed.
patient, LATER = {'old base': True}, 45
# A file that was saved while no daemon ran has to be found so many seconds after the first question that was asked when the start of the daemon was over.
FOUND = 15
quiet = None


def say(*a, **kw):
    """Prints, or keeps the text of a start until it is known whether anybody needs it."""
    text = ' '.join(map(str, a))
    if quiet is None:
        print(text, flush=True)
    else:
        quiet.append(text)


def lines(d):
    return [(text, o) for text, o in log_lines(d) if o['ts'] >= d.since]


def pack_text(label, text):
    """Prints a long text in packed lines."""
    data = base64.b64encode(gzip.compress(text.encode())).decode()
    say(f'PACKED {label} ({len(text) >> 10} KiB)')
    for i in range(0, len(data), 3000):
        say(f'GZ {label} {data[i:i + 3000]}')


def programs(d):
    """The daemon and everything it started, with the age in seconds and the place in the kernel each of them waits in."""
    kids, texts = collections.defaultdict(list), {}
    for row in subprocess.run(['ps', '-ww', '-eo', 'pid,ppid,etimes,time,stat,wchan:24,args'], capture_output=True, text=True).stdout.split('\n'):
        x = row.split(None, 2)
        if len(x) == 3 and x[0].isdigit():
            kids[int(x[1])].append(int(x[0]))
            texts[int(x[0])] = x[2]

    def show(pid, depth):
        say(f'      {"   " * depth}{pid} {texts.get(pid, "is gone")[:300]}')
        for k in kids[pid]:
            show(k, depth + 1)

    say('      number, age in seconds, processor time, state, waits in, command')
    show(d.p.pid, 0)
    say(f'      {sum("gortex.exe mcp" in x for x in texts.values())} sessions on the whole machine')


def safe(what, *a):
    try:
        what(*a)
    except Exception as e:
        say(f'      {what.__name__} failed: {type(e).__name__}: {e}')


def goroutines(text, label):
    """The goroutines that do the same in one group, the longest waiting groups first."""
    groups = collections.defaultdict(list)
    for block in re.split(r'\n[ \t]*\n', text):
        rows = block.strip('\n').split('\n')
        head = re.match(r'goroutine (\d+)\b[^\[]*\[([^\]]*)\]', rows[0])
        if not head:
            continue
        state, *more = head[2].split(', ')
        minutes = next((int(x.split()[0]) for x in more if x.split()[0].isdigit()), 0)
        frames = []
        for row in rows[1:]:
            if row.startswith('\t'):
                if frames:
                    frames[-1][1] = '/'.join(re.sub(r' \+0x\w+.*$', '', row.strip()).split('/')[-2:])
            else:
                frames.append([re.sub(r'\([^()]*\)$', '', row).replace('github.com/zzet/gortex/', '~/'), ''])
        groups[state, tuple(map(tuple, frames))].append((minutes, int(head[1])))
    own = {k: v for k, v in groups.items() if any('~/' in f or 'main.' in f for f, at in k[1])}
    say(f'      {sum(map(len, groups.values()))} goroutines in {len(groups)} groups, {len(own)} groups with code of this repository; those, the longest waiting first:')
    for (state, frames), some in sorted(own.items(), key=lambda x: (-max(x[1])[0], -len(x[1])))[:150]:
        say(f'      -- {label}: {len(some)} x [{state}], up to {max(some)[0]} minutes, goroutine {", ".join(str(n) for _, n in some[:5])}')
        for name, at in frames[:32]:
            say(f'           {name}  {at}')


def tell_steps(d, steps):
    for o in steps[-14:]:
        say(f"      {o['ts'] - d.since:7.1f} s | {o['msg'][:120]} |", ' '.join(f'{k}={v}' for k, v in o.items() if k not in ('ts', 'level', 'msg', 'caller', 'logger'))[:260])

class Guard(threading.Thread):
    """Looks at a start whose new base isn't in use after a long time, and ends the daemon with a list of all goroutines after a much longer time."""

    def __init__(self, d):
        super().__init__(daemon=True)
        self.d, self.label, self.over, self.verdict = d, d.name, threading.Event(), ''
        self.start()

    def run(self):
        for at in (LOOK, ENOUGH):
            while time.time() < self.d.since + at:
                if self.over.wait(5) or self.d.p.poll() is not None or base(self.d)['used']:
                    return
            say(f'  {self.label}: the new base is not in use after {at} s; the daemon and the programs it started:')
            safe(programs, self.d)
        d, used = self.d, self.d.busy()
        steps = [o for _, o in lines(d) if any(x in o['msg'] for x in STEPS)]
        safe(tell_steps, d, steps)
        time.sleep(10)
        age = time.time() - (steps[-1]['ts'] if steps else d.since)
        self.verdict = 'STUCK' if age > SILENT else 'SLOW'
        say(f'  {self.label}: {self.verdict}, the last step was {age:.0f} s ago, {d.busy() - used:.1f} processor seconds in the last 10 s')
        os.kill(d.p.pid, signal.SIGQUIT)
        try:
            d.p.wait(60)
        except subprocess.TimeoutExpired:
            say(f'  {self.label}: the daemon is still there after 60 s')
            d.p.kill()
        time.sleep(1)
        dump = ''
        for file in {d.log, d.root / 'daemon.log'}:
            text = file.read_text(errors='replace') if file.exists() else ''
            at = text.rfind('SIGQUIT: quit')
            if at >= 0:
                dump = text[at:]
        if dump:
            safe(goroutines, dump, self.label)
        else:
            say(f'  {self.label}: no list of goroutines found; the end of the output:', d.log.read_text(errors='replace')[-3000:])
        pack_text(f'log-{self.label}', ''.join(text for text, _ in lines(d)))


class Watched(Daemon):
    """A daemon that is ended when it stands still."""
    guard = None

    def start(self, binary, name):
        super().start(binary, name)
        self.guard = Guard(self)

    def calm(self):
        self.guard.over.set()
        self.guard.join()
        for name in ('d.sock', 'd.pid'):
            (self.root / name).unlink(missing_ok=True)
        return self.guard.verdict

    def fail(self, why):
        global quiet
        text, quiet = quiet or [], None
        say('\n'.join(text))
        super().fail(why)


def base(d):
    """Seconds after the start of the daemon: first plan of the new base, and since when it is in use. The number of plans, the last route,
    how many layers were begun before the first plan, and when the start was over."""
    some = [o for _, o in lines(d)]
    plans = [o for o in some if 'claimed dedicated base source plan' in o['msg']]
    begun = [o['ts'] for o in some if 'shadow-swap decision' in o['msg'] and o.get('derived_generation') is True]
    return {'planned': plans[0]['ts'] - d.since if plans else None, 'used': next((o['ts'] - d.since for o in some if 'committed base published' in o['msg']), None),
            'plans': len(plans), 'route': plans[-1].get('route') if plans else 'not claimed', 'early': sum(not plans or t < plans[0]['ts'] for t in begun), 'over': next((o['ts'] for o in some if o['msg'] == OVER), None)}


class Unseen(threading.Thread):
    """An agent in a worktree who asks every few seconds, from the start of the daemon on, for a function that was saved while no daemon ran."""

    def __init__(self, d, w, question):
        super().__init__(daemon=True)
        self.w, self.over = Worktree(f'{w.name}-unseen', w.path, [question], judged=False), threading.Event()
        self.w.reset(d)
        self.start()

    def run(self):
        while not self.over.is_set():
            begin = time.time()
            self.w.rounds.append(self.w.ask())
            if self.w.right(1):
                return
            self.over.wait(max(.5, begin + EVERY - time.time()))

    def result(self, over):
        """Seconds from the first question after the moment `over` until the function was found (0 if it was found before), None if it wasn't; answers that didn't say that something is missing."""
        self.over.set()
        self.join()
        self.w.close()
        d, rounds = self.w.d, self.w.rounds
        silent = sum(judge(a, frozenset()) == KINDS[-1] for _, _, answers in rounds for a in answers.values())
        if self.w.trouble:
            say(f'  {self.w.name}: trouble of the check: {self.w.trouble}')
        if not rounds or not self.w.right(1) or over is None:
            return None, silent
        asked = next((begin for begin, _, _ in rounds if begin >= over - d.since), None)
        return 0 if asked is None else rounds[-1][1] - asked, silent


def unseen(d, w, k):
    """Saves a new function in a worktree. Returns the file with its earlier content, and the question for the function."""
    changed = git(d, w.path, 'diff', '--name-only', 'HEAD~1').split()
    names = [n for n in go_files(d, w.path) if n not in changed]
    path = w.path / names[(len(names) // 4 + 7 * k) % len(names)]
    earlier = path, path.read_bytes(), path.stat().st_mtime_ns
    append(path, pair(f'UnseenE{k}N0', f'UnseenE{k}N1'))
    return earlier, ('saved while no daemon ran', f'UnseenE{k}N0', f'UnseenE{k}N1')


class Clock(threading.Thread):
    """An agent who asks about once a second for a function that nobody changed: how long does an answer take at any moment?"""

    def __init__(self, d, w):
        super().__init__(daemon=True)
        self.w, self.over, self.took = Worktree(f'{w.name}-clock', w.path, [], judged=False), threading.Event(), []
        self.w.reset(d)
        self.start()

    def run(self):
        w = self.w
        try:
            while not self.over.wait(TICK):
                if w.session is None or w.session.problem():
                    w.close()
                    w.session = Session(w.d, w.path, f'{w.d.name}-{w.name}')
                begin = time.time()
                self.took.append((begin, w.look(*OLD).took))
        except Exception as e:
            w.trouble = f'{type(e).__name__}: {e}'
        w.close()

    def end(self):
        self.over.set()
        self.join()


class Saver(threading.Thread):
    """Somebody who saves new functions in one worktree, one after the other, from the moment on when every worktree has its new layer and the old ones are removed. How long
    does it take until each of them is found with its caller?"""

    def __init__(self, d, w, files, begins):
        super().__init__(daemon=True)
        self.w, self.files, self.begins, self.over, self.earlier, self.saves = Worktree(f'{w.name}-saver', w.path, [], judged=False), files, begins, threading.Event(), [], []
        self.w.reset(d)
        self.start()

    def run(self):
        w = self.w
        try:
            while not self.begins():
                if self.over.wait(.2):
                    return
            w.session = Session(w.d, w.path, f'{w.d.name}-{w.name}')
            for k, path in enumerate(self.files):
                self.earlier.append((path, path.read_bytes(), path.stat().st_mtime_ns))
                begin, found = time.time(), None
                append(path, pair(f'SavedE{k}N0', f'SavedE{k}N1'))
                while found is None and time.time() - begin < 60 and not self.over.wait(.1):
                    if w.look(f'SavedE{k}N0', f'SavedE{k}N1').kind == 'right':
                        found = time.time()
                self.saves.append((begin, found))
                self.over.wait(1)
        except Exception as e:
            w.trouble = f'{type(e).__name__}: {e}'
        finally:
            w.close()

    def end(self):
        self.over.set()
        self.join()


def unchanged(d, w, n):
    """n Go files of a worktree that neither its commit nor anybody else has changed."""
    changed = git(d, w.path, 'diff', '--name-only', 'HEAD~1').split()
    names = [x for x in go_files(d, w.path) if x not in changed]
    return [w.path / names[(len(names) // 6 + 11 * k) % len(names)] for k in range(n)]


def restore(earlier):
    for path, data, at in reversed(list(earlier)):
        path.write_bytes(data)
        os.utime(path, ns=(at, at))


def renewed(watch, w, first_base):
    """When the worktree was served for the first time from a commit layer over the new base, None if it wasn't."""
    for at, (state, commit_layer, _) in list(watch.routes.get(w.name, [])):
        layer = watch.layers.get(commit_layer)
        if state == 'active' and layer and layer['over'] != first_base and layer['tree'] == w.tree and layer['over'] in [b for _, b in list(watch.base)]:
            return at


def settle(d, everyone, watch, first_base, saver, limit):
    """Rounds of questions until every worktree is served from a layer over the new base, the old base is gone and nothing has been written for a while. Says how it ended."""
    old_base = lambda: 'removed' not in watch.layers.get(first_base, {'states': {}})['states']
    judged = [w for w in everyone if w.judged]
    calm, last = time.time(), None
    while True:
        begin = time.time()
        asking = [threading.Thread(target=w.round) for w in everyone]
        for t in asking:
            t.start()
        for t in asking:
            t.join()
        if d.p.poll() is not None:
            return 'the daemon ended by itself'
        time.sleep(max(.5, begin + EVERY - time.time()))
        now = watch.rows[-1][5] if watch.rows else 0
        if last is None or now - last > 1 << 20:
            calm = time.time()
        last = now
        layers = [renewed(watch, w, first_base) for w in judged]
        rests = all(layers) and time.time() - calm > STILL and not (saver and saver.is_alive()) and all(w.right(2) for w in judged)
        if rests and (not old_base() or not patient['old base'] and time.time() - max(layers) > LATER):
            return 'done'
        if time.time() - d.since > limit:
            if not rests:
                return 'out of time'
            patient['old base'] = False
            return 'done, but the old base is still there'


def search_all(d, everyone):
    """One text search in every worktree, repeated until it is right. Returns the seconds and the number of answers before that weren't right, per worktree."""
    found = {}

    def one(w):
        start, bad = time.time(), 0
        session = Session(d, w.path, f'{d.name}-{w.name}-text')
        asker = Worktree(w.name, w.path, [('text search', w.questions[0][1], None)])
        asker.reset(d)
        asker.session = session
        while time.time() - start < 60 and d.p.poll() is None:
            if asker.look(w.questions[0][1], None).kind == 'right':
                found[w.name] = time.time() - start, bad
                break
            bad += 1
            time.sleep(1)
        session.close()

    asking = [threading.Thread(target=one, args=(w,)) for w in everyone if w.judged]
    for t in asking:
        t.start()
    for t in asking:
        t.join()
    return found


def removing(d):
    """Each turn in which rows of old layers were removed, and each one in which space was given back to the disk: begin, end, rows, bytes of the database's log for them, bytes given back."""
    turns = []
    for _, o in lines(d):
        if o['msg'] == 'indexer: deferred retirement committed a bounded burst':
            turns.append((o['ts'] - o.get('lane_hold', 0), o['ts'], o.get('rows_deleted', 0), o.get('wal_bytes', 0) if o.get('wal_delta_valid') else 0, 0))
        elif o['msg'] == 'daemon: incremental store reclamation finished':
            turns.append((o['ts'] - o.get('elapsed', 0), o['ts'], 0, 0, o.get('reclaimed_bytes', 0)))
    return sorted(turns)


def joined(turns, begin):
    """The time from `begin` on in which something was removed or given back. Turns with at most 2 s between them become one span."""
    spans = []
    for a, b, *_ in turns:
        if b < begin:
            continue
        if spans and a <= spans[-1][1] + 2:
            spans[-1][1] = max(spans[-1][1], b)
        else:
            spans.append([a, b])
    return spans


def cost(watch, turns, begin):
    """What the turns from `begin` on wrote, in GiB: into the log for the removed rows, into the store for them, and for giving space back. It's only true if nothing else is
    written at that time, so `begin` is the moment when the last layer was ready."""
    turns, rows = [t for t in turns if t[0] >= begin], list(watch.rows)
    if not turns or not rows:
        return {'late rows': 0, 'late log': 0, 'late store': 0, 'late back': 0, 'giving': 0}
    times = [x[0] for x in rows]

    def at(t):
        """Bytes written up to t; between two readings in proportion to the time."""
        i = bisect.bisect_right(times, t)
        if i in (0, len(rows)):
            return rows[0 if i == 0 else -1][5]
        return rows[i - 1][5] + (rows[i][5] - rows[i - 1][5]) * (t - times[i - 1]) / max(.001, times[i] - times[i - 1])
    log, giving = sum(t[3] for t in turns), sum(at(t[1]) - at(t[0]) for t in turns if t[4])
    everything = at(max(t[1] for t in turns) + 3) - at(turns[0][0])
    return {'late rows': sum(t[2] for t in turns), 'late log': log / 2 ** 30, 'late store': (everything - log - giving) / 2 ** 30, 'late back': sum(t[4] for t in turns) / 2 ** 30, 'giving': giving / 2 ** 30}


def upgrade(d, versions, key, name, everyone, v, show, saves):
    """One start of one version from the same store: questions until everything rests, then one text search in each worktree, then questions until the work that an
    upgrade brings is done. Its whole report is printed when `show` is set or something is wrong."""
    global quiet
    d.back()
    quiet = []
    judged, w = [x for x in everyone if x.judged], everyone[2]
    earlier, question = unseen(d, w, 3)
    files, first_base = unchanged(d, judged[1], SAVES), v['base']
    say(f'######## {name} starts ({time.strftime("%T", time.gmtime())})')
    d.start(versions[key], name)
    d.text = False
    for x in everyone:
        x.reset(d)
    watch, asker, clock = Watch(d), Unseen(d, w, question), Clock(d, judged[0])
    saver = Saver(d, judged[1], files, lambda: all(renewed(watch, x, first_base) for x in judged)) if saves else None
    follow(d, everyone, 240)
    rested = time.time() - d.since
    searched = search_all(d, everyone)
    ended = settle(d, everyone, watch, first_base, saver, DONE)
    for x in everyone:
        x.halt()
    clock.end()
    if saver:
        saver.end()
    n = report(d, watch, everyone, f'small project, {name}', d.since, d.since, 'at rest' if ended.startswith('done') else ended, v['last'], v['usual'])
    n |= base(d) | {'key': key, 'searched': searched, 'rested': rested, 'trouble': [x.trouble for x in [*everyone, clock.w, *([saver.w] if saver else [])] if x.trouble]}
    turns = removing(d)
    n['rows'], n['row log'], n['back'] = sum(t[2] for t in turns), sum(t[3] for t in turns) / 2 ** 30, sum(t[4] for t in turns) / 2 ** 30
    n['per row'] = n['row log'] * 2 ** 20 / max(1, n['rows'])
    n |= cost(watch, turns, max((x['states'].get('ready', 0) for x in list(watch.layers.values())), default=0))
    right = None if n['first'] is None or n['used'] is None else d.since + max(n['first'], n['used'])
    n['until'] = None if right is None else next((x[5] for x in reversed(watch.rows) if x[0] <= right), 0) / 2 ** 30
    n['afterwards'] = None if right is None else n['written'] - n['until']
    times = {x.name: renewed(watch, x, first_base) for x in judged}
    n['renewed'] = None if None in times.values() else max(times.values()) - d.since
    # Per worktree, from its own first right answer on: the longest time without a right one, and the right answers until all layers are renewed.
    until, own = n['renewed'] if n['renewed'] else time.time() - d.since, {x.name: x.times()[0] for x in judged}
    n['gap'] = None if None in own.values() else max(x.since(own[x.name])[1] for x in judged)
    n['share'] = {x.name: collections.Counter(a.kind == 'right' for begin, _, answers in x.rounds if own[x.name] is not None and own[x.name] <= begin <= until for a in answers.values()) for x in judged}
    n['unseen'] = asker.result(n['over'])
    # How long did answers take while old layers were removed, and in the rest of the time from the first right answers on? How long did saves take?
    spans = joined(turns, d.since + n['renewed']) if n['renewed'] else []
    during = lambda a, b: any(a <= y and b >= x for x, y in spans)
    asked = [(begin, begin + took, took) for begin, took in clock.took] + [(begin + d.since, end + d.since, a.took) for x in everyone for begin, end, answers in x.rounds for a in answers.values()]
    n['asked'], n['asked else'] = [t for a, b, t in asked if during(a, b)], [t for a, b, t in asked if n['first'] and a >= d.since + n['first'] and not during(a, b)]
    n['removing'] = sum(b - a for a, b in spans)
    # The same for the agent who asks one question at a time, and for the whole removal: from the moment on when all six were right for the first time.
    whole = joined(turns, d.since + n['first']) if n['first'] else []
    inside = lambda a, b: any(a <= y and b >= x for x, y in whole)
    n['alone'] = [took for begin, took in clock.took if inside(begin, begin + took)]
    n['alone else'] = [took for begin, took in clock.took if n['first'] and begin >= d.since + n['first'] and not inside(begin, begin + took)]
    n['whole'] = sum(b - a for a, b in whole)
    n['saves'] = [(None if found is None else found - begin, during(begin, found or begin + 60)) for begin, found in (saver.saves if saver else [])]
    left = sorted(f"{number} {x['kind']} {x['where']}" for number, x in list(watch.layers.items()) if number <= v['last'] and 'removed' not in x['states'])
    say(f'  served from its new layer after: {", ".join(f"{k} {after(None if t is None else t - d.since)}" for k, t in times.items())} | layers from before that are still there: {", ".join(left) or "none"}')
    for x in everyone:
        x.close()
    watch.stop.set()
    watch.join()
    say(f'{name}: stopped within {d.stop():.0f} s')
    verdict = d.calm()
    n['stands'] = verdict or ('' if n['used'] and ended.startswith('done') else ended)
    n['gone'] = 'removed' in watch.layers.get(first_base, {'states': {}})['states']
    text, quiet = quiet, None
    if show or n['stands'] or n['silent'] or n['failed'] or n['trouble'] or n['gap'] is None or n['gap'] > 10:
        say('\n'.join(text))
    s = lambda x: 'never' if x is None else f'{x:.1f}'
    say(f"START {name} | six right for the first time {s(n['first'])}, for good {s(n['total'])}, longest gap {s(n['gap'])} s | base planned {s(n['planned'])}, in use {s(n['used'])}, {n['plans']} plans, {n['route']}"
        f" | start over {s(n['over'] and n['over'] - d.since)}, at rest {s(rested)}, last layer renewed {s(n['renewed'])}, everything {ended} | layers begun before the plan {n['early']}, commit layers {n['commits']}"
        f" | GiB written {s(n['until'])} until all six were right and the base in use, {s(n['afterwards'])} afterwards, {n['written']:.1f} in all | {n['rows']} rows removed, {n['per row']:.1f} KiB of log per row, {n['back']:.2f} GiB given back"
        f" | after the last layer was ready: {n['late rows']} rows removed, GiB of log {n['late log']:.2f}, of the store {n['late store']:.2f}, {n['late back']:.2f} GiB given back with {n['giving']:.2f} GiB written | {n['processor']:.0f} s processor")
    say(f"START {name} | {n['removing']:.1f} s of removal after the last layer was renewed; an answer took then {spread(n['asked'])}, otherwise {spread(n['asked else'])}"
        f" | saves from then on, seconds until found: {', '.join(s(took) + ('' if inside else ' (after the removal)') for took, inside in n['saves']) or 'none'}"
        f" | text search: {', '.join(f'{took:.1f} s after {bad} others' for took, bad in searched.values())} | saved while no daemon ran, in one worktree: found {s(n['unseen'][0])} s after the first question that came when the start was over,"
        f" {n['unseen'][1]} answers without a hint before | not right and doesn't say so {n['silent']}, errors {n['failed']}{' | ' + verdict if verdict else ''}{' | trouble of the check: ' + str(n['trouble']) if n['trouble'] else ''}"
        f" ({time.strftime('%T', time.gmtime())})")
    return n, '\n'.join(text), [earlier, *(saver.earlier if saver else [])]


def part(some, share):
    """The value that `share` of the numbers don't exceed."""
    return sorted(some)[min(len(some) - 1, int(share * len(some)))] if some else float('nan')


def spread(some):
    return f'{part(some, .5):.3f} s in the middle, {part(some, .95):.3f} at 95 %, {max(some):.2f} at most ({len(some)} answers)' if some else 'no answers'


def restart(d, versions, key, name, everyone, known):
    """The same version starts again on the store it left. Meanwhile a file was saved in every worktree. When is it found by somebody who only asks for functions?"""
    judged = [x for x in everyone if x.judged]
    earlier, questions = zip(*(unseen(d, w, 11 + i) for i, w in enumerate(judged)))
    d.start(versions[key], name)
    d.text = False
    watch, askers = Watch(d), [Unseen(d, w, q) for w, q in zip(judged, questions)]
    while time.time() - d.since < RESTART and any(x.is_alive() for x in askers) and d.p.poll() is None:
        time.sleep(.5)
    b = base(d)
    results = [x.result(b['over']) for x in askers]
    since = lambda t: 'never' if t is None else f'{t - d.since:.1f}'
    commits = sum(x['kind'] == 'commit' and number > known for number, x in list(watch.layers.items()))
    say(f"RESTART {name} | start over after {since(b['over'])} s | found {', '.join('never' if t is None else f'{t:.1f}' for t, _ in results)} s after the first question that came then"
        f" | answers without a hint before: {sum(n for _, n in results)} | {(watch.rows[-1][5] if watch.rows else 0) / 2 ** 20:.0f} MiB written, base {'read or copied again' if b['plans'] else 'kept'}, commit layers begun {commits}")
    watch.stop.set()
    watch.join()
    d.stop()
    verdict = d.calm()
    restore(earlier)
    for file in (d.log, d.root / 'daemon.log'):
        file.unlink(missing_ok=True)
    return {'key': key, 'over': b['over'], 'found': [t for t, _ in results], 'silent': sum(n for _, n in results), 'stands': verdict}


def rule(where, versions, found, restarts, judge_it, limit=1.1, least=8):
    """The rule, written down before any data. The middles of all starts on this machine, every other version against the first one."""
    first, *others = versions
    some = {key: [x for x in found if x['key'] == key] for key in versions}
    big = lambda x: float('inf') if x is None else x
    middle = lambda key, what: statistics.median(big(x[what]) for x in some[key])
    row = lambda key, what, digits=0: f"{middle(key, what):.{max(1, digits)}f} ({', '.join('never' if x[what] is None else f'{x[what]:.{digits}f}' for x in sorted(some[key], key=lambda x: big(x[what])))})"
    every = lambda key, what: [t for x in some[key] for t in x[what]]
    saved = lambda key: [big(took) for x in some[key] for took, _ in x['saves']]
    for key in versions:
        say(f"RESULT {where} | {key} | {len(some[key])} starts | base in use after {row(key, 'used')}, planned after {row(key, 'planned')} | all six right for the first time after {row(key, 'first')}, longest gap from then on {row(key, 'gap', 1)}")
        say(f"RESULT {where} | {key} | last worktree's layer renewed after {row(key, 'renewed')} | everything rested the first time after {row(key, 'rested')}")
        say(f"RESULT {where} | {key} | GiB written until all six were right and the base in use {row(key, 'until', 1)}, afterwards {row(key, 'afterwards', 1)}, in all {row(key, 'written', 1)}"
            f" | processor {row(key, 'processor')} s | base read again in {sum(x['route'] != 'copy_generation_zero' for x in some[key])} starts")
        say(f"RESULT {where} | {key} | old base removed in {sum(x['gone'] for x in some[key])} of {len(some[key])} starts | rows removed {row(key, 'rows')}, KiB of log per row {row(key, 'per row', 1)}, GiB given back {row(key, 'back', 2)}")
        late = {what: sum(x[what] for x in some[key]) for what in ('late rows', 'late log', 'late store', 'late back', 'giving')}
        say(f"RESULT {where} | {key} | after the last layer was ready, all starts together: {late['late rows']} rows removed, KiB per row {late['late log'] * 2 ** 20 / max(1, late['late rows']):.1f} of log and {late['late store'] * 2 ** 20 / max(1, late['late rows']):.1f} of the store"
            f" | {late['late back']:.2f} GiB given back, {late['giving'] / max(.001, late['late back']):.1f} GiB written for each of them")
        say(f"RESULT {where} | {key} | while old layers were removed, {sum(x['removing'] for x in some[key]):.0f} s in all, an answer took {spread(every(key, 'asked'))}; otherwise {spread(every(key, 'asked else'))}")
        say(f"RESULT {where} | {key} | the agent who asks one question at a time, from the first right answers on: while old layers were removed, {sum(x['whole'] for x in some[key]):.0f} s in all, an answer took {spread(every(key, 'alone'))}; otherwise {spread(every(key, 'alone else'))}")
        if saved(key):
            say(f"RESULT {where} | {key} | saves that began with the removal: found after {part(saved(key), .5):.1f} s in the middle, {max(saved(key)):.1f} s at most ({len(saved(key))} saves, {sum(inside for x in some[key] for _, inside in x['saves'])} of them during the removal)")
        say(f"RESULT {where} | {key} | saved while no daemon ran, in one worktree, after the upgrade: found after {['never' if x['unseen'][0] is None else round(x['unseen'][0], 1) for x in some[key]]} s"
            f" | text searches right on the first call {sum(bad == 0 for x in some[key] for _, bad in x['searched'].values())} of {len(some[key]) * len(SIZES)}")
        again = [x for x in restarts if x['key'] == key]
        if again:
            say(f"RESULT {where} | {key} | {len(again)} ordinary restarts: a file saved while no daemon ran is found after {[['never' if t is None else round(t, 1) for t in x['found']] for x in again]} s, answers without a hint before {sum(x['silent'] for x in again)}")
    if not judge_it:
        for new in others:
            times = middle(new, 'per row') / max(.001, middle(first, 'per row'))
            say(f"RESULT {'FINE' if times <= 1.25 else 'MORE THAN 1.25 x, FIND OUT WHICH TABLE OR INDEX'} | {where} | log per removed row, {new} against {first}: {times:.2f} x | written in all {middle(new, 'written') / middle(first, 'written'):.2f} x")
        return
    new, = others
    ratio = lambda what: middle(new, what) / middle(first, what)
    counts = {name: sum((x['share'][name] for x in some[new]), collections.Counter()) for name in some[new][0]['share']} if some[new] else {}
    share = {name: n[True] / max(1, n[True] + n[False]) for name, n in counts.items()}
    late = [t for x in restarts if x['key'] == new for t in x['found']]
    gaps = [x['gap'] for x in some[new]]
    stands = [x['stands'] for x in some[new] + [r for r in restarts if r['key'] == new] if x['stands']]
    alone = [every(key, 'alone') for key in (new, first)]
    enough = min(map(len, alone)) >= ENOUGH_ANSWERS
    slow, slow_before = (part(x, .95) if x else float('nan') for x in alone)
    save, save_before = (part(saved(key), .5) if saved(key) else float('nan') for key in (new, first))
    checks = [
        ('1 the new base is in use', ratio('used') <= limit, f"{ratio('used'):.2f} x"), ('2 all six are right for the first time', ratio('first') <= limit, f"{ratio('first'):.2f} x"),
        ('3 no worktree waits longer than 10 s for a right answer after its first one', all(g is not None and g <= 10 for g in gaps), f"longest {max((g for g in gaps if g is not None), default=0):.1f} s"),
        ('4 right answers in each worktree from its first one until all layers are renewed, all starts together, at least 95 %', bool(share) and min(share.values()) >= .95, ', '.join(f'{k} {p:.1%}' for k, p in share.items())),
        ('5 every answer that is not right says so, no errors', not any(x['silent'] or x['failed'] for x in some[new]), f"{sum(x['silent'] for x in some[new])}, {sum(x['failed'] for x in some[new])}"),
        ('6 written in all, for the same work', ratio('written') <= limit, f"{ratio('written'):.2f} x"),
        ('7 no start stands still, and as many get done as before', all(x == 'out of time' for x in stands) and len(stands) <= sum(x['stands'] == 'out of time' for x in some[first]), ', '.join(sorted(set(stands))) or '-'),
        (f'8 after an ordinary restart a file saved meanwhile is found within {FOUND} s in every worktree', bool(late) and all(t is not None and t <= FOUND for t in late), f"longest {'never' if None in late else round(max(late, default=0), 1)} s"),
        (f'9 at least {least} starts of each version', min(map(len, some.values())) >= least, ', '.join(f'{k} {len(x)}' for k, x in some.items())),
        (f'10 while old layers are removed, 95 % of the answers to single questions come within 1.25 x the time or 0.05 s more, at least {ENOUGH_ANSWERS} answers each', enough and slow <= max(1.25 * slow_before, slow_before + .05), f'{slow:.3f} against {slow_before:.3f} s, {len(alone[0])} and {len(alone[1])} answers'),
        ('11 a save that begins with the removal is found within 1.25 x the time or 1 s more, in the middle', save <= max(1.25 * save_before, save_before + 1), f'{save:.1f} against {save_before:.1f} s')]
    for name, fine, text in checks:
        say(f"RESULT rule | {where} | {name}: {text} | {'yes' if fine else 'NO'}")
    say(f"RESULT {'PASSED' if all(fine for _, fine, _ in checks) else 'NOT PASSED'} | {where} | {new} against {first}")


def main():
    root, kind, until = P(sys.argv[1]).resolve() / 'run', sys.argv[2], float(os.environ['BEGIN']) + 60 * float(sys.argv[3])
    old, versions = sys.argv[4], dict(x.split('=', 1) for x in sys.argv[5:])
    changed, keys = kind == 'changed', list(versions)
    root.mkdir(parents=True)
    d, primary, everyone = Watched(root), root / 'repo', []
    d.env['GOTRACEBACK'] = 'all'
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
    where = {'clean': 'main checkout clean', 'changed': 'main checkout changed', 'earlier': 'the same store of v0.64.13'}[kind]
    v = phase(d, old, 'before', everyone, 300, primary, 0, frozenset())
    if d.calm() or v['total'] is None or v['commits'] < len(SIZES) or not v['log'] or v['trouble']:
        say(f'RESULT not valid: the first index was not complete: {v}')
        os._exit(1)
    d.keep()
    db = sqlite3.connect(f"file:{root / 'store.sqlite'}?mode=ro", uri=True)
    v['base'] = db.execute('SELECT coalesce(max(active_generation_id), 0) FROM dedicated_graphs').fetchone()[0]
    db.close()
    if not v['base']:
        say('RESULT not valid: the store has no base before the upgrades')
        os._exit(1)
    say(f"the store before the upgrades: newest layer {v['last']}, base {v['base']}")
    found, restarts, texts, number, longest, k = [], [], {}, collections.Counter(), 0, 0
    while time.time() + longest * 1.1 < until:
        start = time.time()
        for key in keys[k % len(keys):] + keys[:k % len(keys)]:
            number[key] += 1
            name = f'{key}-{number[key]}'
            n, texts[name], earlier = upgrade(d, versions, key, name, everyone, v, number[key] == 1, kind != 'earlier')
            found.append(n)
            for file in (d.log, d.root / 'daemon.log'):
                file.unlink(missing_ok=True)
            if kind != 'earlier' and (key == keys[-1] or number[key] == 1):
                restarts.append(restart(d, versions, key, name + '-restart', everyone, n['last']))
            restore(earlier)
        k, longest = k + 1, max(longest, time.time() - start)
    rule(where, versions, found, restarts, kind != 'earlier')
    pack('starts', json.dumps(texts).encode())


main()
PY
build() { # name, commit, patch
  local dir=$work/$1 start=$SECONDS; mkdir -p "$dir"
  git worktree add -q --detach "$dir/src" "$2" && (cd "$dir/src" && { [ -z "${3:-}" ] || git apply "$3"; } && git diff --shortstat && go mod download && go build -o "$dir/gortex.exe" ./cmd/gortex 2> "$dir/build.txt") || { tail -20 "$dir/build.txt"; echo "RESULT BAD: $1 doesn't build"; exit 1; }
  git worktree remove --force "$dir/src"
  echo "$1 is built after $((SECONDS - start)) s ($2${3:+ with the change})"
}
build v0.64.14 v0.64.14
versions=()
if [ "${PART:-1}" = 3 ]; then
  layout=8a119fb592a9bf4d445ada4f3a1de3f4f82c717f
  git cat-file -e "$layout^{commit}" 2> /dev/null || git fetch -q --no-tags origin "$layout" || { echo "RESULT BAD: $layout can't be fetched"; exit 1; }
  build v0.64.13 v0.64.13
  build main 96f40d0dfdebcbf55f1d92342a4e06420215e1b2
  build main-2802 "$layout"
  kind=earlier until=75 old=v0.64.13
  for x in v0.64.14 main-2802 main; do versions+=("$x=$work/$x/gortex.exe"); done
else
  build new "$wake" "$work/new.patch"
  build without "$main"
  kind=clean until=80 old=v0.64.14
  [ "${PART:-1}" = 2 ] && kind=changed
  for x in without new; do versions+=("$x=$work/$x/gortex.exe"); done
fi
echo "######## $kind ($(date -u +%T))"
python3 "$work/pair.py" "$work" $kind $until "$work/$old/gortex.exe" "${versions[@]}" || { echo "RESULT BAD the test did not finish"; exit 1; }
echo "RESULT part ${PART:-1} is done"
