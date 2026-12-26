#!/bin/bash
# Many classes that inherit methods go away in one step and come back in the next: times, the links afterwards, and how many calls the lookup reads.
# Both versions on the same machine: HEAD^ (new) and the commit before it (old).
set -uo pipefail
PLAN=("JamesNK/Newtonsoft.Json 52fa3aef1f2cadcd3a3f874251eddc98d3efbbaa" "jhy/jsoup d90d57521d931db7bf7ee464a4c0a1a9293db088" "google/gson e44a74aa314719656369f5f6773fe0d358f8a8cd" "dotnet/winforms 1cd9c111ae51ed2bb51b6b594dc89d928d808495" "spring-projects/spring-framework 5024bb72279188f1d0dcfe19e8abdd4bdb9887c8")
read -r REPO COMMIT <<<"${PLAN[$((${PART:-1} - 1))]}"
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

// Files with classes that inherit go away in one step and come back in the next.
func TestRealManyFiles(t *testing.T) {
	dir := os.Getenv("REAL_DIR")
	if dir == "" {
		t.Skip()
	}
	label := os.Getenv("REAL_LABEL")
	rounds, _ := strconv.Atoi(os.Getenv("REAL_ROUNDS"))
	begin := time.Now()
	idx, store := realIndexed(t, "many", dir)
	fmt.Println("RESULT", label, "indexed in", time.Since(begin).Round(time.Millisecond))
	start := realRows(store)
	calls := map[string]int{}
	total := 0
	for _, e := range store.AllEdges() {
		if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
			calls[e.To]++
			total++
		}
	}
	top := slices.SortedFunc(maps.Keys(calls), func(a, b string) int { return calls[b] - calls[a] })
	top = slices.DeleteFunc(top, func(id string) bool {
		n := store.GetNode(id)
		return n == nil || n.Kind != graph.KindMethod
	})
	for i, id := range top[:min(5, len(top))] {
		fmt.Println("RESULT", label, "most called method", i+1, calls[id], id, "of", total, "linked calls")
	}
	cases := realCases(store)
	for _, count := range []int{200, 1000} {
		var files []string
		texts := map[string][]byte{}
		for _, c := range cases {
			if path, before, _ := withMethod(dir, c); path != "" && texts[path] == nil && len(files) < count {
				files, texts[path] = append(files, path), before
			}
		}
		if count > 200 && len(files) <= 200 {
			break
		}
		for round := range rounds {
			for step := range 2 {
				for _, path := range files {
					if step == 0 {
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
				fmt.Printf("TIME %s round %d files %d step %d ms %.2f\n", label, round, len(files), step, float64(time.Since(begin).Microseconds())/1000)
			}
			if round == 0 {
				realDiff(fmt.Sprintf("%s after %d files went and came back", label, len(files)), realRows(store), start, "")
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
# a copy of the new version that also writes how many calls the lookup reads
git worktree add -q --detach $U/counts $NEW && cp $U/added_methods_real_test.go $U/counts/internal/indexer/ && cd $U/counts || fail "no third version"
python3 -I - internal/resolver/added_overrides.go <<'PY'
import re, sys
p = sys.argv[1]; s = open(p).read()
a = '\tvar callers []string\n'
assert s.count(a) == 1
s = s.replace(a, '\tprintln("ADMITTED methods", len(ids), "calls", fact.Inspected)\n' + a)
b = '\t\tlogIncomingAdmissionRefusal('
assert s.count(b) == 1
s = s.replace(b, '\t\tprintln("REFUSED methods", len(ids), "calls", fact.Inspected)\n' + b)
c = '\tr.applyIncrementalReindexesLocked(parked, nil, stats)\n'
assert s.count(c) == 1
s = s.replace(c, '\tprintln("OPENED", len(parked))\n' + c)
open(p, 'w').write(s)
PY
go test -trimpath -c -o $U/counts.test ./internal/indexer/ || fail "the build with counts failed"
cd - > /dev/null
git init -q -b main $U/src && git -C $U/src fetch -q --depth 1 https://github.com/$REPO $COMMIT && git -C $U/src checkout -q FETCH_HEAD || fail "no clone"
echo "PROJECT $REPO $(git -C $U/src rev-parse HEAD) $(git -C $U/src ls-files | wc -l) files"
run() { local v=$1; shift; (cd $U/$v/internal/indexer && env REAL_DIR=$U/src REAL_LABEL=$v "$@" $U/$v.test -test.timeout 100m -test.count=1 -test.run TestRealManyFiles 2>&1 | grep -E '^(RESULT|  ROW|TIME|---|panic|FAIL|ok|PASS|ADMITTED|REFUSED|OPENED)|real_test.go'); git -C $U/src checkout -q -f; git -C $U/src status --short | head -3; }
run counts REAL_ROUNDS=1
for v in old new new old; do echo "=== $v"; run $v REAL_ROUNDS=4; done | tee $U/times.txt
python3 -I - $U/times.txt <<'PY'
import collections, statistics, sys
T = collections.defaultdict(list)
for line in open(sys.argv[1]):
    p = line.split()
    if p and p[0] == 'TIME' and int(p[3]) > 0:
        T[int(p[5]), int(p[7]), p[1]].append(float(p[9]))
for files, step in sorted({k[:2] for k in T}):
    old, new = T[files, step, 'old'], T[files, step, 'new']
    if old and new:
        a, b = statistics.median(old), statistics.median(new)
        print(f"RESULT times {files} files {('away', 'back')[step]}: old {a:.1f} ms, new {b:.1f} ms, ratio {b / a:.3f}, best {min(old):.1f} and {min(new):.1f}, steps {len(old)} and {len(new)}")
PY
echo "RESULT end of part ${PART:-1}"
