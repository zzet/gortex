#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=5229fe292a31c25e694decf83f4da476fd2c3b33
pin=01574f59bbb2d13386777b57b93eee0a6e0a3f78
tree=0f222dd25c5e9e820cdb00cd3d1a9b0e29191757
git fetch -q origin +refs/pull/3612/head:refs/remotes/pr/3612
test "$(git rev-parse refs/remotes/pr/3612)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/checkout-proof-sample-3612" "$base"
cd "$RUNNER_TEMP/checkout-proof-sample-3612"
git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git rev-parse HEAD^{tree})" = "$tree"
git diff --check "$base" HEAD
git diff --name-only -z "$base" HEAD -- '*.go' | xargs -0 gofmt -l > "$RUNNER_TEMP/3612-format.txt"
test ! -s "$RUNNER_TEMP/3612-format.txt"
common=(-trimpath -race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false' -count=1)
go test "${common[@]}" ./internal/gitstate
out="$RUNNER_TEMP/3612-proof.log"
go test "${common[@]}" -tags gortex_indexer_sharded,gortex_indexer_shard2 ./internal/indexer -run '^TestPlanning(ReusesTheProofSampleOfAStableEdit|SampleIsRefusedOnceTheCheckoutMayHaveLeftIt|BoundNeedsTheProvenCheckout|OnALentSample.*)$' -v | tee "$out"
test "$(grep -c '^--- PASS: TestPlanning' "$out")" -ge 6
case "$(go env GOOS)" in
  linux)
    go vet ./internal/gitstate ./internal/indexer
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/gitstate ./internal/indexer
    ;;
  windows)
    go test "${common[@]}" -tags gortex_mcp_sharded,gortex_mcp_shard2 ./internal/mcp -run 'TestCheckoutControlDoesNotRelaxExactAutoCWDQueries|TestContractRecoveryStrictBoundUsesUnknownHistoryWithoutFreshSeqClaim' -v | tee "$RUNNER_TEMP/3612-mcp.log"
    test "$(grep -c '^--- PASS: Test' "$RUNNER_TEMP/3612-mcp.log")" -ge 1
    ;;
  *) exit 2 ;;
esac
