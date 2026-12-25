#!/bin/bash
# Go field uses that name a receiver type which the repository doesn't declare: they must stay open instead of going to another type's
# field or method. Compiles the change, runs its tests with the race detector (5 times), runs them again without the change, runs all
# tests of the resolver, go vet and the linter.
# Rule, written before the run: every "RESULT" line has to say ok. Without the change the tests of the move and of the undeclared type
#   must fail, and the test of the types from other packages must pass, because those links are right today.
# A second question, by a rule fixed before the run: a package and the file that uses it arrive or move one after the other. Where the links
#   after the last save are as in a new index without the change, they have to be so with it.
# For information only, with and without the change: which field do uses get whose type comes through an alias, a loop or a wrong guess?
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
CHANGE=$(git rev-parse HEAD^); BASE=4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1; F=internal/resolver/resolver.go
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
OUT=$RUNNER_TEMP/out; mkdir -p "$OUT"; failed=0
say() { echo "RESULT $*"; }
clock() { printf '%dm%02ds' $((SECONDS / 60)) $((SECONDS % 60)); }
[ "$(git rev-parse HEAD^^)" = $BASE ] || { say "BAD the change is not one commit on $BASE"; exit 1; }
grep -q 'func (r \*Resolver) goImportUnclear' $F || { say "BAD the change is not in there"; exit 1; }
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
passes "the test of the imports" go test "${RACE[@]}" -v -count=1 -run "^TestGoImportUnclear$" ./internal/resolver/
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
cat > internal/indexer/zz_question_order_test.go <<'END_OF_ORDER'
//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

type orderCase struct {
	name  string
	files map[string]string
	saves []map[string]string
}

func orderCases() (out []orderCase) {
	const typ = "package shapes\n\ntype Box struct{ Size int }\n"
	const helper = "package shapes\n\nfunc helper() int { return 1 }\n"
	user := func(path string) string {
		return "package app\n\nimport (\n\t\"example.test/shapes" + path + "\"\n\t\"example.test/shapes/util\"\n)\n\nfunc Run(b *shapes.Box) int { return b.Size }\n\nfunc Other() int { return util.One() }\n"
	}
	type m = map[string]string
	for _, decoy := range []string{"", ", a type of that name elsewhere"} {
		add := func(name string, files m, saves ...m) {
			all := m{
				"go.mod":       "module example.test/shapes\n\ngo 1.24\n",
				"util/util.go": "package util\n\nfunc One() int { return 1 }\n",
			}
			if decoy != "" {
				all["lib/boxes/box.go"] = "package boxes\n\ntype Box struct{ Size int }\n\nfunc Width(b *Box) int { return b.Size }\n"
			}
			maps.Copy(all, files)
			out = append(out, orderCase{name + decoy, all, saves})
		}
		const old, moved, run = "pkg/shapes/box.go", "pkg/forms/box.go", "app/run.go"
		add("user first", nil, m{run: user("/pkg/shapes")}, m{old: typ})
		add("package first", nil, m{old: typ}, m{run: user("/pkg/shapes")})
		add("user and package at once", nil, m{old: typ, run: user("/pkg/shapes")})
		add("user before the type, package there", m{"pkg/shapes/a.go": helper}, m{run: user("/pkg/shapes")}, m{old: typ})
		add("user of the root package first", nil, m{run: user("")}, m{"root.go": typ})
		add("root package first", nil, m{"root.go": typ}, m{run: user("")})
		both := m{old: typ, run: user("/pkg/shapes")}
		add("package moves, new folder first", both, m{moved: typ}, m{old: ""}, m{run: user("/pkg/forms")})
		add("package moves, user first", both, m{run: user("/pkg/forms")}, m{old: "", moved: typ})
		add("package moves, old folder first", both, m{old: ""}, m{moved: typ}, m{run: user("/pkg/forms")})
		add("package moves at once", both, m{old: "", moved: typ, run: user("/pkg/forms")})
		first := m{"pkg/shapes/a.go": typ, "pkg/shapes/b.go": helper, run: user("/pkg/shapes")}
		add("file of the import goes, type comes back", first, m{"pkg/shapes/a.go": ""}, m{"pkg/shapes/c.go": typ})
		add("file of the import goes, users saved, type comes back", first, m{"pkg/shapes/a.go": ""}, m{run: user("/pkg/shapes") + linkNote}, m{"pkg/shapes/c.go": typ})
		add("type moves away from the file of the import", first, m{"pkg/shapes/a.go": helper, "pkg/shapes/b.go": "package shapes\n"}, m{"pkg/shapes/c.go": typ})
	}
	return out
}

func orderSay(t *testing.T, where, name string, step, steps int, want, got []string) {
	if slices.Equal(want, got) {
		t.Logf("ORDER same %s: %s, save %d of %d: ", where, name, step, steps)
		return
	}
	last := "DIFFERENT"
	if step < steps {
		last = "between"
	}
	t.Logf("ORDER %s %s: %s, save %d of %d: new index %q, saves %q", last, where, name, step, steps, want, got)
}

func TestQuestionOrder(t *testing.T) {
	uses := func(edges []string) []string {
		return slices.DeleteFunc(slices.Clone(edges), func(e string) bool {
			return !strings.Contains(e, ".Size @") || !strings.Contains(e, " -reads-> ") && !strings.Contains(e, " -references-> ")
		})
	}
	for _, way := range []string{"batch", "watched"} {
		for n, c := range orderCases() {
			t.Run(fmt.Sprint(way, n), func(t *testing.T) {
				r := newLinkRepo(t, c.files)
				for i, changed := range c.saves {
					if way == "batch" {
						r.save(changed)
					} else {
						for path, content := range changed {
							if r.files[path] = content; content == "" {
								delete(r.files, path)
							}
							r.write(path)
						}
						for _, path := range slices.Sorted(maps.Keys(changed)) {
							if _, err := r.mi.GetIndexer("repo").incrementalPointWatcherPath(r.root, filepath.Join(r.root, path)); err != nil {
								t.Fatal(err)
							}
						}
					}
					orderSay(t, way, c.name, i+1, len(c.saves), uses(newLinkRepo(t, r.files).edges()), uses(r.edges()))
				}
			})
		}
	}
}

func TestQuestionOrderWorktree(t *testing.T) {
	uses := func(r graph.Reader) (out []string) {
		rows := collectKindParityRows(r).edges
		for _, kind := range []graph.EdgeKind{graph.EdgeReads, graph.EdgeReferences} {
			for _, id := range rows[string(kind)] {
				if strings.Contains(id, ".Size|") {
					out = append(out, string(kind)+" "+id)
				}
			}
		}
		return out
	}
	for n, c := range orderCases() {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f, _, l := mcpChainFixture(t, c.files, false)
			for i, changed := range c.saves {
				mcpEdit(t, l, f, func() {
					for path, content := range changed {
						if content == "" {
							if err := os.Remove(filepath.Join(f.worktree, path)); err != nil {
								t.Fatal(err)
							}
						} else {
							builderWriteFile(t, f.worktree, path, content)
						}
					}
				})
				view := chainMaterialize(t, f)
				got := uses(view.Reader)
				view.Close()
				orderSay(t, "worktree", c.name, i+1, len(c.saves), uses(kindParityClean(t, fmt.Sprintf("order-%d", i), f.worktree, builderIndex)), got)
			}
		})
	}
}
END_OF_ORDER
order() { # which version
  go test -v -count=1 -timeout=30m -run '^TestQuestionOrder' ./internal/indexer/ > "$OUT/order-$1.txt" 2>&1
  grep -oE 'ORDER .*' "$OUT/order-$1.txt" | sort > "$OUT/order-$1.lines"
  echo "ORDER $1: $(grep -c '^ORDER same' "$OUT/order-$1.lines") saves as in a new index, $(grep -c '^ORDER DIFFERENT' "$OUT/order-$1.lines") different after the last save, $(grep -c '^ORDER between' "$OUT/order-$1.lines") in between, $(tail -n 1 "$OUT/order-$1.txt")"
  grep -E '^ORDER (DIFFERENT|between)' "$OUT/order-$1.lines" | sed "s/^ORDER/ORDER $1/" | cut -c1-900
  grep -E '^panic|\.go:[0-9]+:[0-9]+:|^ *--- FAIL' "$OUT/order-$1.txt" | head -20
}
last_wrong() { sed -nE 's/^ORDER DIFFERENT (.*, save [0-9]+ of [0-9]+): .*/\1/p' "$OUT/order-$1.lines" | sort; }
question() { echo "INFORMATION $1:"; go test -v -count=1 -timeout=20m -run '^TestQuestion' ./internal/indexer/ > "$OUT/q.txt" 2>&1; grep -E 'ANSWER|^ *--- |^FAIL|^panic|\.go:[0-9]+:[0-9]+:|Error' "$OUT/q.txt" | cut -c1-700 | head -n 40; }
question "with the change"
order with

cp $F "$OUT/resolver.go"; git show $BASE:$F > $F
question "without the change"
order without
n=$(wc -l < "$OUT/order-with.lines")
if [ "$n" -lt 100 ] || [ "$n" != "$(wc -l < "$OUT/order-without.lines")" ]; then say "BAD  the question about the order wasn't answered completely"; failed=1; fi
worse=$(comm -13 <(last_wrong without) <(last_wrong with))
if [ -z "$worse" ]; then say "ok   no order of saves ends wrong only with the change"; else say "BAD  wrong only with the change:"; echo "$worse"; failed=1; fi
go test "${RACE[@]}" -v -count=1 -timeout=20m -run "$MOVE" ./internal/resolver/ ./internal/indexer/ > "$OUT/last.txt" 2>&1; rc=$?
n=$(grep -cE '^--- FAIL: (TestFieldUsesFollow|TestWorktreeFieldUsesFollow|TestFieldReferenceNeeds)' "$OUT/last.txt")
if [ $rc != 0 ] && [ "$n" = 3 ]; then say "ok   without the change all 3 tests fail ($(clock))"; else say "BAD  without the change $n of 3 tests fail, exit code $rc ($(clock))"; failed=1; fi
show 60
passes "without the change, the test of the types from other packages" go test -v -count=1 -timeout=20m -run "$OTHER" ./internal/indexer/

cp "$OUT/resolver.go" $F; rm internal/indexer/zz_question_test.go internal/indexer/zz_question_order_test.go; [ -z "$(git status --porcelain -- internal)" ] || { say "BAD the files are not as in the commit again"; exit 1; }

passes "all tests of the resolver" go test "${RACE[@]}" -v -timeout=30m ./internal/resolver/
passes "go vet" go vet ./internal/resolver/ ./internal/indexer/
url=https://github.com/golangci/golangci-lint/releases/download/v2.14.0 tar=golangci-lint-2.14.0-linux-amd64.tar.gz
(mkdir -p "$OUT/lint" && cd "$OUT/lint" && curl -sSfLO $url/$tar && curl -sSfLO $url/golangci-lint-2.14.0-checksums.txt &&
  grep " $tar\$" golangci-lint-2.14.0-checksums.txt | sha256sum -c - && tar xzf $tar --strip-components=1)
passes "golangci-lint" "$OUT/lint/golangci-lint" run --timeout=20m ./internal/resolver/ ./internal/indexer/
say "VERDICT $([ $failed = 0 ] && echo GREEN || echo RED)"; exit $failed
