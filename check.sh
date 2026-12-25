#!/bin/bash
# Only the new test of an overtaken find_usages question, with the race detector.
set -uo pipefail
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
echo "commit under test: $(git rev-parse HEAD^), $(git log -1 --format=%s HEAD^)"
X=$(gofmt -l internal/mcp/find_usages_overtaken_test.go); [ -z "$X" ] && echo "format: clean" || { gofmt -d $X; echo "RESULT: FAIL, format"; exit 1; }
go test -trimpath -race -count=3 -v -run 'TestFindUsagesSelectsAgainWhenOvertaken' ./internal/mcp > out.txt 2>&1; rc=$?
grep -E '^(ok|FAIL|---|panic)|--- (FAIL|PASS)|Error:|Error Trace|Messages:|DATA RACE|^internal/.*go:[0-9]+' out.txt | cut -c1-420 | tail -80
grep -E 'place=bind .*wait|calls=1 ' out.txt | cut -c1-420 | head -6
n=$(grep -cE '^    --- PASS: TestFindUsagesSelectsAgainWhenOvertaken' out.txt); m=$(grep -cE '^    --- PASS: .*/bind/raw/wait_deadline' out.txt)
[ $rc = 0 ] && [ "$n" = 30 ] && [ "$m" = 3 ] && echo "RESULT: PASS, $n of 30, the new row $m of 3" || echo "RESULT: FAIL, code $rc, $n of 30, the new row $m of 3"
exit $rc
