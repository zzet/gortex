#!/bin/bash
# A Go package and the file that uses it arrive or move one after the other. Does any order of saves end with other links than a new index?
# app/run.go uses the field Size of the type Box. Expected target after the last save, written down before the start, each once without and
# once with a type Box in lib/boxes, which app/run.go doesn't import:
#   pkg/shapes/box.go: user first | package first | user and package at once | user before the type, package there
#   root.go:           user of the root package first | root package first
#   pkg/forms/box.go:  package moves: new folder first | user first | old folder first | at once
#   pkg/shapes/c.go:   file of the import goes, type comes back | the same with the users saved in between | type moves away from the file of the import
# Each in the main checkout (saves at once, and one by one) and in a linked worktree: 128 saves.
# If a new index itself doesn't give the expected target, the order isn't judged ("notjudged").
# Known for the release candidate without a change, from an earlier run: 0 of the last saves differ from a new index, 2 saves in between do.
# Rule, fixed on 25 December 2026, 06:52 CET, before any data: no last save that differs from a new index only with the change, and no save
#   in between either. "RESULT VERDICT" decides. The change under test is any one commit on the release candidate.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
CHANGE=$(git rev-parse HEAD^); BASE=4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1
OUT=$RUNNER_TEMP/out; mkdir -p "$OUT"; failed=0
say() { echo "RESULT $*"; }
[ "$(git rev-parse HEAD^^)" = $BASE ] || { say "BAD the change is not one commit on $BASE"; exit 1; }
mapfile -t files < <(git diff --name-only --diff-filter=d $BASE "$CHANGE" -- '*.go' ':!*_test.go'); [ ${#files[@]} -gt 0 ] || { say "BAD the change changes nothing"; exit 1; }
echo "change under test: $CHANGE on $BASE: ${files[*]}"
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
	want  string // the file whose Box.Size app/run.go uses after the last save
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
		add := func(name, want string, files m, saves ...m) {
			all := m{
				"go.mod":       "module example.test/shapes\n\ngo 1.24\n",
				"util/util.go": "package util\n\nfunc One() int { return 1 }\n",
			}
			if decoy != "" {
				all["lib/boxes/box.go"] = "package boxes\n\ntype Box struct{ Size int }\n\nfunc Width(b *Box) int { return b.Size }\n"
			}
			maps.Copy(all, files)
			out = append(out, orderCase{name + decoy, want, all, saves})
		}
		const old, moved, run = "pkg/shapes/box.go", "pkg/forms/box.go", "app/run.go"
		add("user first", old, nil, m{run: user("/pkg/shapes")}, m{old: typ})
		add("package first", old, nil, m{old: typ}, m{run: user("/pkg/shapes")})
		add("user and package at once", old, nil, m{old: typ, run: user("/pkg/shapes")})
		add("user before the type, package there", old, m{"pkg/shapes/a.go": helper}, m{run: user("/pkg/shapes")}, m{old: typ})
		add("user of the root package first", "root.go", nil, m{run: user("")}, m{"root.go": typ})
		add("root package first", "root.go", nil, m{"root.go": typ}, m{run: user("")})
		both := m{old: typ, run: user("/pkg/shapes")}
		add("package moves, new folder first", moved, both, m{moved: typ}, m{old: ""}, m{run: user("/pkg/forms")})
		add("package moves, user first", moved, both, m{run: user("/pkg/forms")}, m{old: "", moved: typ})
		add("package moves, old folder first", moved, both, m{old: ""}, m{moved: typ}, m{run: user("/pkg/forms")})
		add("package moves at once", moved, both, m{old: "", moved: typ, run: user("/pkg/forms")})
		first := m{"pkg/shapes/a.go": typ, "pkg/shapes/b.go": helper, run: user("/pkg/shapes")}
		add("file of the import goes, type comes back", "pkg/shapes/c.go", first, m{"pkg/shapes/a.go": ""}, m{"pkg/shapes/c.go": typ})
		add("file of the import goes, users saved, type comes back", "pkg/shapes/c.go", first, m{"pkg/shapes/a.go": ""}, m{run: user("/pkg/shapes") + linkNote}, m{"pkg/shapes/c.go": typ})
		add("type moves away from the file of the import", "pkg/shapes/c.go", first, m{"pkg/shapes/a.go": helper, "pkg/shapes/b.go": "package shapes\n"}, m{"pkg/shapes/c.go": typ})
	}
	return out
}

func orderSay(t *testing.T, where string, c orderCase, step int, want, got []string) {
	name, steps := c.name, len(c.saves)
	if step == steps && !slices.ContainsFunc(want, func(e string) bool {
		return strings.Contains(e, "app/run.go::Run") && (strings.Contains(e, "-> repo/"+c.want+"::Box.Size") || strings.Contains(e, ">repo/"+c.want+"::Box.Size"))
	}) {
		t.Logf("ORDER notjudged %s: %s, save %d of %d: expected %s, new index %q, saves %q", where, name, step, steps, c.want, want, got)
		return
	}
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
					orderSay(t, way, c, i+1, uses(newLinkRepo(t, r.files).edges()), uses(r.edges()))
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
				orderSay(t, "worktree", c, i+1, uses(kindParityClean(t, fmt.Sprintf("order-%d", i), f.worktree, builderIndex)), got)
			}
		})
	}
}
END_OF_ORDER
order() { # which version
  go test -v -count=1 -timeout=30m -run '^TestQuestionOrder' ./internal/indexer/ > "$OUT/order-$1.txt" 2>&1
  grep -oE 'ORDER .*' "$OUT/order-$1.txt" | sort > "$OUT/order-$1.lines"
  echo "ORDER $1: $(grep -c '^ORDER same' "$OUT/order-$1.lines") saves as in a new index, $(grep -c '^ORDER DIFFERENT' "$OUT/order-$1.lines") different after the last save, $(grep -c '^ORDER between' "$OUT/order-$1.lines") in between, $(grep -c '^ORDER notjudged' "$OUT/order-$1.lines") not judged, $(tail -n 1 "$OUT/order-$1.txt")"
  grep -E '^ORDER (DIFFERENT|between|notjudged)' "$OUT/order-$1.lines" | sed "s/^ORDER/ORDER $1/" | cut -c1-900
  grep -E '^panic|\.go:[0-9]+:[0-9]+:|^ *--- FAIL' "$OUT/order-$1.txt" | head -20
}
wrong() { sed -nE 's/^ORDER (DIFFERENT|between) (.*, save [0-9]+ of [0-9]+): .*/\1 \2/p' "$OUT/order-$1.lines" | sort; }
order with
git checkout -q $BASE -- "${files[@]}"
order without
n=$(wc -l < "$OUT/order-with.lines")
if [ "$n" -lt 100 ] || [ "$n" != "$(wc -l < "$OUT/order-without.lines")" ]; then say "BAD  the question about the order wasn't answered completely"; failed=1; fi
worse=$(comm -13 <(wrong without) <(wrong with))
if [ -z "$worse" ]; then say "ok   no save ends with other links than a new index only with the change"; else say "BAD  other links than a new index only with the change:"; echo "$worse"; failed=1; fi
echo "other links than a new index only without the change:"; comm -23 <(wrong without) <(wrong with)
say "VERDICT $([ $failed = 0 ] && echo GREEN || echo RED)"; exit $failed
