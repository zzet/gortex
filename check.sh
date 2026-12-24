#!/bin/bash
# A worktree's finished layers go into use before the next whole build. Tested is the commit below this branch's own one.
# Six parts: 1 vet, format and the new tests, twenty times each; 2 the new tests again with one rule taken out at a time;
# 3 and 4 the two halves of internal/indexer; 5 and 6 the tests of the queue and the coordinator, five times each, and
# three times on the commit before, in turns on the same machine. Part 1 also runs on Windows.
# One RESULT line per step. The time limits below were written before the first run:
#   new tests            longest single run 15 s with the race detector, 20 s on Windows; the three small ones 2 s
#   halves of the package 28 and 34 minutes (an earlier run on the same kind of machine: 21.7 and 27.6)
#   queue, coordinator   together at most 1.15 x the time of the commit before; no single test 1.5 x and 2 s longer
set -uo pipefail
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
bad=0 part=${PART:-1} work=${RUNNER_TEMP:-/tmp}/finished-layer
mkdir -p "$work"
say(){ if [ "$1" = 0 ]; then echo "RESULT ok $2"; else echo "RESULT BAD $2"; bad=1; fi; }
echo "tested $(git rev-parse HEAD^) on $(uname -s), part $part"
pkg=internal/indexer
loop=$pkg/checkout_coordinator.go gate=$pkg/view_build_gate.go kept=$pkg/view_build_finished_layer.go
lane=$pkg/checkout_import_lane.go fold=$pkg/checkout_import.go
order=TestFinishedLayersGoIntoUseBeforeTheNextWholeBuild
fresh=$order/of_a_new_worktree again=$order/after_a_commit
starve=TestFinishedLayersDoNotStarveAWaitingBuild
between=TestAnEditBetweenTheTwoLayersFreesTheLane
edit=$between/an_edit ticket=$between/a_ticket
next=TestAFinishedLayerIsNextAfterAnEdit
import=TestImportPreparationWaitDoesNotHoldTheBuildLane
own="^($order|$starve|$between|$next|$import)\$"

problems(){ grep -E '^[[:space:]]*--- FAIL|panic:|DATA RACE|cannot use|undefined|declared and not used|_test\.go:[0-9]+:|^[^ ]+\.go:[0-9]+:' "$1" | cut -c1-300 | head -"${2:-60}"; }

# cut_out <file> <old> <new>: replaces the one place where <old> stands
cut_out(){
  python3 - "$@" <<'EOF'
import sys
path, old, new = sys.argv[1:]
text = open(path).read()
if text.count(old) != 1:
    sys.exit(f'{path}: {text.count(old)} places instead of one: {old}')
open(path, 'w').write(text.replace(old, new))
EOF
  [ $? = 0 ] || say 1 "a place in $(basename "$1") was not found"
}

# without <what> <the tests that have to fail>: runs the new tests on the changed files and puts the files back
without(){
  local what=$1 want got; shift
  want=$(printf '%s\n' "$@" | sort | paste -sd' ' -)
  git diff --unified=0 -- $pkg | grep -E '^[-+][^-+]'
  go test -run "$own" -v ./$pkg > "$work/counter.log" 2>&1
  got=$(grep -oE '^ *--- FAIL: [^ ]+' "$work/counter.log" | awk '{print $3}' | sort | paste -sd' ' -)
  [ "$got" = "$want" ]; say $? "without $what these tests fail: ${got:-none}"
  if [ "$got" = "$want" ]; then
    grep -E '_test\.go:[0-9]+: [a-z]' "$work/counter.log" | cut -c1-220 | head -4
  else
    echo "expected: $want"; problems "$work/counter.log" 30
  fi
  git checkout -q -- $pkg
}

case $part in
  1)
    go vet ./$pkg > "$work/vet.log" 2>&1; code=$?
    say $code "go vet"; [ $code = 0 ] || { problems "$work/vet.log"; exit 1; }
    race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false) most=15
    if [ "$(uname -s)" = Linux ]; then
      [ -z "$(gofmt -l $pkg | tee /dev/stderr)" ]; say $? "format"
      go list -test ./... > /dev/null; say $? "all packages and tests load"
      go vet ./cmd/gortex > "$work/status.log" 2>&1 && go test -run '^Test(StatusBuildLane|BuildReceiptStatus)' ./cmd/gortex >> "$work/status.log" 2>&1; code=$?
      say $code "the status command"; [ $code = 0 ] || problems "$work/status.log"
    else
      race=() most=20
    fi
    go test ${race[@]+"${race[@]}"} -timeout 40m -run "$own" -count=20 -v ./$pkg > "$work/own.log" 2>&1; code=$?
    for t in $order $starve $between $next $import; do
      limit=2; case $t in "$order"|"$between") limit=$most ;; esac
      passed=$(grep -cE "^--- PASS: $t " "$work/own.log")
      longest=$(grep -E "^--- (PASS|FAIL): $t " "$work/own.log" | sed -E 's/.*\(([0-9.]+)s\)$/\1/' | sort -rn | head -1)
      [ "$passed" = 20 ] && awk -v a="${longest:-999}" -v b=$limit 'BEGIN {exit !(a <= b)}'
      say $? "$t: $passed of 20 passed, longest ${longest:-?} s, limit $limit s"
    done
    [ $code = 0 ]; say $? "the twenty rounds ended without an error"
    [ $code = 0 ] || problems "$work/own.log" ;;
  2)
    go test -run "$own" -v ./$pkg > "$work/counter.log" 2>&1; code=$?
    [ $code = 0 ] && [ "$(grep -cE '^--- PASS' "$work/counter.log")" = 5 ]; code=$?
    say $code "all five pass before anything is taken out"; [ $code = 0 ] || { problems "$work/counter.log"; exit 1; }
    cut_out $loop $'\t\tc.keepLane(ctx)\n\t\tlane.leave()\n' $'\t\tlane.leave()\n'
    without "the turn kept for the layer of a new worktree" $order $fresh
    cut_out $loop $'\t// From here on the checkout has no working-tree layer until the next step.\n\tc.keepLane(ctx)\n' ''
    without "the turn kept after a commit" $order $again
    cut_out $gate $'\tif build != nil && build == g.keptFor {\n\t\treturn\n\t}\n' ''
    without "the rule that a build on its way back is no turn of its own" $starve
    cut_out $lane $'\tl.gate.letLaneGo(attemptFrom(ctx))\n' ''
    without "the end of the kept turn when a large import prepares" $import
    cut_out $fold $'\t\tc.gate.letLaneGo(attemptFrom(ctx))\n\t\tlane.leave()\n' $'\t\tlane.leave()\n'
    without "the end of the kept turn after the last layer" $order $fresh $again
    cut_out $loop $'\t\tdefer c.gate.letLaneGo(attemptFrom(ctx))\n' ''
    without "the end of the kept turn with the cycle" $between $edit $ticket
    cut_out $kept $'\tg.keptFor, g.keptHolder = nil, nil\n\tg.grantNextLocked()\n' $'\tg.keptFor, g.keptHolder = nil, nil\n'
    without "the look at the queue when the kept turn ends" $starve $next
    edits=$'return a != nil && (a.request.Kind == "checkout_mutation" || a.request.Kind == "refresh_ticket" ||\n\t\ta.request.PromotedBy == "refresh_ticket")'
    cut_out $kept "$edits" 'return false'
    without "the exception for edits" $order $fresh $again $between $edit $ticket $next
    cut_out $kept $' ||\n\t\ta.request.PromotedBy == "refresh_ticket")' ')'
    without "the exception for a queued build that a ticket waits for" $between $ticket $next
    cut_out $gate $'\tg.grantNextLocked()\n}\n\n// promoteDemandedLocked also' $'\tg.promoteDemandedLocked()\n}\n\n// promoteDemandedLocked also'
    without "the free lane for such a build at once" $next
    cut_out $kept $'\tif g.keptFor == nil {\n\t\tg.keptFor, g.keptHolder = build, g.holder\n\t}\n' $'\tg.keptFor, g.keptHolder = build, g.holder\n'
    without "the rule that the first finished layer keeps the lane" $next
    cut_out $gate $'\tif !g.active {\n\t\tholder = g.keptHolder\n\t}\n' ''
    without "the name of the cycle that the lane is kept for" $order $fresh $again
    cut_out $kept "$edits" 'return true'
    without "the wait of all other builds" $order $fresh $again $starve $next
    cut_out $gate ' || !g.eligibleLocked(w) {' ' {'
    without "the wait of old cleanup work" $next
    cut_out $gate 'func(w *viewBuildWaiter) bool { return g.familyReadyLocked(w.family) })' 'g.eligibleLocked)'
    without "the end of a wait for the log when somebody asks for another build" $order $fresh $again
    cut_out $loop $'\tdefer finishPlanning()\n\tkey := c.dirtySampleKey(' $'\tdefer func() {\n\t\tif ctx.Err() == nil {\n\t\t\t_, _ = resumeImportBuildLane(ctx, false)\n\t\t}\n\t\tfinishPlanning()\n\t}()\n\tkey := c.dirtySampleKey('
    without "the early end (one more turn at the end, as before)" $order $fresh $again ;;
  3|4)
    limit=$([ $part = 3 ] && echo 1680 || echo 2040) start=$SECONDS
    TEST_RACE=true go run ./scripts/ci-test --partition "indexer:$((part - 2))/2" > "$work/package.log" 2>&1; code=$?
    took=$((SECONDS - start))
    tail -3 "$work/package.log" | cut -c1-300; [ $code = 0 ] || problems "$work/package.log"
    say $code "internal/indexer, half $((part - 2)), with the race detector"
    [ $took -le $limit ]; say $? "its time: $took s, limit $limit s" ;;
  5|6)
    git worktree add -q --detach "$work/before" HEAD^^ || { say 1 "the commit before is there"; exit 1; }
    go test -c -o "$work/new.test" ./$pkg > "$work/build.log" 2>&1 && (cd "$work/before" && go test -c -o "$work/old.test" ./$pkg) >> "$work/build.log" 2>&1; code=$?
    say $code "both versions of the tests build"; [ $code = 0 ] || { problems "$work/build.log"; exit 1; }
    # The names come from the commit before, so both versions run the same tests; the known times deal them out evenly.
    names=$(cd "$work/before/$pkg" && python3 - "$((part - 5))" <<'EOF'
import json, pathlib, re, sys
files = ('view_build_*', 'checkout_coordinator*', 'checkout_import*', 'import_publication_*', 'checkout_selection_priority*', 'drain_lane_yield*',
         'checkout_lane_holder_identity*', 'checkout_mutation_lane*', 'checkout_mutation_queue*', 'checkout_mutation_reverted_queue*', 'checkout_route_prewarm*',
         'checkout_propagation*', 'checkout_refresh_fold_demand*', 'checkout_refresh_tiers*', 'checkout_cycle_admission*', 'checkout_admission_acceptance*',
         'dirty_chain_cycle*', 'dirty_chain_compaction*', 'ref_view_lane_holder*', 'startup_admission*', 'base_copy_commit_layer*')
known = json.loads(pathlib.Path('../citest/durations.json').read_text())['groups']['indexer']['tests']
names = {n for pattern in files for f in pathlib.Path('.').glob(pattern + '_test.go') for n in re.findall(r'^func (Test\w+)\(', f.read_text(), re.M)} - {'TestMain'}
hands = [[0, []], [0, []]]
for n in sorted(names, key=lambda n: (-known.get(n, 2), n)):
    hand = min(hands, key=lambda h: h[0])
    hand[0] += known.get(n, 2)
    hand[1].append(n)
print('|'.join(sorted(hands[int(sys.argv[1])][1])))
EOF
)
    [ "$(tr '|' '\n' <<< "$names" | wc -l)" -ge 60 ]; code=$?
    say $code "$(tr '|' '\n' <<< "$names" | wc -l | tr -d ' ') tests chosen"; [ $code = 0 ] || exit 1
    i=0
    for version in new old new old new old new new; do
      i=$((i + 1)); folder=.; [ $version = old ] && folder=$work/before
      (cd "$folder/$pkg" && "$work/$version.test" -test.run "^($names)\$" -test.v -test.timeout 30m) > "$work/round$i-$version.log" 2>&1
      echo "round $i, $version: exit $?, $SECONDS s since the start"
    done
    python3 - "$work" "$names" <<'EOF'
import collections, pathlib, re, statistics, sys
work, names = pathlib.Path(sys.argv[1]), sys.argv[2].split('|')
times, wrong, skipped = {'new': collections.defaultdict(list), 'old': collections.defaultdict(list)}, collections.Counter(), set()
for log in sorted(work.glob('round*.log')):
    version = log.stem.split('-')[1]
    ended = {}
    for state, name, seconds in re.findall(r'^--- (PASS|FAIL|SKIP): (\S+) \(([\d.]+)s\)', log.read_text(errors='replace'), re.M):
        ended[name] = state
        if state == 'SKIP':
            skipped.add(name)
        if state == 'PASS':
            times[version][name].append(float(seconds))
    for name in names:
        if ended.get(name) not in ('PASS', 'SKIP'):
            wrong[version, name] += 1
            print(f'  {log.stem}: {name} {ended.get(name, "did not end")}')
bad = 0
def say(ok, text):
    global bad
    bad |= not ok
    print('RESULT', 'ok' if ok else 'BAD', text)
new = {n: c for (v, n), c in wrong.items() if v == 'new'}
old = {n: c for (v, n), c in wrong.items() if v == 'old'}
say(not new, f'{len(names)} tests of the queue and the coordinator, five times each: {len(names) - len(new)} always passed ({len(skipped)} of them are skipped here)'
    + (f'; failed: {new}' if new else '') + (f'; on the commit before, three rounds, failed: {old}' if old else ''))
both = [n for n in names if times['new'][n] and times['old'][n]]
middle = {v: {n: statistics.median(times[v][n]) for n in both} for v in times}
total = {v: sum(middle[v].values()) for v in middle}
ratio = total['new'] / max(total['old'], .001)
say(both and ratio <= 1.15, f'their time: {total["new"]:.1f} s, on the commit before {total["old"]:.1f} s, ratio {ratio:.2f}, limit 1.15 ({len(both)} tests, medians)')
slow = [n for n in both if middle['new'][n] > 1.5 * middle['old'][n] and middle['new'][n] > middle['old'][n] + 2]
say(not slow, 'no single test takes 1.5 x and 2 s longer' if not slow else f'much slower: {[(n, middle["new"][n], middle["old"][n]) for n in slow]}')
for n in sorted(both, key=lambda n: middle['old'][n] - middle['new'][n])[:5]:
    print(f'  largest differences: {n} {middle["new"][n]:.2f} s, before {middle["old"][n]:.2f} s')
sys.exit(bad)
EOF
    [ $? = 0 ] || bad=1 ;;
  *) echo "RESULT BAD there is no part $part"; bad=1 ;;
esac
[ $bad = 0 ] && echo "RESULT all good"; exit $bad
