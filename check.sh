#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
base=5b376c70d453dcd8b198a668fe7b78f033732e32
share=f231f8d2ce13eb8cff52d073f3c302fd51a49714
release=618929fb7f33b1ddd976281ada2fe757ac535b0e
schema_tree=e407ecee378a85d67b6894921a3d5ddd44c91ca3
git fetch -q origin +refs/pull/2645/head:refs/remotes/pr/2645 +refs/pull/2656/head:refs/remotes/pr/2656
test "$(git rev-parse refs/remotes/pr/2645)" = "$share"
test "$(git rev-parse refs/remotes/pr/2656)" = "$release"

compose_schema() {
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-edit "$share"
  local result=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge --no-ff --no-commit "$release" || result=$?
  test "$result" = 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/ref_view_retention.go
  python3 - <<'PY'
from pathlib import Path
p = Path('internal/indexer/ref_view_retention.go')
s = p.read_text()
chosen = '''\t// RetainInactive protects each selector after its last selection.
\t// Any protected selector keeps the shared generation.
'''
other = '''\t// RetainInactive is how long to keep an inactive selector and its
\t// generation, including selectors that never resolved.
'''
conflict = '<<<<<<< HEAD\n' + chosen + '=======\n' + other + '>>>>>>> 618929fb7f33b1ddd976281ada2fe757ac535b0e\n'
assert s.count(conflict) == 1
p.write_text(s.replace(conflict, chosen))
PY
  git add internal/indexer/ref_view_retention.go
  git diff --cached --check
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Merge dedicated storage retirement with shared ref retention'
  test "$(git rev-parse HEAD^{tree})" = "$schema_tree"
  git merge-base --is-ancestor "$share" HEAD
  git merge-base --is-ancestor "$release" HEAD
}

work="$RUNNER_TEMP/schema55-proof"
case "$PART" in
  1) git worktree add -q --detach "$work" "$share";;
  2) git worktree add -q --detach "$work" "$release";;
  3|4|5) git worktree add -q --detach "$work" "$base";;
  *) exit 2;;
esac
cd "$work"
if [ "$PART" -ge 3 ]; then compose_schema; fi
commits=$(git merge-base HEAD "$base")
git diff --check "$commits" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$commits" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-race -trimpath -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
packages=(./internal/graph/store_sqlite/... ./internal/graphview/... ./internal/indexer/... ./internal/mcp/...)
select_test='Test.*(DedicatedRelease|DedicatedBaseRelease|DedicatedChainRetirement|RefView|RefPayload|Schema|Upgrade|Migration|PayloadBuildFlight|StoredCopies|BareOwnerTransfer|InitialBasePublisher|WalkSource)'
if [ "$PART" -le 3 ]; then
  go test "${race[@]}" -count=1 -timeout 50m ./internal/graphview/...
  go test "${race[@]}" -count=1 -timeout 50m -v -run "$select_test" ./internal/graph/store_sqlite
fi
if [ "$PART" -ne 3 ]; then
  if [ "$PART" -le 2 ]; then shards=(1 2); else shards=("$((PART-3))"); fi
  for shard in "${shards[@]}"; do
    go test "${race[@]}" -count=1 -timeout 50m -v -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" -run "$select_test" ./internal/indexer
    go test "${race[@]}" -count=1 -timeout 50m -v -tags "gortex_mcp_sharded,gortex_mcp_shard$shard" -run "$select_test" ./internal/mcp
  done
fi
if [ "$PART" -le 3 ]; then
  go vet "${packages[@]}"
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
  lint="$(go env GOPATH)/bin/golangci-lint"
  "$lint" version | grep -E 'version 2\.14\.0( |$)'
  "$lint" run --allow-parallel-runners "${packages[@]}"
fi
printf 'RESULT schema 55 qualified technical part %s tree %s\n' "$PART" "$(git rev-parse HEAD^{tree})"
