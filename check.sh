#!/bin/bash
# The tests of a save that adds a Go field (#2736), on the last commit. It may differ from the one before only in the test file.
# Part 1: twice with the race detector. Part 2: format, vet and linter, and without the change, where two of them have to fail.
# Part 3: the tests of moved types and derived rows beside them, with the race detector.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
base=4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1 first=78cb717f38f9d70a0ae8f1ca2d42b8d4902b8daf
git log -1 --format='tested commit %H %s' HEAD^
[ "$(git rev-parse HEAD~2)" = $first ] && [ "$(git diff --name-only $first HEAD^)" = internal/indexer/member_links_test.go ] || { echo "RESULT BAD not a test-only commit on $first"; exit 1; }
tests='^(TestFieldUsesFindATypeDeclaredInALaterSave|TestAddedField.*|TestWorktreeFieldUses.*)$'
race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
log=$(mktemp); bad=0
run() { # <name> <go test arguments...>
  local name=$1; shift
  if go test -v "$@" ./internal/indexer > "$log" 2>&1 && [ "$(grep -cE -- '^--- PASS: ' "$log")" -gt 0 ]; then
    echo "RESULT ok   $name: $(grep -cE -- '^--- PASS: ' "$log") tests with $(grep -cE -- '^ +--- PASS: ' "$log") cases passed; $(grep -E '^ok ' "$log")"
    [ "$name" = "beside them" ] || grep -E -- '^--- PASS: ' "$log" | sort | uniq -c
  else
    bad=1; echo "RESULT BAD  $name"
    grep -E -- '--- FAIL|^FAIL|^panic|DATA RACE|\.go:[0-9]+:[0-9]+: ' "$log" | sort | uniq -c | head -60
    grep -A40 'Error Trace' "$log" | cut -c1-400 | head -300
  fi
}
case $PART in
1) run "the new tests, twice" "${race[@]}" -count=2 -timeout 40m -run "$tests";;
2)
  unformatted=$(gofmt -l internal/indexer); if [ -z "$unformatted" ]; then echo "RESULT ok   format"; else echo "RESULT BAD  format: $unformatted"; bad=1; fi
  for n in 1 2; do if go vet -tags "gortex_indexer_sharded gortex_indexer_shard$n" ./internal/indexer; then echo "RESULT ok   vet, half $n"; else echo "RESULT BAD  vet, half $n"; bad=1; fi; done
  if go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 2>/dev/null && GOMEMLIMIT=6GiB "$(go env GOPATH)/bin/golangci-lint" run --timeout=15m ./internal/indexer/...; then echo "RESULT ok   linter"; else echo "RESULT BAD  linter"; bad=1; fi
  for f in member_links.go incremental_batch.go capability_prior.go; do git show $base:internal/indexer/$f > internal/indexer/$f; done
  go test -count=1 -timeout 30m -run "$tests" ./internal/indexer > "$log" 2>&1
  echo "without the change, failed:"; grep -oE -- '--- FAIL: [^ ]+' "$log" | sort | cut -c11-
  for t in "TestFieldUsesFindATypeDeclaredInALaterSave/a_field_of_the_package/" "TestFieldUsesFindATypeDeclaredInALaterSave/a_field_of_an_equally_named_type/" "TestFieldUsesFindATypeDeclaredInALaterSave/a_field_of_an_equally_named_type_and_package/" "TestWorktreeFieldUsesFindATypeDeclaredInALaterSave " "TestAddedFieldsShareABudget/a_common_name_after_it "; do
    if grep -qF -- "--- FAIL: $t" "$log"; then echo "RESULT ok   fails without the change: $t"; else echo "RESULT BAD  doesn't notice that the change is gone: $t"; bad=1; fi
  done;;
3) run "beside them" "${race[@]}" -count=1 -timeout 40m -run 'Link|Moved|Restub|Field|Capability';;
esac
exit $bad
