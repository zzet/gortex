#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
main=d0c3bbd803a23e69b0aceb4c4adc7a9a3d92764e
head=c869c418bbc549945c7988e98a50d586c2f6968a
git fetch -q origin +refs/pull/3591/head:refs/remotes/pr/3591
test "$(git rev-parse refs/remotes/pr/3591)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$main" HEAD)
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
focus='^Test.*(Receiver|MemberCall|PackageFunction|SameLine|Placeholder|IncrementalShape|Rust.*Call|Python.*Call|Go.*Arg|ResolverVersion)'
tags=gortex_indexer_sharded,gortex_indexer_shard1
go test "${race[@]}" -c -tags "$tags" -o "$RUNNER_TEMP/indexer.test" ./internal/indexer
cd internal/indexer
mapfile -t all < <("$RUNNER_TEMP/indexer.test" -test.list "$focus" | grep -E '^Test[A-Za-z0-9_]+$')
test "${#all[@]}" -gt 3
slice=()
for i in "${!all[@]}"; do
  if ((i % 3 + 1 == PART)); then slice+=("${all[i]}"); fi
done
pattern=$(IFS='|'; printf '^(%s)$' "${slice[*]}")
printf 'Verifying %s of %s tests in split %s\n' "${#slice[@]}" "${#all[@]}" "$PART"
"$RUNNER_TEMP/indexer.test" -test.run "$pattern" -test.v -test.timeout=45m
printf 'RESULT exact co-receiver split shard1 %s part %s\n' "$head" "$PART"
