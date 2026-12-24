#!/bin/bash
# After a restart nobody watches a worktree until it is used. A question wakes it, but only once the daemon's start is over. The tests for
# that condition, on top of the commit below this branch's own one. Part 1: vet, the new tests, their neighbours and lint. Part 2: the tests
# notice small deliberate errors, and one of them says the same of main. Parts 3 and 4: the two halves of the package's tests.
set -uo pipefail
export LC_ALL=C
step() { echo "== $(date '+%T') $*"; }
go version; git log --format='  %h %s' -2 'HEAD^'
T=$(mktemp -d); X=./internal/indexer; C=./cmd/gortex; M=./internal/mcp; bad=0; PART=${PART:-1}
OS=Linux; [ "${RUNNER_OS:-Linux}" = Windows ] && OS=Windows
PY=python3; [ $OS = Windows ] && PY=python
FLAGS=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
[ $OS = Windows ] && FLAGS=()
NEW='^Test(AUse[A-Z].*|ADormantCheckoutWakesInAStartThatFailed|AQuestionWakesAWorktreeOnceTheStartIsOver|KnownStartupBaseJoin.*)$'
cat > "$T/change.patch" <<'EOF_PATCH'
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
git apply --check "$T/change.patch" 2>&1 | head -5
git apply "$T/change.patch" || git apply --ignore-whitespace "$T/change.patch" || { echo "RESULT $OS, the change applies: FAIL"; exit 1; }
git add -A; git diff --cached --stat | tail -1
result() { echo "RESULT $OS, $1: $2"; [ "$2" = "${2#FAIL}" ] || bad=1; }
green() { # name, least number of passed tests, arguments
  local n=$1 least=$2 t=$SECONDS; shift 2
  go test -v "${FLAGS[@]}" "$@" > "$T/out.txt" 2>&1; local rc=$? p; p=$(grep -c '^ *--- PASS' "$T/out.txt")
  if [ $rc = 0 ] && [ "$p" -ge "$least" ]; then result "$n" "PASS, $p passed, $(grep -c '^ *--- SKIP' "$T/out.txt") skipped, $((SECONDS-t)) s"
  else result "$n" "FAIL, code $rc, $p passed, $((SECONDS-t)) s"; failures; fi
}
failures() { # what failed in out.txt
  grep -E '^ *--- FAIL|^FAIL|panic:|WARNING: DATA RACE' "$T/out.txt" | sort | uniq -c | head -40
  grep -nE -B25 -A14 '^ *--- FAIL|panic:|\[build failed\]|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:' "$T/out.txt" | cut -c1-400 | head -260
}
red() { # name: the new tests have to compile and at least one has to fail
  local t=$SECONDS
  go test -v -count=1 -timeout 12m "${FLAGS[@]}" $X $C -run "$NEW" > "$T/out.txt" 2>&1; local rc=$?
  if grep -q '\[build failed\]\|\[setup failed\]' "$T/out.txt"; then result "$1" "FAIL, does not compile"; grep -E '\.go:[0-9]+' "$T/out.txt" | head -10
  elif [ $rc = 0 ]; then result "$1" "FAIL, no test notices it"
  else result "$1" "PASS, noticed after $((SECONDS-t)) s by: $(grep -oE -- '--- FAIL: [^ ]+' "$T/out.txt" | cut -c11- | sort -u | tr '\n' ' ')"; fi
}
if [ $PART = 1 ]; then
  step "vet"
  for tags in "" "gortex_indexer_sharded gortex_indexer_shard1" "gortex_indexer_sharded gortex_indexer_shard2"; do
    go vet -tags "$tags" $X > "$T/vet.txt" 2>&1 && result "vet [${tags}]" PASS || { result "vet [${tags}]" FAIL; head -40 "$T/vet.txt"; }
  done
  go vet $C > "$T/vet.txt" 2>&1 && result "vet of the command" PASS || { result "vet of the command" FAIL; head -40 "$T/vet.txt"; }
  go build ./... > "$T/vet.txt" 2>&1 && result "everything builds" PASS || { result "everything builds" FAIL; head -40 "$T/vet.txt"; }
  step "the new tests"
  green "the new tests, five times" 100 -count=5 -timeout 25m $X $C -run "$NEW"
  grep -E '^ *--- (PASS|SKIP)' "$T/out.txt" | sed 's/ (.*//' | sort | uniq -c | sort -rn | head -40
  step "their neighbours"
  green "the neighbours in the indexer" 80 -count=1 -timeout 45m $X -run 'Dormant|FirstLook|Park|StartupAdmission|ViewBuildGate|CheckoutMutation|CheckoutRefresh|SearchWait|TextSearch|LifecycleSeed|CheckoutReady|SetPrimary|Coordinator'
  green "the neighbours in the command" 20 -count=1 -timeout 30m $C -run 'DaemonWarm|Warmup|KnownStartup|HeldUntrack|InitialBase|ProbeDiscovery'
  green "the neighbours in the server" 5 -count=1 -timeout 30m $M -run 'Dormant|WorktreeView|WorktreeSearch|SupersededReceipt|PrecommitRefusal|AdmissionRoute'
  if [ $OS = Linux ]; then
    step "lint"
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 && "$(go env GOPATH)/bin/golangci-lint" run --timeout 20m --new-from-rev HEAD $X/... $C/... > "$T/lint.txt" 2>&1 && result lint "PASS: $(tail -1 "$T/lint.txt")" || { result lint FAIL; tail -40 "$T/lint.txt"; }
  fi
elif [ $PART = 2 ]; then
  cat > "$T/change.py" <<'PYEOF'
import pathlib, sys
L, K, W = 'internal/indexer/checkout_lifecycle.go', 'cmd/gortex/daemon_known_base_readiness.go', 'cmd/gortex/daemon_warmup_completion.go'
CONDITION = ' || !l.buildGate().IsOpen()'
changes = {
    'a question starts the worktree during the start': [(L, CONDITION, '')],
    'a question during the start counts as a try': [(L, CONDITION, ''), (L, '	l.useStarts[checkoutID] = now\n	return true\n', '	l.useStarts[checkoutID] = now\n	return l.buildGate().IsOpen()\n')],
    'a question never starts the worktree': [(L, CONDITION, ' || l.buildGate() != nil')],
    'nothing at all wakes the worktree while the gate is closed': [(L, 'func (l *CheckoutLifecycle) beginCheckoutActivation(checkoutID string) (started, already bool) {\n',
        'func (l *CheckoutLifecycle) beginCheckoutActivation(checkoutID string) (started, already bool) {\n	if !l.buildGate().IsOpen() {\n		return false, false\n	}\n')],
    'a base that was given up keeps the gate closed': [(K, '	if err != nil {\n		gate.Open()\n	}\n', '')],
    'the end of the start leaves the gate closed': [(W, '	viewBuilds.Open()\n	logger.Info("daemon: enrichment complete"', '	logger.Info("daemon: enrichment complete"')],
}
if len(sys.argv) == 1:
    print('\n'.join(changes))
    sys.exit()
if sys.argv[1] == 'files':
    print(' '.join(sorted({c[0] for edits in changes.values() for c in edits})))
    sys.exit()
for name, old, new in changes[sys.argv[1]]:
    path = pathlib.Path(name)
    text = path.read_text()
    if text.count(old) != 1:
        sys.exit(f'{sys.argv[1]}: {text.count(old)} places')
    path.write_text(text.replace(old, new))
PYEOF
  files=$($PY "$T/change.py" files); keep() { local f; for f in $files; do mkdir -p "$T/good/$(dirname "$f")"; cp "$f" "$T/good/$f"; done; }
  back() { local f; for f in $files; do cp "$T/good/$f" "$f"; done; }
  keep; $PY "$T/change.py" > "$T/names.txt"; step "$(grep -c . "$T/names.txt") deliberate errors"
  green "the new tests without an error" 20 -count=1 -timeout 15m $X $C -run "$NEW"
  while IFS= read -r name; do
    back; $PY "$T/change.py" "$name" && red "deliberate error: $name" || bad=1
  done < "$T/names.txt"
  back; git diff --stat | tail -1
  step "the same after a failed start on main"
  main=96f40d0dfdebcbf55f1d92342a4e06420215e1b2
  git fetch -q --no-tags origin $main; git worktree add -q --detach "$T/main" $main
  $PY - "$X/checkout_use_start_test.go" "$T/main/internal/indexer/failed_start_wakes_test.go" <<'PYEOF'
import pathlib, sys
text = pathlib.Path(sys.argv[1]).read_text()
start = text.index('func TestADormantCheckoutWakesInAStartThatFailed(')
test = text[start:text.index('\n}\n', start) + 3]
pathlib.Path(sys.argv[2]).write_text('package indexer\n\nimport (\n\t"path/filepath"\n\t"testing"\n\t"time"\n\n\t"github.com/stretchr/testify/require"\n)\n\n' + test)
PYEOF
  cd "$T/main" && green "a failed start on main: a text search, an edit and a refresh wake a worktree, a question does not" 3 -count=3 -timeout 20m $X -run '^TestADormantCheckoutWakesInAStartThatFailed$'
else
  half=$((PART - 2)); step "half $half of the tests"; t=$SECONDS
  TEST_RACE=true go run ./scripts/ci-test --partition "indexer:$half/2" > "$T/out.txt" 2>&1; rc=$?
  if [ $rc = 0 ]; then result "half $half of the package's tests" "PASS, $((SECONDS-t)) s"; else result "half $half of the package's tests" "FAIL, code $rc, $((SECONDS-t)) s"; failures; fi
  tail -5 "$T/out.txt" | cut -c1-300
fi
step "end, code $bad"; exit $bad
