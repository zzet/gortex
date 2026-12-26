#!/bin/bash
# The Java record test with the change (HEAD^), without it (the commit before) and in v0.64.14, then the whole package with the change.
set -uo pipefail
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
P=internal/parser/languages; NEW=$(git rev-parse 'HEAD^'); OLD=$(git rev-parse 'HEAD^^')
show() { grep -E '^ *(ok|FAIL|---|panic)|_test.go:[0-9]+:|\.go:[0-9]+:[0-9]+: ' | cut -c1-240; }
echo "== with $NEW"
go test -count=1 -v -run TestJavaExtractor_RecordComponentKeepsOtherReceivers ./$P/ 2>&1 | show
git show $NEW:$P/java_record_test.go > /tmp/test.go
echo "== without $OLD"
git checkout -q $OLD -- $P/java.go && go test -count=1 -v -run TestJavaExtractor_RecordComponentKeepsOtherReceivers ./$P/ 2>&1 | show
git checkout -q $NEW -- $P/java.go; git status --short | head -3
echo "== vet and the whole package with the change"
go vet ./$P/ && echo "RESULT vet ok"; go test -count=1 ./$P/ 2>&1 | show; echo "RESULT end"
