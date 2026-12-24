#!/bin/bash
# A worktree that is asked about after a restart gets looked at again, and a queued build that somebody asks for goes
# ahead of one that computes. Six parts: 1 the tests, 2 the tests again with one rule taken out at a time, 3 to 6 whole
# packages. Part 1 also runs on Windows.
set -uo pipefail
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
bad=0
say(){ if [ "$1" = 0 ]; then echo "RESULT ok $2"; else echo "RESULT BAD $2"; bad=1; fi; }
echo "tested $(git rev-parse HEAD^) on $(uname -s), part ${PART:-1}"
life=internal/indexer/checkout_lifecycle.go loop=internal/indexer/checkout_coordinator.go text=internal/indexer/checkout_text_search.go
starts=TestAUseStartsADormantRoutedCheckout
retries=TestAUseRetriesAFailedStartAfterAPause
stopped=TestAUseDoesNotStartAStoppedCheckout
waits=TestSearchWaitEndsAtOnceWhenTheStartLeavesNoCoordinator
once=TestCheckoutSelectionInterruptsAComputingBuildOnce
full=TestBackgroundCommitBuildWaitsForTheLog
asked=$full/and_gives_the_lane_to_a_queued_build_that_is_asked_for
own="^($starts|$retries|$stopped|$waits|$once|$full)\$"
symbol=TestASymbolQuestionStartsADormantRoutedCheckout

problems(){ grep -E '^[[:space:]]*--- FAIL|panic:|DATA RACE|Error:|Messages:|cannot use|undefined|declared and not used|_test\.go:[0-9]+:|^[^ ]+\.go:[0-9]+:' "$1" | cut -c1-300 | head -"${2:-60}"; }

# ten <what> <package> <tests> <how many tests>: every test ten times
ten(){
  go test -run "$3" -count=10 -v "$2" > ten.log 2>&1; local code=$? n; n=$(grep -cE '^--- PASS' ten.log)
  [ $code = 0 ] && [ "$n" = $(($4 * 10)) ]; say $? "$1, 10 times each: $n of $(($4 * 10)) passed"
  [ $code = 0 ] || problems ten.log
  grep -E '^--- (PASS|FAIL)' ten.log | sed -E 's/^--- ([A-Z]+): ([^ ]+) \(([0-9.]+)s\)/\3 \1 \2/' | sort -rn | awk '!seen[$3]++ {print "longest " $1 " s " $3}'
}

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
  say $? "taken out of $(basename "$1")"
}

# without <what> <package> <tests> <the tests that have to fail>
without(){
  local what=$1 package=$2 run=$3 want got; shift 3
  want=$(printf '%s\n' "$@" | sort | paste -sd' ' -)
  git diff --unified=0 -- internal | grep -E '^[-+][^-+]'
  go test -run "$run" -v "$package" > counter.log 2>&1
  got=$(grep -oE '^ *--- FAIL: [^ ]+' counter.log | awk '{print $3}' | sort | paste -sd' ' -)
  [ "$got" = "$want" ]; say $? "without $what these tests fail: ${got:-none}"
  if [ "$got" = "$want" ]; then grep -E 'Error:|Messages:|_test\.go:[0-9]+: [a-z]' counter.log | cut -c1-200 | head -4; else echo "expected: $want"; problems counter.log 30; fi
}
restore(){ git checkout -q -- internal; }

case ${PART:-1} in
  1)
    go vet ./internal/indexer ./internal/mcp; say $? "go vet"
    ten "six tests of the indexer" ./internal/indexer "$own" 6
    ten "the question through the tools" ./internal/mcp "^$symbol\$" 1
    if [ "$(uname -s)" = Linux ]; then
      [ -z "$(gofmt -l internal/indexer internal/mcp | tee /dev/stderr)" ]; say $? formatting
      go list -test ./... > /dev/null; say $? "all packages and tests load"
    fi ;;
  2)
    cut_out $life 'start := coordinator == nil && !parked && l.startDueLocked(checkoutID, now)' 'start := false'
    without "the start by a question" ./internal/indexer "$own" $starts $retries
    without "the start by a question (through the tools)" ./internal/mcp "^$symbol\$" $symbol
    restore
    cut_out $life $'case start:\n\t\tl.startCheckoutInBackground(checkoutID)' $'case start:\n\t\tl.ActivateCheckout(checkoutID, "used")'
    without "the patience for other builds" ./internal/indexer "$own" $starts
    restore
    cut_out $life 'now.Sub(last) < coordinatorStartRetry' 'now.Sub(last) < 0'
    without "the pause after a failed start" ./internal/indexer "$own" $retries
    restore
    cut_out $life $'if checkout.State != store_sqlite.CheckoutStateReady ||\n\t\tcheckout.EffectiveMode' 'if checkout.EffectiveMode'
    without "the look at the state" ./internal/indexer "$own" $stopped
    restore
    cut_out $life $'if checkout.State != store_sqlite.CheckoutStateReady ||\n\t\tcheckout.EffectiveMode != store_sqlite.CheckoutModeAutomatic {' 'if checkout.State != store_sqlite.CheckoutStateReady {'
    without "the look at the mode" ./internal/indexer "$own" $stopped
    restore
    cut_out $life 'if l.activationStopLocked(checkoutID) != "" {' 'if false {'
    cut_out $life 'if stop := l.activationStopLocked(checkout.CheckoutID); stop != "" {' 'if stop := ""; stop != "" {'
    without "the fence of a move" ./internal/indexer "$own" $stopped
    restore
    cut_out $text $'\t\t\treturn nil, l.searchStartFailure(checkoutID)\n' $'\t\t\tif kicked {\n\t\t\t\treturn nil, l.searchStartFailure(checkoutID)\n\t\t\t}\n\t\t\treturn nil, searchUnservedDeadline\n'
    without "the reason of a start that somebody else began" ./internal/indexer "$own" $waits
    restore
    cut_out $loop $'\tc.gate.promoteDemanded()\n' ''
    without "the look at the queue when somebody asks" ./internal/indexer "$own" $starts $once $full $asked
    restore ;;
  3|4)
    TEST_RACE=true go run ./scripts/ci-test --partition "indexer:$((PART - 2))/2" > package.log 2>&1; code=$?
    tail -3 package.log | cut -c1-300; [ $code = 0 ] || problems package.log
    say $code "internal/indexer, half $((PART - 2)), with the race detector" ;;
  5)
    TEST_RACE=true go run ./scripts/ci-test --partition mcp > package.log 2>&1; code=$?
    tail -3 package.log | cut -c1-300; [ $code = 0 ] || problems package.log
    say $code "internal/mcp with the race detector" ;;
  6)
    go test -race -timeout 60m -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false ./cmd/gortex > package.log 2>&1; code=$?
    tail -3 package.log | cut -c1-300; [ $code = 0 ] || problems package.log
    say $code "cmd/gortex with the race detector" ;;
esac
[ $bad = 0 ] && echo "RESULT all good"; exit $bad
