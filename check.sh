#!/bin/bash
# A method is added to a class that inherited it until now, saved, and removed again: the time of these saves in a large project.
# Both versions run on the same machine, HEAD^ (new) and the commit before it (old), and take turns after every method.
set -uo pipefail
PLAN=("dotnet/winforms 1cd9c111ae51ed2bb51b6b594dc89d928d808495 0" "dotnet/winforms 1cd9c111ae51ed2bb51b6b594dc89d928d808495 0")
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
	"runtime/debug"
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
	chosen = slices.DeleteFunc(chosen, func(c *realCase) bool { return c.method.Name == "Dispose" || c.method.Name == "TryGetData" })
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
	debug.FreeOSMemory() // the other version's index needs room
	fmt.Println("CASE", len(chosen), "files", len(files))
	for round := range 0 {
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
	// A save counts only if the store shows the method that it added, or no longer shows it.
	declared := func(c *realCase) (count int) {
		for _, n := range store.GetFileNodes(c.class.FilePath) {
			if n.Kind == graph.KindMethod && n.Name == c.method.Name {
				count++
			}
		}
		return count
	}
	label, other, turn := os.Getenv("REAL_LABEL"), os.Getenv("REAL_OTHER"), os.Getenv("REAL_TURN")
	for round := range rounds {
		for i, c := range chosen {
			path, before, after := withMethod(dir, c)
			for {
				if whose, _ := os.ReadFile(turn); string(whose) == label {
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
			earlier := declared(c)
			for step, data := range [][]byte{after, before} {
				bumpMtime(t, path, string(data))
				begin := time.Now()
				if _, err := idx.IncrementalReindexPaths(dir, []string{path}); err != nil {
					t.Fatal(err)
				}
				took := time.Since(begin)
				if now := declared(c); (now > earlier) != (step == 0) {
					fmt.Printf("NOT %s round %d case %d step %d: %d methods of the name in the file, %d before\n", label, round, i, step, now, earlier)
					continue
				}
				fmt.Printf("TIME %s round %d case %d step %d ms %.2f\n", label, round, i, step, float64(took.Microseconds())/1000)
			}
			if err := os.WriteFile(turn+"."+label, []byte(other), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(turn+"."+label, turn); err != nil {
				t.Fatal(err)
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
[ -x $U/old.test ] && [ -x $U/new.test ] && echo "RESULT both programs are built after $SECONDS s" || fail "a program is missing"
git init -q -b main $U/src && git -C $U/src fetch -q --depth 1 https://github.com/$REPO $COMMIT && git -C $U/src checkout -q FETCH_HEAD || fail "no clone"
echo "PROJECT $REPO $(git -C $U/src ls-files | wc -l) files"
FIRST=old; [ "${PART:-1}" = 2 ] && FIRST=new
printf %s $FIRST > $U/turn; : > $U/shown.txt; LIMIT=${LIMIT:-3600}
cat > $U/pairs.py <<'PY'
# A pair is the same save (method, added or removed, round) with both versions. Round 0 only warms up.
import collections, statistics, sys
T, table = {}, sys.argv[1] == "table"
for path in sys.argv[2:]:
    for line in open(path):
        p = line.split()
        if len(p) == 10 and p[0] == 'TIME' and int(p[3]) > 0:
            T[int(p[5]), int(p[7]), int(p[3]), p[1]] = float(p[9])
by, every = collections.defaultdict(list), []
for case, step, round_ in sorted({k[:3] for k in T}):
    old, new = (T.get((case, step, round_, v)) for v in ('old', 'new'))
    if old and new:
        by[case, step].append((old, new)); every.append(new / old)
        if not table:
            print(f"PAIR case {case} {('add', 'remove')[step]} round {round_} old {old:.1f} new {new:.1f} ratio {new / old:.4f}")
if table:
    for (case, step), pairs in sorted(by.items()):
        a, b = (statistics.median(p[i] for p in pairs) for i in (0, 1))
        print(f"RESULT case {case} {('add', 'remove')[step]}: old {a:.1f} ms, new {b:.1f} ms, median ratio {statistics.median(y / x for x, y in pairs):.3f}, pairs {len(pairs)}")
    if every:
        print(f"RESULT all pairs of this machine: median ratio {statistics.median(every):.3f}, from {min(every):.3f} to {max(every):.3f}, pairs {len(every)}")
PY
show() { cat $U/old.out $U/new.out 2>/dev/null | grep -E '^(CASE|TIME|NOT|---|panic|FAIL|ok|PASS)|real_test.go' | sort -u > $U/now.txt; python3 -I $U/pairs.py pairs $U/old.out $U/new.out >> $U/now.txt; sort -o $U/now.txt $U/now.txt; comm -13 $U/shown.txt $U/now.txt; cp $U/now.txt $U/shown.txt; }
: > $U/old.out; : > $U/new.out
# one index after the other, so that neither disturbs the other one's build
for v in old new; do
  other=new; [ $v = new ] && other=old
  mkdir -p $U/project-$v && cp -a $U/src $U/project-$v/src || fail "no copy"
  (cd $U/$v/internal/indexer; env REAL_TIMES_DIR=$U/project-$v/src REAL_ROUNDS=4 REAL_LABEL=$v REAL_OTHER=$other REAL_TURN=$U/turn timeout $((LIMIT - SECONDS)) $U/$v.test -test.timeout 100m -test.count=1 -test.run TestRealAddedMethodTimes > $U/$v.out 2>&1; echo $? > $U/$v.code) &
  until grep -q 'files [0-9]' $U/$v.out; do [ -f $U/$v.code ] && { tail -30 $U/$v.out; fail "$v ended early"; }; sleep 1; done
  echo "RESULT $v is ready after $SECONDS s"
done
# Shows the lines as they come, so that a run that is cut off still has them. If a version ends early, the other one would wait for its turn for ever.
while true; do
  over=0; [ -f $U/old.code ] && [ -f $U/new.code ] && over=1
  show; [ $over = 1 ] && break
  grep -qsv '^0$' $U/old.code $U/new.code && { echo "RESULT a version ended early, codes $(cat $U/old.code $U/new.code 2>/dev/null | tr '\n' ' ')"; tail -n 20 $U/old.out $U/new.out; break; }
  sleep 5
done
free -m | sed -n 2p
python3 -I $U/pairs.py table $U/old.out $U/new.out
echo "RESULT end of part ${PART:-1} after $SECONDS s, codes $(cat $U/old.code $U/new.code 2>/dev/null | tr '\n' ' ')"
exit 0
