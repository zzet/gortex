#!/bin/bash
# What does a save cost that adds many Go fields, or fields with common names? With the change and without it, two rounds, every result at once.
# Parts 1 to 4: in a linked worktree over the shared index, where every save has new content, because a worktree takes over what it has already built
# for the same content. 1: one new file in a project with about 100,000 symbols. 2: projects whose types share 20 field names. 3 and 4: 100 new files,
# one round each. Parts 5 and 6: from an older version of hugo and of prometheus to a newer one (Go files only), in the main checkout.
# "look-up" is the time inside the new function alone; a save is one or more groups of up to 32 files, and every group has its own limits.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
base=4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1
[ "$(git rev-parse HEAD^^)" = $base ] || { echo "RESULT BAD the change is not one commit on the base"; exit 1; }
code=(internal/indexer/member_links.go internal/indexer/incremental_batch.go internal/indexer/capability_prior.go)
log=$(mktemp); bad=0; new=$(mktemp -d)
for f in "${code[@]}"; do cp $f $new/; done
python3 - $new/member_links.go <<'END' || { echo "RESULT BAD the timer can't be put in"; exit 1; }
import sys
s = open(sys.argv[1]).read()
at = s.index('{\n', s.index('func usesOfAddedFields(')) + 2
s = s[:at] + '\tdefer addedFieldLookup()()\n' + s[at:]
old = '\t\tif err != nil || page.Truncated {\n'
assert s.count(old) == 1
open(sys.argv[1], 'w').write(s.replace(old, '\t\taddedFieldAsked(len(page.Nodes))\n' + old))
END
python3 - internal/indexer/dirty_chain_fold_wiring_shared_test.go <<'END' || { echo "RESULT BAD the time limit can't be raised"; exit 1; }
import sys
s = open(sys.argv[1]).read()
at = s.index('func mcpEdit(')
end = s.index('\n}\n', at)
assert s[at:end].count('30*time.Second') == 1
open(sys.argv[1], 'w').write(s[:at] + s[at:end].replace('30*time.Second', '10*time.Minute') + s[end:])
END
cat > internal/indexer/many_fields_cost_test.go <<'GOFILE'
package indexer

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var lookup struct {
	sync.Mutex
	calls, names, nodes int
	took                time.Duration
}

func addedFieldLookup() func() {
	from := time.Now()
	return func() {
		lookup.Lock()
		defer lookup.Unlock()
		lookup.calls++
		lookup.took += time.Since(from)
	}
}

func addedFieldAsked(nodes int) {
	lookup.Lock()
	defer lookup.Unlock()
	lookup.names++
	lookup.nodes += nodes
}

func round(d time.Duration) time.Duration { return d.Round(100 * time.Microsecond) }

var saves int

// fresh is content that no save had before.
func fresh(content string) string {
	saves++
	return fmt.Sprintf("%s\n// save %d\n", content, saves)
}

// measure runs do n+1 times and leaves out the first; undo is not measured.
func measure(what string, n int, do, undo func()) {
	var all, inside []time.Duration
	calls, names, nodes := 0, 0, 0
	for i := range n + 1 {
		lookup.calls, lookup.names, lookup.nodes, lookup.took = 0, 0, 0, 0
		from := time.Now()
		do()
		if took := time.Since(from); i > 0 {
			all, inside = append(all, took), append(inside, lookup.took)
			calls, names, nodes = lookup.calls, lookup.names, lookup.nodes
		}
		undo()
	}
	slices.Sort(all)
	slices.Sort(inside)
	if calls == 0 && strings.HasPrefix(os.Getenv("VERSION"), "after") {
		fmt.Printf("RESULT BAD %s: nothing was looked up, so this says nothing\n", what)
	}
	fmt.Printf("COST %s, %s: median %v, fastest %v, slowest %v; look-up %v, %d times, %d names, %d nodes\n",
		os.Getenv("VERSION"), what, round(all[len(all)/2]), round(all[0]), round(all[len(all)-1]), round(inside[len(inside)/2]), calls, names, nodes)
}

var fieldNames = func() (names []string) {
	for _, a := range strings.Fields("Max Min Default Last First Total Base Remote Local Current Next Old New Active Pending Failed Open Closed Internal External Parent Child Source Target Input Output Primary Shared Cached Raw") {
		for _, b := range strings.Fields("Size Count Label Dir Timeout Limit Offset Index Token Key Value Status Kind Type Mode Level State Error Owner Group Host Port User Role Region Zone Tag Version Digest Format Start End Interval Retry Delay Weight Rate Buffer Handler Client") {
			names = append(names, a+b)
		}
	}
	return names
}()

// structs are types with fields of realistic names, a tenth of them common ones.
func structs(b *strings.Builder, prefix string, types, fields int, next *int) {
	for i := range types {
		fmt.Fprintf(b, "\ntype %s%d struct {\n", prefix, i)
		seen := map[string]bool{}
		for len(seen) < fields {
			name := fieldNames[*next*7%len(fieldNames)]
			if *next%10 == 0 {
				name = []string{"Name", "ID", "Config", "Path"}[*next/10%4]
			}
			*next++
			if !seen[name] {
				seen[name] = true
				fmt.Fprintf(b, "\t%s string\n", name)
			}
		}
		b.WriteString("}\n")
	}
}

func largeProject() map[string]string {
	files, next := map[string]string{"go.mod": "module example.test/large\n\ngo 1.24\n"}, 0
	for p := range 200 {
		for f := range 5 {
			var b strings.Builder
			fmt.Fprintf(&b, "package p%d\n", p)
			structs(&b, fmt.Sprintf("Item%d_", f), 6, 8, &next)
			body := b.String()
			for i := range 6 {
				typ := fmt.Sprintf("Item%d_%d", f, i)
				first := strings.Fields(body[strings.Index(body, "type "+typ+" struct {\n")+len("type "+typ+" struct {\n"):])[0]
				fmt.Fprintf(&b, "\nfunc Read%d_%d(item *%s, prefix string, limit int) string { return prefix + item.%s }\n", f, i, typ, first)
				fmt.Fprintf(&b, "\nfunc (item *%s) Set%d_%d(value string, count int) { item.%s = value }\n", typ, f, i, first)
			}
			files[fmt.Sprintf("pkg/p%d/file%d.go", p, f)] = b.String()
		}
	}
	return files
}

const commonFields = "Name ID Type Status Path Kind Title Label Owner Token State Value Count Size Mode Level Group Role Host Port"

// sameNames is a project whose types all have the same 20 field names.
func sameNames(types int) map[string]string {
	files := map[string]string{"go.mod": "module example.test/same\n\ngo 1.24\n"}
	for f := range types / 20 {
		var b strings.Builder
		fmt.Fprintf(&b, "package q%d\n", f/5)
		for i := range 20 {
			fmt.Fprintf(&b, "\ntype Row%d_%d struct {\n\t%s string\n}\n", f, i, strings.Join(strings.Fields(commonFields), " string\n\t"))
			fmt.Fprintf(&b, "\nfunc Show%d_%d(row *Row%d_%d) string { return row.Name + row.ID }\n", f, i, f, i)
		}
		files[fmt.Sprintf("pkg/q%d/rows%d.go", f/5, f)] = b.String()
	}
	return files
}

func oneStruct(dir, pkg string) map[string]string {
	return map[string]string{dir + "/added.go": fmt.Sprintf("package %s\n\ntype Added struct {\n\t%s string\n}\n", pkg, strings.Join(strings.Fields(commonFields), " string\n\t"))}
}

func generatedFile() map[string]string {
	var b strings.Builder
	next := 1
	b.WriteString("package p7\n")
	structs(&b, "Generated", 50, 10, &next)
	return map[string]string{"pkg/p7/generated.go": b.String()}
}

func hundredFiles() map[string]string {
	files, next := map[string]string{}, 3
	for i := range 100 {
		var b strings.Builder
		fmt.Fprintf(&b, "package p%d\n", i)
		structs(&b, "Model", 4, 5, &next)
		files[fmt.Sprintf("pkg/p%d/model.go", i)] = b.String()
	}
	return files
}

type manyFieldsCase struct {
	what  string
	files map[string]string
	n     int
}

func manyFieldsCases() []struct {
	project string
	files   map[string]string
	saves   []manyFieldsCase
} {
	return []struct {
		project string
		files   map[string]string
		saves   []manyFieldsCase
	}{
		{"large project", largeProject(), []manyFieldsCase{
			{"a struct of 20 fields", oneStruct("pkg/p7", "p7"), 4},
			{"a file of 500 fields", generatedFile(), 4},
			{"100 files of 20 fields", hundredFiles(), 2},
		}},
		{"20 names on 2,000 nodes each", sameNames(2000), []manyFieldsCase{{"a struct of 20 fields", oneStruct("pkg/q3", "q3"), 8}}},
		{"20 names on 140 nodes each", sameNames(140), []manyFieldsCase{{"a struct of 20 fields", oneStruct("pkg/q1", "q1"), 10}}},
	}
}

func without(files map[string]string) map[string]string {
	gone := maps.Clone(files)
	for name := range gone {
		gone[name] = ""
	}
	return gone
}

func TestManyFieldsCost(t *testing.T) {
	for _, c := range manyFieldsCases() {
		t.Run(c.project, func(t *testing.T) {
			r := newLinkRepo(t, c.files)
			fmt.Printf("PROJECT %s: %d nodes, %d links\n", c.project, r.store.NodeCount(), r.store.EdgeCount())
			for _, s := range c.saves {
				measure(c.project+", "+s.what, s.n, func() { r.save(s.files) }, func() { r.save(without(s.files)) })
			}
		})
	}
}

func TestManyFieldsWorktreeCost(t *testing.T) {
	for _, c := range manyFieldsCases() {
		c.saves = slices.DeleteFunc(c.saves, func(s manyFieldsCase) bool { return !strings.Contains(os.Getenv("CASES"), "["+c.project+", "+s.what+"]") })
		if len(c.saves) == 0 {
			continue
		}
		t.Run(c.project, func(t *testing.T) {
			f, _, l := mcpChainFixture(t, c.files, false)
			for _, s := range c.saves {
				measure("worktree, "+c.project+", "+s.what, s.n, func() {
					mcpEdit(t, l, f, func() {
						for path, content := range s.files {
							builderWriteFile(t, f.worktree, path, fresh(content))
						}
					})
				}, func() {
					mcpEdit(t, l, f, func() {
						for path := range s.files {
							require.NoError(t, os.Remove(filepath.Join(f.worktree, path)))
						}
					})
				})
			}
		})
	}
}

func goFiles(t *testing.T, root string) map[string]string {
	files := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() || !strings.HasSuffix(path, ".go") && d.Name() != "go.mod" {
			return err
		}
		content, err := os.ReadFile(path)
		name, _ := filepath.Rel(root, path)
		if len(content) > 0 {
			files[filepath.ToSlash(name)] = string(content)
		}
		return err
	}))
	return files
}

// switchTo is what changes from one tree to the other; removed files are empty.
func switchTo(from, to map[string]string) map[string]string {
	changed := map[string]string{}
	for name, content := range to {
		if from[name] != content {
			changed[name] = content
		}
	}
	for name := range from {
		if _, there := to[name]; !there {
			changed[name] = ""
		}
	}
	return changed
}

func TestSwitchCost(t *testing.T) {
	for _, project := range strings.Fields(os.Getenv("PROJECTS")) {
		t.Run(project, func(t *testing.T) {
			old, now := goFiles(t, filepath.Join(os.Getenv("TREES"), project, "old")), goFiles(t, filepath.Join(os.Getenv("TREES"), project, "new"))
			there, back := switchTo(old, now), switchTo(now, old)
			r := newLinkRepo(t, old)
			fmt.Printf("PROJECT %s: %d nodes, %d links, %d Go files, %d change\n", project, r.store.NodeCount(), r.store.EdgeCount(), len(old), len(there))
			measure(project+", to the newer version", 2, func() { r.save(there) }, func() { r.save(back) })
		})
	}
}

func TestTypeNameCost(t *testing.T) {
	for _, place := range []string{"worktree, "} {
		for _, params := range []int{1000, 2000, 3000, 10000} {
			files := map[string]string{"go.mod": "module example.test/cost\n\ngo 1.24\n", "hub/client.go": "package hub\n\ntype client struct{ first string }\n", "hub/alone.go": "package hub\n\ntype alone struct{ first string }\n"}
			for f := range params / 100 {
				var b strings.Builder
				fmt.Fprintf(&b, "package p%d\n", f)
				for i := range 100 {
					fmt.Fprintf(&b, "\nfunc F%d(client int) int { return client + %d }\n", i, i)
				}
				files[fmt.Sprintf("p%d/funcs.go", f)] = b.String()
			}
			t.Run(fmt.Sprintf("%s%d", place, params), func(t *testing.T) {
				var save func(path, content string)
				if place == "" {
					r := newLinkRepo(t, files)
					fmt.Printf("PROJECT %d parameters: %d nodes are named client\n", params, len(r.store.FindNodesByName("client")))
					save = func(path, content string) { r.save(map[string]string{path: content}) }
				} else {
					f, _, l := mcpChainFixture(t, files, false)
					save = func(path, content string) { mcpEdit(t, l, f, func() { builderWriteFile(t, f.worktree, path, fresh(content)) }) }
				}
				for _, typ := range []string{"client", "alone"} {
					write := func(field string) { save("hub/"+typ+".go", fmt.Sprintf("package hub\n\ntype %s struct{ first%s string }\n", typ, field)) }
					measure(fmt.Sprintf("%s%d parameters named client, a field for the type %s", place, params, typ), 10, func() { write(", second") }, func() { write("") })
				}
			})
		}
	}
}
GOFILE
unformatted=$(gofmt -l internal/indexer/many_fields_cost_test.go); [ -z "$unformatted" ] || echo "not formatted: $unformatted"
export TREES=$HOME/trees PROJECTS="hugo prometheus"
rounds="1 2" CASES=""
case ${PART:-1} in
1) tests='^TestManyFieldsWorktreeCost$' CASES="[large project, a struct of 20 fields][large project, a file of 500 fields]";;
2) tests='^TestManyFieldsWorktreeCost$' CASES="[20 names on 2,000 nodes each, a struct of 20 fields][20 names on 140 nodes each, a struct of 20 fields]";;
3) tests='^TestManyFieldsWorktreeCost$' CASES="[large project, 100 files of 20 fields]" rounds=1;;
4) tests='^TestManyFieldsWorktreeCost$' CASES="[large project, 100 files of 20 fields]" rounds=2;;
5|6) tests='^TestSwitchCost$'
  if [ $PART = 5 ]; then PROJECTS=hugo from=v0.160.0 to=v0.173.1 repo=gohugoio/hugo; else PROJECTS=prometheus from=v3.10.0 to=v3.17.0 repo=prometheus/prometheus; fi
  mkdir -p $TREES/$PROJECTS
  git clone -q --depth 1 -b $from https://github.com/$repo $TREES/$PROJECTS/old && git clone -q --depth 1 -b $to https://github.com/$repo $TREES/$PROJECTS/new || { echo "RESULT BAD no $PROJECTS"; exit 1; };;
esac
export CASES
for round in $rounds; do
  versions="before after"; [ $round = 2 ] && versions="after before"
  for version in $versions; do
    for f in "${code[@]}"; do if [ $version = before ]; then git show $base:$f > $f; else cp $new/$(basename $f) $f; fi; done
    VERSION="$version, round $round" go test -count=1 -timeout 25m -run "$tests" -v ./internal/indexer 2>&1 | tee "$log" | grep --line-buffered -E '^(COST|PROJECT|RESULT BAD)|_test\.go:[0-9]+: '
    [ "${PIPESTATUS[0]}" = 0 ] || { echo "RESULT BAD cost, $version, round $round"; grep -vE '"level":|^=== ' "$log" | tail -40 | cut -c1-400; bad=1; }
  done
done
[ $bad = 0 ] && echo "RESULT ok   cost measured"
exit $bad
