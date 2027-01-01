#!/bin/bash
# Tests of contributor pull requests at their heads, split over parts.
# Small changed packages run whole with race; indexer and mcp run the Test
# functions each pull request adds or changes, in both halves. Then lint.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
PRS="3647:b87e3fa4790d145c0078a8c2231f2b93c4ecb3ec"
RACE='-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false'
NPARTS=1
export GOMAXPROCS=2 GOMEMLIMIT=6GiB
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 >/dev/null 2>&1 || { echo "lint install failed"; exit 1; }
LINT=$(go env GOPATH)/bin/golangci-lint
ROOT=$PWD; i=0; rc=0
for p in $PRS; do
  i=$((i + 1)); [ $(( (i - 1) % NPARTS + 1 )) = "$PART" ] || continue
  n=${p%%:*}; h=${p#*:}; w=$RUNNER_TEMP/pr$n
  cd "$ROOT"
  git fetch -q origin "+refs/pull/$n/head:refs/remotes/pr/$n" || { echo "## #$n FETCH FAILED"; rc=1; continue; }
  [ "$(git rev-parse refs/remotes/pr/$n)" = "$h" ] || { echo "## #$n HEAD MOVED"; rc=1; continue; }
  git worktree add -q --detach "$w" "$h" || { echo "## #$n CHECKOUT FAILED $h"; rc=1; continue; }
  cd "$w"; echo "## #$n $(git rev-parse HEAD) $(date -u +%H:%M)"
  mb=$(git merge-base HEAD refs/remotes/origin/main)
  pkgs=$(git diff --name-only "$mb" HEAD -- '*.go' | xargs -n1 dirname 2>/dev/null | sort -u | while read -r d; do [ -d "$d" ] && ls "$d"/*.go >/dev/null 2>&1 && echo "./$d/"; done)
  [ -z "$pkgs" ] && { echo "no go packages"; continue; }
  echo "pkgs: $(echo $pkgs | tr '\n' ' ')"
  for d in $pkgs; do
    case $d in
      ./internal/indexer/|./internal/mcp/)
        k=$(basename "$d")
        names=$(git diff --function-context "$mb" HEAD -- "${d}*_test.go" | grep -E '^[ +]func Test[A-Za-z0-9_]+\(' | sed -E 's/^[ +]func (Test[A-Za-z0-9_]+)\(.*/\1/' | sort -u | tr '\n' '|' | sed 's/|$//')
        if [ -z "$names" ]; then echo "[$k] no added/changed tests; compile only"; go vet -tags "gortex_${k}_sharded,gortex_${k}_shard1" "$d" >/dev/null 2>&1 && echo "[$k] vet ok" || { echo "[$k] VET FAIL"; rc=1; }; continue; fi
        echo "[$k] -run ^($names)\$"
        for s in shard1 shard2; do
          out=$(go test -trimpath $RACE -tags "gortex_${k}_sharded,gortex_${k}_$s" "$d" -run "^($names)\$" -count=1 -timeout 45m 2>&1); r=$?
          echo "$out" | grep -E '^(ok|FAIL|--- FAIL|panic)' | sed "s/^/[$s] /"
          [ $r = 0 ] || { rc=1; echo "$out" | grep -nE -A20 '^ *--- FAIL|^panic' | cut -c1-300 | head -80; }
        done;;
      *)
        out=$(go test -trimpath $RACE "$d" -count=1 -timeout 45m 2>&1); r=$?
        echo "$out" | grep -E '^(ok|FAIL|--- FAIL|panic)'
        [ $r = 0 ] || { rc=1; echo "$out" | grep -nE -A20 '^ *--- FAIL|^panic' | cut -c1-300 | head -80; };;
    esac
  done
  lint=$("$LINT" run --concurrency=2 --allow-parallel-runners $pkgs 2>&1) || rc=1
  printf "lint: %s\n" "$lint"
done
echo "RESULT part $PART exit $rc after $((SECONDS / 60)) min"; exit $rc
