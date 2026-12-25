#!/bin/bash
# Go field uses that name a receiver type which the repository doesn't declare: they must stay open instead of going to another type's
# field or method. Compiles the change, runs its tests with the race detector (5 times), runs them again without the change, runs all
# tests of the resolver, go vet and the linter.
# Rule, written before the run: every "RESULT" line has to say ok. Without the change the tests of the move and of the undeclared type
#   must fail, and the test of the types from other packages must pass, because those links are right today.
# For information only, with and without the change: which field do uses get whose type comes through an alias, a loop or a wrong guess?
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
CHANGE=$(git rev-parse HEAD^); BASE=4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1; F=internal/resolver/resolver.go
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
OUT=$RUNNER_TEMP/out; mkdir -p "$OUT"; failed=0
say() { echo "RESULT $*"; }
clock() { printf '%dm%02ds' $((SECONDS / 60)) $((SECONDS % 60)); }
[ "$(git rev-parse HEAD^^)" = $BASE ] || { say "BAD the change is not one commit on $BASE"; exit 1; }
grep -q 'func (r \*Resolver) goConstructorResults' $F || { say "BAD the change is not in there"; exit 1; }
show() {
  echo "--- which"; grep -E '^ *--- (FAIL|PASS|SKIP)' "$OUT/last.txt" | sed -E 's/ \([0-9.]+s\)//' | sort | uniq -c | head -n 120
  echo "--- what"; grep -nE '^FAIL|^panic|^fatal error|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:|_test\.go:[0-9]+:|Error Trace:|Error:|Messages:|expected|actual|^ *[+-] ?\(string\)|^ *[+-] |no edge|no link|want' "$OUT/last.txt" | cut -c1-330 | head -n "${1:-160}"
}
passes() {
  local what=$1; shift
  if "$@" >"$OUT/last.txt" 2>&1; then say "ok   $what ($(clock)): $(grep -c '^ *--- PASS' "$OUT/last.txt") passed, $(tail -n 1 "$OUT/last.txt" | cut -c1-120)"
  else say "BAD  $what ($(clock))"; failed=1; show 260; echo "--- end of the output"; tail -n 40 "$OUT/last.txt" | cut -c1-600; fi
}
MOVE='^(TestFieldUsesFollowATypeToAnotherFile|TestWorktreeFieldUsesFollowATypeToAnotherFile|TestFieldReferenceNeedsItsReceiverTypeDeclared)$'
OTHER='^TestFieldUsesOfTypesFromOtherPackages$'
echo "change under test: $CHANGE on $BASE"
mapfile -t files < <(git diff --name-only --diff-filter=d $BASE "$CHANGE" -- '*.go'); printf 'changed: %s\n' "${files[@]}"
passes "it compiles" go build -trimpath -o "$OUT/gortex" ./cmd/gortex/
unformatted=$(gofmt -s -l "${files[@]}")
if [ -z "$unformatted" ]; then say "ok   gofmt"; else say "BAD  gofmt $unformatted"; gofmt -s -d $unformatted; failed=1; fi
passes "the tests of the move and of the undeclared type, 5 times" go test "${RACE[@]}" -v -count=5 -timeout=20m -run "$MOVE" ./internal/resolver/ ./internal/indexer/
passes "the test of the types from other packages, 5 times" go test "${RACE[@]}" -v -count=5 -timeout=20m -run "$OTHER" ./internal/indexer/

cat > internal/indexer/zz_question_test.go <<'END_OF_QUESTION'
//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"strings"
	"testing"
)

func TestQuestionReceivers(t *testing.T) {
	r := newLinkRepo(t, map[string]string{
		"go.mod":              "module example.test/shapes\n\ngo 1.24\n",
		"pkg/shapes/box.go":   "package shapes\n\ntype Box struct{ Size int }\n",
		"pkg/shapes/shelf.go": "package shapes\n\ntype Shelf struct{ boxes []*Box }\n",
		// the loop variable has the name of a buffer in another function
		"pkg/shapes/loop.go": "package shapes\n\nimport \"bytes\"\n\nfunc Buffer() int {\n\titem := bytes.NewBuffer(nil)\n\treturn item.Len()\n}\n\nfunc (s *Shelf) Loop() int {\n\tfor _, item := range s.boxes {\n\t\treturn item.Size\n\t}\n\treturn 0\n}\n",
		"app/alias.go":       "package app\n\nimport \"example.test/shapes/pkg/shapes\"\n\ntype Case = shapes.Box\n\ntype Own struct{ Size int }\n",
		"app/held.go":        "package app\n\nfunc Held(c *Case) int { return c.Size }\n\nfunc Mine(o *Own) int { return o.Size }\n",
		"bare/alias.go":      "package bare\n\nimport \"example.test/shapes/pkg/shapes\"\n\ntype Case = shapes.Box\n",
		"bare/held.go":       "package bare\n\nfunc Held(c *Case) int { return c.Size }\n",
		"local/local.go":     "package local\n\ntype Own struct{ Size int }\n\nfunc Local() int {\n\ttype row struct{ Size int }\n\tvar x row\n\treturn x.Size\n}\n",
		"param/param.go":     "package param\n\ntype Own struct{ Size int }\n\nfunc Of[T interface{ Own }](x T) int { return x.Size }\n",
	})
	for _, e := range r.edges() {
		if strings.Contains(e, "Size @") && !strings.Contains(e, " -defines-> ") && !strings.Contains(e, "fnvalue") {
			t.Logf("ANSWER %s", e)
		}
	}
}
END_OF_QUESTION
question() { echo "INFORMATION $1:"; go test -v -count=1 -timeout=20m -run '^TestQuestion' ./internal/indexer/ > "$OUT/q.txt" 2>&1; grep -E 'ANSWER|^ *--- |^FAIL|^panic|\.go:[0-9]+:[0-9]+:|Error' "$OUT/q.txt" | cut -c1-700 | head -n 40; }
question "with the change"

cp $F "$OUT/resolver.go"; git show $BASE:$F > $F
question "without the change"
go test "${RACE[@]}" -v -count=1 -timeout=20m -run "$MOVE" ./internal/resolver/ ./internal/indexer/ > "$OUT/last.txt" 2>&1; rc=$?
n=$(grep -cE '^--- FAIL: (TestFieldUsesFollow|TestWorktreeFieldUsesFollow|TestFieldReferenceNeeds)' "$OUT/last.txt")
if [ $rc != 0 ] && [ "$n" = 3 ]; then say "ok   without the change all 3 tests fail ($(clock))"; else say "BAD  without the change $n of 3 tests fail, exit code $rc ($(clock))"; failed=1; fi
show 60
passes "without the change, the test of the types from other packages" go test -v -count=1 -timeout=20m -run "$OTHER" ./internal/indexer/

cp "$OUT/resolver.go" $F; rm internal/indexer/zz_question_test.go; [ -z "$(git status --porcelain -- internal)" ] || { say "BAD the files are not as in the commit again"; exit 1; }

passes "all tests of the resolver" go test "${RACE[@]}" -v -timeout=30m ./internal/resolver/
passes "go vet" go vet ./internal/resolver/ ./internal/indexer/
url=https://github.com/golangci/golangci-lint/releases/download/v2.14.0 tar=golangci-lint-2.14.0-linux-amd64.tar.gz
(mkdir -p "$OUT/lint" && cd "$OUT/lint" && curl -sSfLO $url/$tar && curl -sSfLO $url/golangci-lint-2.14.0-checksums.txt &&
  grep " $tar\$" golangci-lint-2.14.0-checksums.txt | sha256sum -c - && tar xzf $tar --strip-components=1)
passes "golangci-lint" "$OUT/lint/golangci-lint" run --timeout=20m ./internal/resolver/ ./internal/indexer/
say "VERDICT $([ $failed = 0 ] && echo GREEN || echo RED)"; exit $failed
