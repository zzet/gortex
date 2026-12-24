#!/bin/bash
# A name search that takes a partial answer selects the index without reading
# undeclared arguments: the argument test, the tests around that search, and
# the PDF tests, on the combined branch.
set -uo pipefail
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
flags=(-race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
bad=0
say(){ if [ "$1" = 0 ]; then echo "RESULT ok   $2"; else echo "RESULT BAD  $2"; bad=1; fi; }
echo "tested $(git rev-parse HEAD^) on $(uname -s), $(nproc) processors"
run(){ # name, count, pattern, package
  local log code n; log=$(mktemp); SECONDS=0
  go test "${flags[@]}" -timeout 30m -count="$2" -v -run "$3" "$4" > "$log" 2>&1; code=$?
  n=$(grep -cE '^--- PASS' "$log"); [ "$n" = 0 ] && code=1
  grep -E '^--- FAIL|^panic:|DATA RACE|^#|undefined' "$log" | head -40
  [ $code = 0 ] || grep -vE '^=== |^[[:space:]]*--- PASS' "$log" | cut -c1-400 | head -150
  say $code "$1: $n passed, exit $code, $SECONDS s"
}
[ -z "$(gofmt -l internal/mcp internal/parser/languages)" ]; say $? formatting
go vet "${flags[@]}" ./internal/mcp ./internal/parser/languages; say $? "go vet"
run "tests of declared arguments" 1 '^TestClosedTools' ./internal/mcp
run "name search and pending views" 2 'NameSearch|SourceName|SourceSearch|PendingSearch|LinkedPending|WithdrawnRoute|SearchRefus|ContractConsumer' ./internal/mcp
run "PDF" 3 'PDF' ./internal/parser/languages
[ $bad = 0 ] && echo "RESULT all good"; exit $bad
