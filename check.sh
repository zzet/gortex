#!/bin/bash
# The test form with two equally named packages has to fail on the version before the last correction (#2736).
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
old=902064f1c170f6ebb7acf94852a1d3a2061f2556
git fetch -q --depth 1 origin check/added-field-2 && [ "$(git show FETCH_HEAD:internal/indexer/member_links.go | grep -c 'offered\[goTypeKey{path.Base(dir), typeName}\]')" = 1 ] || { echo "RESULT BAD the earlier version isn't there"; exit 1; }
echo "earlier version: $old"
git show FETCH_HEAD:internal/indexer/member_links.go > internal/indexer/member_links.go
go test -count=1 -timeout 25m -run '^(TestFieldUsesFindATypeDeclaredInALaterSave|TestWorktreeFieldUsesFindATypeDeclaredInALaterSave)$' ./internal/indexer > log.txt 2>&1
grep -oE -- '--- FAIL: [^ ]+' log.txt | sort | cut -c11-
other=$(grep -oE -- '--- FAIL: [^ ]+/[^ ]+' log.txt | grep -vc 'equally_named_type_and_package')
if grep -q -- '--- FAIL: .*equally_named_type_and_package' log.txt; then echo "RESULT ok   the new form fails on the earlier version; other failed cases: $other"
else echo "RESULT BAD  the new form doesn't notice the fault"; tail -n 30 log.txt | cut -c1-300; exit 1; fi
