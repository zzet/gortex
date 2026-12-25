#!/bin/bash
# How often does TestContractAbsentReceiptRepairIsBoundedByTheEnvelope meet a locked database? Part 1: the release candidate. Part 2: with the change.
# It deletes a row through a second connection that doesn't wait for a lock, while the store's background work may be writing. Other work keeps the processors busy.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
if [ "$PART" = 1 ]; then
  git checkout -q 4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1 || { echo "RESULT BAD no candidate"; exit 1; }
fi
echo "tested: $(git log -1 --format='%H %s')"
go test -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false -c -o /tmp/indexer.test ./internal/indexer || { echo "RESULT BAD build"; exit 1; }
cd internal/indexer
for i in $(seq $(nproc)); do (while :; do :; done) & done
locked=0; other=0; passed=0
for i in $(seq 40); do
  /tmp/indexer.test -test.count=5 -test.timeout 10m -test.run '^TestContractAbsentReceiptRepairIsBoundedByTheEnvelope$' -test.v > /tmp/log 2>&1
  passed=$((passed + $(grep -c -- '^--- PASS' /tmp/log))); l=$(grep -c 'database is locked' /tmp/log); f=$(grep -c -- '^--- FAIL' /tmp/log)
  [ "$l" -gt 0 ] && locked=$((locked + f)) || other=$((other + f))
  [ "$f" -gt 0 ] && grep -A6 'Error Trace' /tmp/log | head -8
done
kill $(jobs -p) 2>/dev/null
echo "RESULT part $PART: $passed passed, $locked failed on a locked database, $other failed otherwise"
