#!/bin/bash
# The whole package of the language extractors, and the C++ and version tests of the indexer, on this machine's system.
# Decides: "RESULT PASS|FAIL <package>". Not valid: no line "RESULT part <n> is done".
set -uo pipefail
echo "$(uname -s), $(go version)"; git log -2 --format='%H %s'
race=""; [ "$(uname -s)" = Linux ] && race="-race"
one() { # what, arguments of go test
  local name=$1; shift
  if go test -count=1 -timeout 45m "$@" > out.txt 2>&1; then echo "RESULT PASS $name: $(grep -c '^ok' out.txt) packages"; else grep -E '^(---|\s+---|FAIL|panic|ok)|_test.go:' out.txt | head -80; tail -40 out.txt; echo "RESULT FAIL $name"; bad=1; fi
}
bad=0
one "internal/parser and below $race" $race ./internal/parser/...
one "C++ and version tests of the indexer" -run 'Cpp|CPP|ExtractorVersion|ExtractorSalt' ./internal/indexer
echo "RESULT part $PART is done"
exit $bad
