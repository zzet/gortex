#!/bin/bash
# A method is added to a class that inherited it until now, saved, and removed again. After each save the links are compared with those of a new index.
# Both versions on the same machine: HEAD^ (new) and the commit before it (old). Part 4 also times saves in a large project.
set -uo pipefail
PLAN=("JamesNK/Newtonsoft.Json 52fa3aef1f2cadcd3a3f874251eddc98d3efbbaa 12" "jhy/jsoup d90d57521d931db7bf7ee464a4c0a1a9293db088 24" "google/gson e44a74aa314719656369f5f6773fe0d358f8a8cd 24" "dotnet/winforms 1cd9c111ae51ed2bb51b6b594dc89d928d808495 0")
read -r REPO COMMIT CASES <<<"${PLAN[$((${PART:-1} - 1))]}"
fail() { echo "RESULT BAD $1"; exit 1; }
U=/mnt/up; [ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export TMPDIR=$U/tmp CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"; mkdir -p $TMPDIR
echo "PROCESSOR $(sed -n 's/^model name[^:]*: //p' /proc/cpuinfo | head -1), $(nproc) processors"
cat > $U/added_methods_real_test.go <<'END'
//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

type realCase struct {
	class  *graph.Node // gets the method
	method *graph.Node // that it inherited until now
	calls  int         // calls that reach method through a receiver of this class
	named  int         // methods of the name in the project
}

func realRows(g graph.Reader) map[string]int {
	rows := map[string]int{}
	for _, e := range g.AllEdges() {
		meta := maps.Clone(e.Meta)
		for _, key := range []string{"former_target", "resolve_terminal", "resolve_terminal_reason"} {
			delete(meta, key)
		}
		rows[fmt.Sprintf("%s %s > %s %s:%d %s %.2f %s", e.Kind, e.From, e.To, e.FilePath, e.Line, e.Origin, e.Confidence, kindParityMeta(meta))]++
	}
	return rows
}

func realDiff(label string, got, want map[string]int, name string) {
	kinds, shown := map[string]int{}, 0
	for _, side := range []struct {
		sign string
		a, b map[string]int
	}{{"-", want, got}, {"+", got, want}} {
		for _, row := range slices.Sorted(maps.Keys(side.a)) {
			n := side.a[row] - side.b[row]
			if n <= 0 {
				continue
			}
			kind, _, _ := strings.Cut(row, " ")
			kinds[side.sign+kind] += n
			if name != "" && strings.Contains(row, "."+name+" ") && shown < 12 {
				shown++
				fmt.Println("  ROW", label, side.sign, row)
			}
		}
	}
	fmt.Println("RESULT", label, "differences", len(kinds), kinds)
}

// realLinks are the linked calls, without their details.
func realLinks(g graph.Reader) map[string]int {
	links := map[string]int{}
	for _, e := range g.AllEdges() {
		if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) && e.Origin != "speculative" {
			mark := "guess"
			if e.Origin == graph.OriginASTResolved {
				mark = "proven"
			}
			links[fmt.Sprintf("%s %s > %s :%d", mark, e.From, e.To, e.Line)]++
		}
	}
	return links
}

// realMissing counts the links of a new index that the store lacks, and the other way round.
func realMissing(label string, got, want map[string]int) {
	count := map[string]int{}
	for _, side := range []struct {
		name string
		a, b map[string]int
	}{{"missing", want, got}, {"other", got, want}} {
		for _, row := range slices.Sorted(maps.Keys(side.a)) {
			if n := side.a[row] - side.b[row]; n > 0 {
				mark, _, _ := strings.Cut(row, " ")
				count[side.name+" "+mark] += n
				if mark == "proven" && count[side.name+" proven"] <= 15 {
					fmt.Println("  LINK", label, side.name, row)
				}
			}
		}
	}
	fmt.Println("LINKS", label, "| missing proven", count["missing proven"], "guess", count["missing guess"], "| other proven", count["other proven"], "guess", count["other guess"])
}

func realIndexed(t *testing.T, name, dir string) (*Indexer, graph.Store) {
	store := builderOpenStore(t, name)
	idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
	t.Cleanup(func() { idx.Close() })
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	if _, err := idx.Index(dir); err != nil {
		t.Fatal(err)
	}
	return idx, store
}

func realCases(g graph.Store) []*realCase {
	types, named := map[string][]*graph.Node{}, map[string]int{}
	byID := map[string]*graph.Node{}
	for _, n := range g.AllNodes() {
		byID[n.ID] = n
		switch n.Kind {
		case graph.KindType:
			types[n.Name] = append(types[n.Name], n)
		case graph.KindMethod:
			named[n.Name]++
		}
	}
	found := map[string]*realCase{}
	for _, e := range g.AllEdges() {
		m := byID[e.To]
		receiver, _ := e.Meta["receiver_type"].(string)
		if e.Kind != graph.EdgeCalls || e.Origin != graph.OriginASTResolved || m == nil || m.Kind != graph.KindMethod || len(types[receiver]) != 1 {
			continue
		}
		owner, _ := m.Meta["receiver"].(string)
		class := types[receiver][0]
		if owner == receiver || class.FilePath == e.FilePath || class.FilePath == m.FilePath || class.EndLine <= class.StartLine {
			continue
		}
		key := class.ID + " " + m.Name
		if found[key] == nil {
			found[key] = &realCase{class: class, method: m, named: named[m.Name]}
		}
		found[key].calls++
	}
	var cases []*realCase
	for _, key := range slices.Sorted(maps.Keys(found)) {
		cases = append(cases, found[key])
	}
	return cases
}

// withMethod returns the class's file with the lines of the inherited method before the class's last line
func withMethod(dir string, c *realCase) (path string, before, after []byte) {
	read := func(n *graph.Node) (string, []string, []byte) {
		path := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(n.FilePath, builderRepoPrefix+"/")))
		data, err := os.ReadFile(path)
		if err != nil {
			panic(err)
		}
		return path, strings.SplitAfter(string(data), "\n"), data
	}
	_, lines, _ := read(c.method)
	path, class, before := read(c.class)
	body := strings.Join(lines[c.method.StartLine-1:c.method.EndLine], "")
	last := c.class.EndLine - 1
	if strings.TrimSpace(class[last]) != "}" {
		return "", nil, nil
	}
	return path, before, []byte(strings.Join(class[:last], "") + body + "\n" + strings.Join(class[last:], ""))
}

func TestRealAddedMethods(t *testing.T) {
	dir := os.Getenv("REAL_DIR")
	if dir == "" {
		t.Skip()
	}
	count, _ := strconv.Atoi(os.Getenv("REAL_CASES"))
	begin := time.Now()
	idx, store := realIndexed(t, "saved", dir)
	fmt.Println("RESULT indexed in", time.Since(begin).Round(time.Millisecond))
	start := realRows(store)
	_, again := realIndexed(t, "again", dir)
	realDiff("two new indexes", realRows(again), start, "")
	first := realLinks(store)
	cases := realCases(store)
	calls := 0
	for _, c := range cases {
		calls += c.calls
	}
	fmt.Println("RESULT possible cases", len(cases), "with calls", calls)
	slices.SortStableFunc(cases, func(a, b *realCase) int { return b.calls - a.calls })
	rest := slices.Clone(cases[min(count/2, len(cases)):])
	rand.New(rand.NewSource(20261226)).Shuffle(len(rest), func(i, j int) { rest[i], rest[j] = rest[j], rest[i] })
	cases = append(cases[:min(count/2, len(cases))], rest...)
	done := 0
	for _, c := range cases {
		if done == count {
			break
		}
		path, before, after := withMethod(dir, c)
		if path == "" {
			continue
		}
		done++
		label := fmt.Sprintf("%d %s gets %s of %s", done, c.class.Name, c.method.Name, c.method.Meta["receiver"])
		save := func(data []byte) time.Duration {
			bumpMtime(t, path, string(data))
			begin := time.Now()
			if _, err := idx.IncrementalReindexPaths(dir, []string{path}); err != nil {
				t.Fatal(err)
			}
			return time.Since(begin)
		}
		took := save(after)
		_, fresh := realIndexed(t, fmt.Sprintf("fresh-%d", done), dir)
		want := realRows(fresh)
		moved := 0
		for row, n := range want {
			if strings.HasPrefix(row, "calls ") && start[row] < n {
				moved += n - start[row]
			}
		}
		fmt.Println("CASE", label, "| calls", c.calls, "| methods of the name", c.named, "| calls that a new index changes", moved, "| save", took.Round(time.Millisecond))
		realDiff(label+": added", realRows(store), want, "")
		realMissing(label+": added", realLinks(store), realLinks(fresh))
		took = save(before)
		realDiff(label+": removed", realRows(store), start, "")
		realMissing(label+": removed", realLinks(store), first)
	}
}

// Times of saves only. REAL_ROUNDS times each method is added and removed.
func TestRealAddedMethodTimes(t *testing.T) {
	dir := os.Getenv("REAL_TIMES_DIR")
	if dir == "" {
		t.Skip()
	}
	rounds, _ := strconv.Atoi(os.Getenv("REAL_ROUNDS"))
	idx, store := realIndexed(t, "times", dir)
	cases := realCases(store)
	slices.SortStableFunc(cases, func(a, b *realCase) int { return b.named - a.named })
	var chosen []*realCase
	names := map[string]bool{}
	pick := func(from []*realCase, n int) {
		for _, c := range from {
			if path, _, _ := withMethod(dir, c); n > 0 && path != "" && !names[c.method.Name] {
				names[c.method.Name] = true
				chosen = append(chosen, c)
				n--
			}
		}
	}
	pick(cases, 4)
	slices.SortStableFunc(cases, func(a, b *realCase) int { return b.calls - a.calls })
	pick(cases, 2)
	for i, c := range chosen {
		fmt.Printf("CASE %d %s.%s | calls %d | methods of the name %d\n", i, c.class.Name, c.method.Name, c.calls, c.named)
	}
	// 200 files with classes that inherit go away in one step and come back in the next
	var files []string
	texts := map[string][]byte{}
	for _, c := range cases {
		if path, before, _ := withMethod(dir, c); path != "" && texts[path] == nil && len(files) < 200 {
			files, texts[path] = append(files, path), before
		}
	}
	fmt.Println("CASE", len(chosen), "files", len(files))
	for round := range min(rounds, 4) {
		for step := 2; step < 4; step++ {
			for _, path := range files {
				if step == 2 {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else {
					bumpMtime(t, path, string(texts[path]))
				}
			}
			begin := time.Now()
			if _, err := idx.IncrementalReindexPaths(dir, files); err != nil {
				t.Fatal(err)
			}
			fmt.Printf("TIME %s round %d case %d step %d ms %.2f\n", os.Getenv("REAL_LABEL"), round, len(chosen), step, float64(time.Since(begin).Microseconds())/1000)
		}
	}
	for round := range rounds {
		for i, c := range chosen {
			path, before, after := withMethod(dir, c)
			for step, data := range [][]byte{after, before} {
				bumpMtime(t, path, string(data))
				begin := time.Now()
				if _, err := idx.IncrementalReindexPaths(dir, []string{path}); err != nil {
					t.Fatal(err)
				}
				fmt.Printf("TIME %s round %d case %d step %d ms %.2f\n", os.Getenv("REAL_LABEL"), round, i, step, float64(time.Since(begin).Microseconds())/1000)
			}
		}
	}
}
END
NEW=$(git rev-parse 'HEAD^'); OLD=$(git rev-parse 'HEAD^^')
for x in new=$NEW old=$OLD; do
  v=${x%%=*}; c=${x#*=}; echo "== build $v $(git log -1 --format='%H %s' $c)"
  git worktree add -q --detach $U/$v $c && cp $U/added_methods_real_test.go $U/$v/internal/indexer/ && (cd $U/$v && go test -trimpath -c -o $U/$v.test ./internal/indexer/) || fail "the build of $v failed"
done
git init -q -b main $U/src && git -C $U/src fetch -q --depth 1 https://github.com/$REPO $COMMIT && git -C $U/src checkout -q FETCH_HEAD || fail "no clone"
echo "PROJECT $REPO $(git -C $U/src ls-files | wc -l) files"
run() { local v=$1; shift; (cd $U/$v/internal/indexer && env "$@" $U/$v.test -test.timeout 100m -test.count=1 -test.run "$RUN" 2>&1 | grep -E '^(RESULT|CASE|LINKS|  LINK|  ROW|TIME|---|panic|FAIL|ok|PASS)|real_test.go'); git -C $U/src status --short | head -3; }
if [ "$CASES" -gt 0 ]; then
  RUN=TestRealAddedMethods
  for v in new old; do echo "=== $v"; run $v REAL_DIR=$U/src REAL_CASES=$CASES | cut -c1-420; git -C $U/src checkout -q -f; done
else
  RUN=TestRealAddedMethodTimes
  for v in old new new old; do echo "=== $v"; run $v REAL_TIMES_DIR=$U/src REAL_ROUNDS=8 REAL_LABEL=$v; git -C $U/src checkout -q -f; done | tee $U/times.txt
  python3 -I - $U/times.txt <<'PY'
import collections, statistics, sys
T = collections.defaultdict(list)
for line in open(sys.argv[1]):
    p = line.split()
    if p and p[0] == 'TIME' and int(p[3]) > 0:
        T[int(p[5]), int(p[7]), p[1]].append(float(p[9]))
for case, step in sorted({k[:2] for k in T}):
    old, new = T[case, step, 'old'], T[case, step, 'new']
    if old and new:
        a, b = statistics.median(old), statistics.median(new)
        print(f"RESULT times case {case} {('add', 'remove', 'files away', 'files back')[step]}: old {a:.1f} ms, new {b:.1f} ms, ratio {b / a:.3f}, saves {len(old)} and {len(new)}")
PY
fi
echo "RESULT end of part ${PART:-1}"
