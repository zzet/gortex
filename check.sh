#!/usr/bin/env bash
# gofmt, vet of all packages (also with the shard tags) and the pinned linter, as in the lint job of a pull request.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
export GOMEMLIMIT=6GiB CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
bad=0
say() { if [ "$2" = 0 ]; then echo "RESULT ok   $1"; else echo "RESULT BAD  $1: exit $2"; bad=1; fi; }
files=$(gofmt -l cmd internal scripts); echo "gofmt: '$files'"; [ -z "$files" ]; say gofmt $?
go vet ./... 2>&1 | tail -n 20; say "vet" "${PIPESTATUS[0]}"
for n in 1 2; do
	go vet -tags "gortex_indexer_sharded gortex_indexer_shard$n gortex_mcp_sharded gortex_mcp_shard$n" ./internal/indexer/ ./internal/mcp/ 2>&1 | tail -n 20
	say "vet, half $n" "${PIPESTATUS[0]}"
done
go run ./scripts/ci-test --check-workflow .github/workflows/ci.yml 2>&1 | tail -n 5; say "test layout" "${PIPESTATUS[0]}"
go run ./scripts/ci-darwin-types 2>&1 | tail -n 5; say "types on macOS" "${PIPESTATUS[0]}"
swap=/mnt/linter.swap; sudo fallocate -l 8G $swap && sudo chmod 600 $swap && sudo mkswap $swap >/dev/null && sudo swapon $swap; free -m | tail -n 2
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 2>&1 | tail -n 3
lint=$(go env GOPATH)/bin/golangci-lint; "$lint" version
GOGC=50 "$lint" run --timeout=30m 2>&1 | tail -n 60; say "lint" "${PIPESTATUS[0]}"
go mod tidy; git diff --quiet -- go.mod go.sum; say "go.mod is tidy" $?
exit $bad
