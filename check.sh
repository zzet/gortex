#!/bin/bash
# Go field uses that name a receiver type which the repository doesn't declare: they must stay open instead of going to another type's
# field or method. Compiles the change, runs its tests with the race detector (5 times), runs them again without the change, runs all
# tests of the resolver, go vet and the linter.
# Rule, written before the run: every "RESULT" line has to say ok. Without the change the tests of the move and of the undeclared type
#   must fail, and the test of the types from other packages must pass, because those links are right today.
# For information only: the same tests with the rule one step earlier (before "field of a type of that name in any folder"), and two
#   questions with and without the change: a type with an embedded struct whose users are saved while it is missing, and two repositories.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
CHANGE=$(git rev-parse HEAD^); BASE=4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1; F=internal/resolver/resolver.go
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
OUT=$RUNNER_TEMP/out; mkdir -p "$OUT"; failed=0
say() { echo "RESULT $*"; }
clock() { printf '%dm%02ds' $((SECONDS / 60)) $((SECONDS % 60)); }
[ "$(git rev-parse HEAD^^)" = $BASE ] || { say "BAD the change is not one commit on $BASE"; exit 1; }
grep -q 'func (r \*Resolver) goReceiverInReach' $F || { say "BAD the change is not in there"; exit 1; }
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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

func sizeUses(edges []string) (out []string) {
	for _, e := range edges {
		if strings.Contains(e, "Size @") && (strings.Contains(e, " -reads-> ") || strings.Contains(e, " -references-> ")) {
			out = append(out, e)
		}
	}
	return out
}

func TestQuestionEmbeddedStruct(t *testing.T) {
	const box = "package shapes\n\ntype Box struct{ Base }\n\nfunc NewBox() *Box { return &Box{} }\n"
	files := map[string]string{
		"go.mod": "module example.test/shapes\n\ngo 1.24\n", "base.go": "package shapes\n\ntype Base struct{ Size int }\n",
		"box.go": box, "use.go": "package shapes\n\nfunc Use(b *Box) int { return b.Size }\n",
	}
	for _, users := range []bool{false, true} {
		r := newLinkRepo(t, files)
		r.save(map[string]string{"box.go": linkOther})
		if users {
			r.save(map[string]string{"use.go": files["use.go"] + linkNote})
		}
		r.save(map[string]string{"moved.go": box})
		got, want := sizeUses(r.edges()), sizeUses(newLinkRepo(t, r.files).edges())
		t.Logf("ANSWER embedded struct, user saved in between %t: equal to a new index %t: got %q want %q", users, slices.Equal(got, want), got, want)
	}
}

func TestQuestionTwoRepositories(t *testing.T) {
	lib := newLinkRepo(t, map[string]string{
		"go.mod":        "module example.test/lib\n\ngo 1.24\n",
		"shapes/box.go": "package shapes\n\ntype Box struct{ Size int }\n\ntype Outer struct{ Box }\n\ntype Ring struct{}\n\nfunc (r Ring) Size() int { return 0 }\n",
	})
	for name, more := range map[string]string{"nothing else": "", "a field of that name in the package": "\ntype Crate struct{ Size int }\n"} {
		root := t.TempDir()
		for file, content := range map[string]string{
			"go.mod": "module example.test/app\n\ngo 1.24\n\nrequire example.test/lib v0.0.0\n",
			"run.go": "package app\n\nimport \"example.test/lib/shapes\"\n\nfunc Run(b *shapes.Box) int { return b.Size }\n\nfunc Embedded(o *shapes.Outer) int { return o.Size }\n" + more,
		} {
			require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte(content), 0o644))
		}
		lib.cm.Global().ReplaceRepos([]config.RepoEntry{lib.entry(), {Path: root, Name: "app"}})
		lib.open()
		_, err := lib.mi.IndexAll()
		require.NoError(t, err)
		lib.mi.ResetBatch()
		for _, e := range lib.edges() {
			if strings.HasPrefix(e, "app/") && strings.Contains(e, "Size @") {
				t.Logf("ANSWER two repositories, %s: %s", name, e)
			}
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

# the rule one step earlier
python3 -I - "$OUT/resolver.go" $F <<'END_OF_PATCH' || { say "BAD the second version can't be made"; exit 1; }
import sys
s = open(sys.argv[1]).read()
a, b = s.index("	// The passes below don't look at the receiver type. When a Go file names one\n"), s.index('	// Pass 3: caller is a method on type T, prefer a same-T field.\n')
block, s = s[a:b], s[:a] + s[b:]
at = '		// Pass 2: exact-receiver-type field, any directory.\n'
assert s.count(at) == 1
open(sys.argv[2], 'w').write(s.replace(at, '	}\n' + block + '	if receiverType != "" {\n' + at))
END_OF_PATCH
gofmt -l $F; go vet ./internal/resolver/ || say "BAD the second version doesn't compile"
go test -v -count=1 -timeout=20m -run "${MOVE%)\$}|TestFieldUsesOfTypesFromOtherPackages)\$" ./internal/resolver/ ./internal/indexer/ > "$OUT/last.txt" 2>&1
echo "INFORMATION with the rule one step earlier: $(grep -c '^ *--- FAIL' "$OUT/last.txt") FAIL lines ($(clock))"; show 60
cp "$OUT/resolver.go" $F; rm internal/indexer/zz_question_test.go; [ -z "$(git status --porcelain -- internal)" ] || { say "BAD the files are not as in the commit again"; exit 1; }

passes "all tests of the resolver" go test "${RACE[@]}" -v -timeout=30m ./internal/resolver/
passes "go vet" go vet ./internal/resolver/ ./internal/indexer/
url=https://github.com/golangci/golangci-lint/releases/download/v2.14.0 tar=golangci-lint-2.14.0-linux-amd64.tar.gz
(mkdir -p "$OUT/lint" && cd "$OUT/lint" && curl -sSfLO $url/$tar && curl -sSfLO $url/golangci-lint-2.14.0-checksums.txt &&
  grep " $tar\$" golangci-lint-2.14.0-checksums.txt | sha256sum -c - && tar xzf $tar --strip-components=1)
passes "golangci-lint" "$OUT/lint/golangci-lint" run --timeout=20m ./internal/resolver/ ./internal/indexer/
say "VERDICT $([ $failed = 0 ] && echo GREEN || echo RED)"; exit $failed
