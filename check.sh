#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
main=9b34505bd31df60cee09075f279316e9e8cafcda
export PART=3
case "$PART" in
  1|2) pr=3650; head=1a6f1a2d3a5d42b278b10cac62386c55d83cf8b1
       focus='^Test.*(Rust.*(Module|Cargo|Macro|Restore|Qualified|Scope|Glob|Dependency|Reexport)|ResolverVersionIsPinned)'
       pkgs=(./internal/resolver ./internal/parser/languages); lintpkgs=(./internal/resolver/... ./internal/indexer/...);;
  3) pr=3739; head=2cf6fd48d83b068aab9db4ad8a241f289a623a87
       focus='^Test.*(Rust|RsExtractor)'
       pkgs=(./internal/resolver ./internal/parser/languages); lintpkgs=(./internal/resolver/... ./internal/parser/languages);;
  4|5) pr=3740; head=d981b159bf7cada650ef7313cb7afbd014232b60
       focus='^Test.*(UnexportedGoMethod|Go.*(Implement|Override|Hierarchy|Interface)|ResolverVersionIsPinned|StaleLangsDetection)'
       pkgs=(./internal/resolver); lintpkgs=(./internal/resolver/... ./internal/indexer/...);;
  *) exit 2;;
esac
test "$pr" = 3739
git fetch -q origin "+refs/pull/$pr/head:refs/remotes/pinned/$pr"
test "$(git rev-parse "refs/remotes/pinned/$pr")" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$main" "$head")
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  2|5)
    for shard in 1 2; do
      go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run "$focus" -count=1 -timeout 50m
    done
    ;;
  *)
    go test "${race[@]}" "${pkgs[@]}" -run "$focus" -count=1 -timeout 50m
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners "${lintpkgs[@]}"
    ;;
esac
printf 'RESULT exact contributor #%s %s phase %s\n' "$pr" "$head" "$PART"
