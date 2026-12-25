#!/bin/bash
# The tests of a save that adds a declaration whose name the file also calls (#3015).
# Part 1: twice with the race detector, then the tests of saves beside them. Part 2: format, vet and linter, then without the change, to see which cases fail.
# Parts 3 and 4: the whole package with the race detector, in the two halves that CI uses.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
base=b4f7f96e3444a23d35b4d7255b944dfc4207737b
git log -1 --format='tested commit %H %s' HEAD^
[ "$(git rev-parse HEAD~2)" = $base ] || { echo "RESULT BAD not one commit on the release branch"; exit 1; }
tests='^TestAddedDeclarationRebindsGuessedCall$'
race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
log=$(mktemp); bad=0
run() { # <name> <go test arguments...>
  local name=$1; shift
  if go test -v "$@" ./internal/indexer > "$log" 2>&1 && [ "$(grep -cE -- '^--- PASS: ' "$log")" -gt 0 ]; then
    echo "RESULT ok   $name: $(grep -cE -- '^--- PASS: ' "$log") tests with $(grep -cE -- '^ +--- PASS: ' "$log") cases passed; $(grep -E '^ok ' "$log")"
  else
    bad=1; echo "RESULT BAD  $name"
    grep -E -- '--- FAIL|^FAIL|^panic|DATA RACE|\.go:[0-9]+:[0-9]+: ' "$log" | sort | uniq -c | head -60
    grep -A60 'Error Trace' "$log" | cut -c1-600 | head -400
  fi
}
case $PART in
1)
  run "the changed test, twice" "${race[@]}" -count=2 -timeout 40m -run "$tests"
  grep -E -- '^ +--- PASS: ' "$log" | sort | uniq -c
  run "beside it" "${race[@]}" -count=1 -timeout 40m -run 'Reuse|Incremental|Save|Prior|Python|Evidence|Deferred';;
2)
  unformatted=$(gofmt -l internal/indexer); if [ -z "$unformatted" ]; then echo "RESULT ok   format"; else echo "RESULT BAD  format: $unformatted"; bad=1; fi
  for n in 1 2; do if go vet -tags "gortex_indexer_sharded gortex_indexer_shard$n" ./internal/indexer; then echo "RESULT ok   vet, half $n"; else echo "RESULT BAD  vet, half $n"; bad=1; fi; done
  if go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 2>/dev/null && GOMEMLIMIT=6GiB "$(go env GOPATH)/bin/golangci-lint" run --timeout=15m ./internal/indexer/...; then echo "RESULT ok   linter"; else echo "RESULT BAD  linter"; bad=1; fi
  for f in incremental_resolve.go incremental_batch.go indexer.go; do git show $base:internal/indexer/$f > internal/indexer/$f; done
  go test -count=1 -v -timeout 30m -run "$tests" ./internal/indexer > "$log" 2>&1
  echo "without the change:"; grep -E -- '^ +--- (FAIL|PASS): ' "$log" | sort
  grep -A60 'Error Trace' "$log" | cut -c1-600 | head -300
  for e in batch file; do t="TestAddedDeclarationRebindsGuessedCall/python_module_next_to_an_open_call/$e"
    if grep -qF -- "--- FAIL: $t " "$log"; then echo "RESULT ok   fails without the change: $t"; else echo "RESULT BAD  doesn't notice that the change is gone: $t"; bad=1; fi
  done;;
3|4)
  if TEST_RACE=true go run ./scripts/ci-test --partition indexer:$((PART - 2))/2 > "$log" 2>&1; then echo "RESULT ok   package, half $((PART - 2)): $(grep -E '^ok ' "$log" | tr '\n' ';')"
  else bad=1; echo "RESULT BAD  package, half $((PART - 2))"; grep -E -- '--- FAIL|^FAIL|^panic|DATA RACE|\.go:[0-9]+:[0-9]+: ' "$log" | sort | uniq -c | head -60; grep -A40 'Error Trace' "$log" | cut -c1-500 | head -300; fi
  grep -vE -- '^(=== |--- PASS|\s+--- PASS|ok |PASS)' "$log" | tail -15 | cut -c1-300;;
esac
exit $bad
