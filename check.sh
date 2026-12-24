#!/bin/bash
# When a file's contract receipt is accepted, only the keys that differ are written (HEAD~1).
# Part 1: everything compiles, the new tests, they fail without the change, the store's contract tests, linter. Parts 2 and 3: the indexer's contract tests, one half each.
set -uo pipefail
export LC_ALL=C
step() { echo "== $(date '+%T') $*"; }
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"; go version
NEW=$(git rev-parse 'HEAD~1'); FIRST=$(git rev-parse "$NEW^1"); T=$(mktemp -d); bad=0; PART=${PART:-1}
echo "commit under test: $NEW"; git log --format='  %h %s' --no-walk=unsorted "$NEW" "$FIRST"
RACE=(-race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
IX=./internal/indexer; ST=./internal/graph/store_sqlite; F=$ST/contract_boundary_receipt.go
result() { echo "RESULT $1: $2"; [ "$2" = "${2#FAIL}" ] || bad=1; }
around() { grep -E '^ *--- FAIL|^FAIL|panic:' "$1" | head -40; echo "---- the output around the failures"; grep -nE -B25 -A12 '^ *--- FAIL|panic:|\[build failed\]|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:' "$1" | cut -c1-600 | head -300; }
green() { # name, least number of passed tests, arguments
  local n=$1 least=$2 t=$SECONDS; shift 2
  go test -v -count=1 "$@" > $T/out.txt 2>&1; local rc=$? p; p=$(grep -c '^ *--- PASS' $T/out.txt)
  if [ $rc = 0 ] && [ "$p" -ge "$least" ]; then result "$n" "PASS, $p passed, $(grep -c '^ *--- SKIP' $T/out.txt) skipped, $((SECONDS-t)) s"
  else result "$n" "FAIL, code $rc, $p passed, $((SECONDS-t)) s"; around $T/out.txt; fi
}
red() { # name, the tests that must fail (exactly these), a text that must be in the output, arguments
  local n=$1 want=$2 text=$3 got w missing=""; shift 3
  go test -v -count=1 "$@" > $T/out.txt 2>&1; got=$(grep -oE '^ *--- FAIL: [^ ]+' $T/out.txt | sed 's/.*: //' | sort | tr '\n' ' ')
  for w in $want; do case " $got" in *" $w "*) ;; *) missing="$missing $w";; esac; done
  if [ -n "$missing" ]; then result "$n" "FAIL, these passed or did not run:$missing"; tail -60 $T/out.txt | cut -c1-600
  elif [ "$(echo $got | wc -w)" != "$(echo $want | wc -w)" ]; then result "$n" "FAIL, others failed too"
  elif ! grep -qF "$text" $T/out.txt; then result "$n" "FAIL, they fail for another reason"; tail -60 $T/out.txt | cut -c1-600
  else result "$n" "PASS, the tests fail as they should"; fi
  echo "  failed: $got"
  grep -E '^ *(Error|Messages|expected|actual) *:|_test.go:[0-9]+: ' $T/out.txt | cut -c1-260 | sort | uniq -c | head -24
}
back() { git checkout -q HEAD -- .; }
VN=TestContractBoundaryReceiptAcceptanceWritesOnlyChangedKeys; TX=TestContractBoundaryReceiptAcceptanceIsOneTransaction
case $PART in
1)
  step "format, everything compiles"
  out=$(git diff --name-only "$FIRST" "$NEW" -- '*.go' | xargs gofmt -l); [ -z "$out" ] && result format PASS || result format "FAIL, $out"
  go build ./... > $T/vet.txt 2>&1 && result "all of it builds" PASS || { result "all of it builds" FAIL; head -40 $T/vet.txt; }
  go vet $ST > $T/vet.txt 2>&1 && result "vet of the store" PASS || { result "vet of the store" FAIL; head -40 $T/vet.txt; }
  step "the new tests"
  green "the new tests, five times, race" 55 "${RACE[@]}" -count=5 $ST -run "^($VN|$TX)\$"
  git checkout -q "$FIRST" -- $F; git diff --cached --shortstat
  red "with the code before the change" "$VN $VN/only_the_body_changed $VN/one_key_added $VN/one_key_removed $VN/one_key_changed $VN/the_same_text_under_the_other_kind $VN/the_first_keys" "rows touched by acceptance" $ST -run "^($VN|$TX)\$"
  back
  sed -i 's/sameVersion = old\.Version == row\.Version .*/sameVersion = true/' $F; git diff --shortstat
  red "if the version is not looked at" "$VN $VN/the_stored_receipt_has_another_version" "rows touched by acceptance" $ST -run "^($VN|$TX)\$"
  back
  sed -i 's/ && (old\.Previous == nil || old\.Previous\.Version == row\.Version)//' $F; git diff --shortstat
  red "if only the version of the pending receipt is looked at" "$VN $VN/the_stored_receipt_has_another_version" "rows touched by acceptance" $ST -run "^($VN|$TX)\$"
  back
  step "the store"
  green "the store's contract tests, race" 180 -timeout 40m "${RACE[@]}" $ST -run 'Contract|Receipt|Boundary'
  step "linter"
  export GOMEMLIMIT=9GiB; v=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml); n="golangci-lint-$v-linux-amd64"
  if (cd $T && for f in "$n.tar.gz" "golangci-lint-$v-checksums.txt"; do curl -sSfLO --retry 5 "https://github.com/golangci/golangci-lint/releases/download/v$v/$f" || exit 1; done && grep " $n.tar.gz\$" "golangci-lint-$v-checksums.txt" | sha256sum -c - && tar xzf "$n.tar.gz") &&
     "$T/$n/golangci-lint" run --timeout=30m $ST/... > $T/lint.txt 2>&1; then result "linter $v" PASS; else result "linter $v" FAIL; tail -40 $T/lint.txt; fi ;;
2|3)
  h=$((PART-1)); step "the indexer, half $h"
  green "the indexer's contract tests, half $h, race" 200 -timeout 55m -tags "gortex_indexer_sharded gortex_indexer_shard$h" "${RACE[@]}" $IX -run 'Contract|Receipt|Boundary|Parked|Settle' ;;
esac
step "end, code $bad"; exit $bad
