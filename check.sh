#!/usr/bin/env bash
# The merge of main 137d7a34c with pull request 2802 and three small changes on top of it: every test part that CI
# runs on Linux, one per job; job 6 also runs vet for Linux and Windows and the linter.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
bad=0
parts=(x indexer:1/2 indexer:2/2 mcp store rest rest-cli-bench)
part=${parts[${PART:-1}]}
if [ "${PART:-1}" = 6 ]; then
	go vet ./... > /tmp/vet.txt 2>&1 && echo 'RESULT ok   vet' || { echo 'RESULT BAD  vet'; head -40 /tmp/vet.txt; bad=1; }
	CGO_ENABLED=0 GOOS=windows go vet ./internal/graph/store_sqlite > /tmp/win.txt 2>&1 && echo 'RESULT ok   vet for Windows' || { echo 'RESULT BAD  vet for Windows'; head -20 /tmp/win.txt; bad=1; }
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 && "$(go env GOPATH)/bin/golangci-lint" run --timeout=30m ./internal/graph/... ./internal/analysis/... > /tmp/lint.txt 2>&1 && echo 'RESULT ok   lint' || { echo 'RESULT BAD  lint'; tail -30 /tmp/lint.txt; bad=1; }
fi
TEST_RACE=true TEST_TARGET=ubuntu-24.04 go run ./scripts/ci-test --partition "$part" 2>&1 | tee /tmp/test.txt | grep -vE '^(=== |--- PASS|    --- PASS|PASS|ok )' | tail -400
[ "${PIPESTATUS[0]}" = 0 ] && echo "RESULT ok   $part" || { echo "RESULT BAD  $part"; grep -hE '^\s*--- FAIL|^panic|^FAIL' /tmp/test.txt | sort | uniq -c | head -60; bad=1; }
exit $bad
