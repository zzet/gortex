#!/bin/bash
# The indexer tests in the two halves that CI uses, with race detection. Parts 1 and 2: the tested commit;
# parts 3 and 4: the same without the pull request about glob imports.
set -uo pipefail
if [ "$PART" -gt 2 ]; then
  own="36e2d1ccd42ce43d3456aa150cd71c8a8f7bc586 88dfacd14"
  git checkout -q 3542d90ad && git -c user.name=check -c user.email=check@example.invalid cherry-pick $own > /dev/null || { echo "RESULT BAD the commits don't fit"; exit 1; }
else
  git checkout -q HEAD^ || { echo "RESULT BAD checkout"; exit 1; }
fi
half=$(( (PART - 1) % 2 + 1 ))
echo "tested $(git log -1 --format='%H %s'), half $half"
TEST_RACE=true go run ./scripts/ci-test --partition "indexer:$half/2" > "$RUNNER_TEMP/out.txt" 2>&1; c=$?
grep -E "^ok|^FAIL|panic:|^ *--- FAIL" "$RUNNER_TEMP/out.txt" | cut -c1-200 | head -40
if [ $c = 0 ]; then echo "RESULT ok indexer $half/2 after ${SECONDS}s"; else echo "RESULT BAD indexer $half/2 after ${SECONDS}s"; grep -E -A14 "^ *--- FAIL" "$RUNNER_TEMP/out.txt" | cut -c1-260 | head -120; tail -30 "$RUNNER_TEMP/out.txt" | cut -c1-260; fi
exit $c
