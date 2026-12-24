#!/bin/bash
# A save finds its edges by index in a store that was measured with a small first project. The tests, and how long it takes.
# Part 1: times, the plans of the old statement for joined repositories, the tests three times, the linter. Part 2: the counter-changes, the callers, the whole package.
set -uo pipefail
bad=0
part=${PART:-1}
PY=python3 race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
[ "${RUNNER_OS:-}" = Windows ] && PY=python race=()
base=edd433cb06f3dcbc8f687133d8fd4137b6c8ccaf
say() { echo "== $(date -u +%T) $*"; }
step() { local n=$1; shift; say "$n"; if "$@"; then echo "OK   $n"; else echo "FAIL $n"; bad=1; fi; }
names() { echo "^($(grep -hoE '^func (Test[A-Za-z0-9_]+)' "$@" | awk '{print $2}' | sort -u | grep -v '^TestMain$' | paste -sd'|' -))\$"; }
# tests <label> <package> <timeout> <run pattern> [flags...]
tests() {
  local n=$1 p=$2 t=$3 r=$4; shift 4
  say "$n"
  go test ${race[@]+"${race[@]}"} -count=1 "$@" -timeout "$t" -run "$r" -json "$p" > out.json 2> err.txt
  local rc=$?
  $PY - "$n" "$rc" <<'PY'
import json, sys
label, rc = sys.argv[1], sys.argv[2]
status, out, took, other = {}, {}, {}, []
for line in open('out.json', encoding='utf-8', errors='replace'):
    try:
        e = json.loads(line)
    except ValueError:
        other.append(line.rstrip()); continue
    t = e.get('Test')
    if e.get('Action') == 'output':
        out.setdefault(t, []).append(e.get('Output', ''))
    elif t and e.get('Action') in ('pass', 'fail', 'skip'):
        if status.get(t) != 'fail':
            status[t] = e['Action']
        took[t] = max(took.get(t, 0), e.get('Elapsed', 0))
top = {t: s for t, s in status.items() if '/' not in t}
count = lambda s: sum(1 for v in top.values() if v == s)
print(f"{label}: exit {rc}, passed {count('pass')}, failed {count('fail')}, skipped {count('skip')}")
print('  longest: ' + ', '.join(f'{t} {took[t]:.1f} s' for t in sorted(top, key=took.get, reverse=True)[:6]))
show = lambda t, n: print(''.join(out.get(t, []))[-n:].encode('ascii', 'replace').decode())
for t, s in sorted(status.items()):
    if s == 'fail':
        print(f"--- FAILED {t}"); show(t, 6000)
for t in sorted((set(out) - {None}) - set(status)):
    print(f"--- NO RESULT {t}"); show(t, 3000)
if rc != '0':
    show(None, 6000)
    print('\n'.join(other)[-3000:].encode('ascii', 'replace').decode())
    print(open('err.txt', encoding='utf-8', errors='replace').read()[-6000:].encode('ascii', 'replace').decode())
PY
  if [ $rc = 0 ]; then echo "OK   $n"; else echo "FAIL $n"; bad=1; fi
}
pkg=internal/graph/store_sqlite
finish() { say "result: $bad"; exit $bad; }
fmt() { local d; d=$(git diff --name-only --diff-filter=AM "$base" HEAD -- '*.go' | xargs gofmt -s -d); echo "$d"; [ -z "$d" ]; }
# The linter, in the version the CI uses.
lint() (
  dir=$(mktemp -d)
  version=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml)
  name="golangci-lint-$version-linux-amd64"
  cd "$dir" || exit 1
  for a in "$name.tar.gz" "golangci-lint-$version-checksums.txt"; do
    curl -sSfLO "https://github.com/golangci/golangci-lint/releases/download/v$version/$a" || exit 1
  done
  grep " $name.tar.gz\$" "golangci-lint-$version-checksums.txt" | sha256sum -c - && tar xzf "$name.tar.gz" || exit 1
  cd "$OLDPWD" || exit 1
  GOMEMLIMIT=9GiB "$dir/$name/golangci-lint" run --timeout=15m ./$pkg/...
)

# red <label> <file> <test> <old text> <new text>: with this change to the code, the test has to fail
red() {
  local f=$pkg/$2
  say "has to fail: $1"
  $PY - "$f" "$4" "$5" <<'PY' || { echo "FAIL the text to change is not there: $1"; bad=1; return; }
import sys
name, old, new = sys.argv[1:]
s = open(name, encoding='utf-8').read()
assert s.count(old) == 1, s.count(old)
open(name, 'w', encoding='utf-8', newline='\n').write(s.replace(old, new))
PY
  go vet ./$pkg || { echo "FAIL does not compile: $1"; bad=1; git checkout -q HEAD -- $f; return; }
  go test -count=1 -timeout 15m -run "$3" ./$pkg > out.txt 2>&1
  local rc=$?
  grep -E '^ *--- FAIL|Error:|SCAN' out.txt | cut -c1-200 | sed -n 1,12p
  if [ $rc != 0 ] && grep -qE '^ *--- FAIL' out.txt; then echo "OK   fails: $1"; else tail -5 out.txt; echo "FAIL does not fail: $1"; bad=1; fi
  git checkout -q HEAD -- $f
}
[ "$part" = 1 ] && step "everything compiles" go build ./...
step "the package and its tests compile" go vet ./$pkg ./internal/reach
[ "$part" = 1 ] && for half in 1 2; do
  step "the tests of the packages that use it compile, half $half" go vet -tags "gortex_indexer_sharded,gortex_indexer_shard$half,gortex_mcp_sharded,gortex_mcp_shard$half" ./internal/indexer ./internal/mcp ./internal/resolver ./cmd/gortex
done
[ $bad = 0 ] || finish
if [ "$part" = 1 ]; then
# How long the places take in a store of 400,000 edges whose first project was small. That project comes through the bulk load of the program,
# which measures the statistics at its end and makes some indexes again. The last store is measured with all its edges.
cat > "$pkg/edges_time_test.go" <<'GO'
package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

func TestSaveEdgesTime(t *testing.T) {
	for i, first := range []int{1, 5, 270, 1000, 0} {
		saveEdgesTime(t, i+1, first)
	}
}

// saveEdgesTime measures a store whose first project has that many functions, with three links each.
func saveEdgesTime(t *testing.T, file, first int) {
	s, err := Open(filepath.Join(t.TempDir(), "edges.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	id := func(i int) string { return fmt.Sprintf("a/f%d.go::F%d", i%first/4, i%first) }
	var firstNodes []*graph.Node
	var firstEdges []*graph.Edge
	for i := range first {
		path := fmt.Sprintf("a/f%d.go", i/4)
		firstNodes = append(firstNodes, &graph.Node{ID: id(i), Kind: graph.KindFunction, Name: fmt.Sprintf("F%d", i), FilePath: path, StartLine: 1, EndLine: 2, Language: "go", RepoPrefix: "a", WorkspaceID: "a"})
		for line := 1; line <= 3; line++ {
			firstEdges = append(firstEdges, &graph.Edge{From: id(i), To: id(i + line), Kind: graph.EdgeCalls, FilePath: path, Line: line, Confidence: 1})
		}
	}
	if !s.BeginCoordinatedBulkLoad() {
		t.Fatal("the bulk load did not start")
	}
	if err := s.AddBatchChecked(firstNodes, firstEdges); err != nil {
		t.Fatal(err)
	}
	if err := s.EndCoordinatedBulkLoad(); err != nil {
		t.Fatal(err)
	}
	// 100,000 functions in 500 files, each with four links into other files.
	withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) {
		for _, stmt := range []string{
			`INSERT INTO nodes (id, view_gen, kind, name, file_path, start_line, end_line, language, repo_prefix, workspace_id)
WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 99999)
SELECT printf('big/f%d.go::F%d', i / 200, i), 0, 'function', printf('F%d', i), printf('big/f%d.go', i / 200), i % 200 + 1, i % 200 + 2, 'go', 'big', 'big' FROM n`,
			`INSERT INTO symbol_ids (text) SELECT id FROM nodes WHERE repo_prefix = 'big' ORDER BY id`,
			`INSERT INTO edge_paths (text) SELECT DISTINCT file_path FROM nodes WHERE repo_prefix = 'big'`,
			`INSERT INTO edges (from_key, to_key, kind, file_key, line, view_gen)
SELECT f.key, g.key, 'calls', p.key, k.value, 0 FROM nodes n CROSS JOIN symbol_ids f ON f.text = n.id CROSS JOIN edge_paths p ON p.text = n.file_path CROSS JOIN json_each('[1,2,3,4]') k
CROSS JOIN symbol_ids g ON g.text = printf('big/f%d.go::F%d', (substr(n.name, 2) * 7919 + k.value) % 100000 / 200, (substr(n.name, 2) * 7919 + k.value) % 100000) WHERE n.repo_prefix = 'big'`,
		} {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("%v: %.80s", err, stmt)
			}
		}
	})
	state := fmt.Sprintf("%d edges", 3*first)
	if first == 0 {
		state = "all edges"
		s.writeMu.Lock()
		err := s.refreshPlannerStatsLocked(context.Background())
		s.writeMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	recycleStatsReadPool(s.db, s.writerDB)
	var edgesNow int
	var measured string
	if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM edges), (SELECT group_concat(idx || ' ' || stat, ', ') FROM (SELECT idx, stat FROM sqlite_stat1 WHERE tbl = 'edges' ORDER BY rowid))`).Scan(&edgesNow, &measured); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("STATE statistics of %s | %d edges in the store | %s\n", state, edgesNow, measured)
	path, other := fmt.Sprintf("big/f%d.go", file), fmt.Sprintf("big/f%d.go", file+100)
	name := func(path string, i int) string { return fmt.Sprintf("%s::X%d", path, i) }
	// A contract has owners in the file and in another one.
	var nodes []*graph.Node
	var edges []*graph.Edge
	contract := fmt.Sprintf("contract::%d", file)
	nodes = append(nodes, &graph.Node{ID: contract, Kind: graph.KindContract, Name: contract, FilePath: path, RepoPrefix: "big", WorkspaceID: "big"})
	for i := range 20 {
		nodes = append(nodes, &graph.Node{ID: name(path, i), Kind: graph.KindFunction, Name: fmt.Sprintf("X%d", i), FilePath: path, StartLine: i + 1, EndLine: i + 2, Language: "go", RepoPrefix: "big", WorkspaceID: "big"},
			&graph.Node{ID: name(other, i), Kind: graph.KindFunction, Name: fmt.Sprintf("X%d", i), FilePath: other, StartLine: i + 1, EndLine: i + 2, Language: "go", RepoPrefix: "big", WorkspaceID: "big"})
	}
	for _, p := range []string{path, other} {
		edges = append(edges, &graph.Edge{From: name(p, 0), To: contract, Kind: graph.EdgeProvides, FilePath: p, Line: 1})
	}
	// A file with one function that calls into the same and into another repository.
	small := fmt.Sprintf("big/small%d.go", file)
	one := graph.Node{ID: small + "::S", Kind: graph.KindFunction, Name: "S", FilePath: small, StartLine: 1, EndLine: 2, Language: "go", RepoPrefix: "big", WorkspaceID: "big"}
	foreign := &graph.Node{ID: "q/x.go::Q", Kind: graph.KindFunction, Name: "Q", FilePath: "q/x.go", StartLine: 1, EndLine: 2, Language: "go", RepoPrefix: "q", WorkspaceID: "q"}
	unowned := &graph.Node{ID: "dep::x::D", Kind: graph.KindFunction, Name: "D"}
	calls := []*graph.Edge{{From: one.ID, To: name(path, 1), Kind: graph.EdgeCalls, FilePath: small, Line: 1}, {From: one.ID, To: foreign.ID, Kind: graph.EdgeCalls, FilePath: small, Line: 2},
		{From: one.ID, To: foreign.ID, Kind: graph.EdgeImports, FilePath: small, Line: 3},
		{From: unowned.ID, To: one.ID, Kind: graph.EdgeCalls, FilePath: small, Line: 4}, {From: one.ID, To: unowned.ID, Kind: graph.EdgeCalls, FilePath: small, Line: 5}}
	if err := s.AddBatchChecked(append(nodes, &one, foreign, unowned), append(edges, calls...)); err != nil {
		t.Fatal(err)
	}
	result := func(what string, took, limit time.Duration, found string) {
		fmt.Printf("RESULT %s | statistics of %s | %s: %.1f ms, %s\n", os.Getenv("LABEL"), state, what, float64(took.Microseconds())/1000, found)
		if os.Getenv("LIMITED") != "" && took > limit {
			t.Errorf("%s, %s took %s", state, what, took)
		}
	}
	withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) {
		for _, stmt := range []string{goMethodReceiverCandidateTableSQL, `DELETE FROM temp.go_receiver_rebind_candidates`,
			`INSERT INTO temp.go_receiver_rebind_candidates (edge_id, new_to) SELECT id, 'nothing' FROM edges WHERE view_gen = 0 ORDER BY id LIMIT 50`} {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		start := time.Now()
		for _, stmt := range []string{goMethodReceiverBatchConflictDeleteSQL, goMethodReceiverBatchDuplicateDeleteSQL} {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		result("clean-up for 50 receivers", time.Since(start), 100*time.Millisecond, "nothing to remove")
		if _, err := conn.ExecContext(ctx, `DELETE FROM temp.go_receiver_rebind_candidates`); err != nil {
			t.Fatal(err)
		}
		var ids string
		if err := conn.QueryRowContext(ctx, `SELECT json_group_array(id) FROM (SELECT id FROM edges WHERE view_gen = 0 ORDER BY id LIMIT 50)`).Scan(&ids); err != nil {
			t.Fatal(err)
		}
		start = time.Now()
		rows, err := conn.QueryContext(ctx, receiverMutationCallRowsSQL, ids, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		read := 0
		for rows.Next() {
			read++
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		result("50 calls by row id", time.Since(start), 100*time.Millisecond, fmt.Sprintf("%d rows", read))
	})
	start := time.Now()
	links := s.CrossRepoCandidatesForMutation([]graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences}, []string{small}, nil)
	result("links of a saved file to another repository", time.Since(start), 100*time.Millisecond, fmt.Sprintf("%d links", len(links)))
	start = time.Now()
	importers := s.FileImporters("q/x.go")
	result("importers of a file", time.Since(start), time.Hour, fmt.Sprintf("%d importers", len(importers)))
	start = time.Now()
	joined, err := s.RepoCouplingPairsForFiles(t.Context(), []string{small})
	if err != nil {
		t.Fatal(err)
	}
	result("repositories that a saved file joins", time.Since(start), 100*time.Millisecond, fmt.Sprintf("%d pairs", len(joined)))
	longer := one
	longer.EndLine = 3
	start = time.Now()
	if _, err := s.ReplaceFiles(FileReplacement{Paths: []string{small}, Nodes: []*graph.Node{&longer}, Edges: calls}); err != nil {
		t.Fatal(err)
	}
	result("a save of a file with one function", time.Since(start), 300*time.Millisecond, "written")
	start = time.Now()
	smallNodes, smallEdges := s.EvictFile(small)
	result("a file with one function goes", time.Since(start), 300*time.Millisecond, fmt.Sprintf("%d nodes and %d edges removed", smallNodes, smallEdges))
	start = time.Now()
	nodesRemoved, edgesRemoved := s.EvictFile(path)
	result("a file with a contract goes", time.Since(start), time.Second, fmt.Sprintf("%d nodes and %d edges removed", nodesRemoved, edgesRemoved))
	// The list of unused symbols asks for an incoming edge of every one of the 100,000 functions.
	start = time.Now()
	_, read, _, err := s.deadCodeVerdictPage(t.Context(), deadCodeVerdictPageSQL(0), s.viewGen, "", string(graph.KindFunction), 256)
	if err != nil {
		t.Fatal(err)
	}
	result("is it unused, for 256 symbols", time.Since(start), 100*time.Millisecond, fmt.Sprintf("%d read", read))
	for _, repos := range [][]string{nil, {"big"}} {
		what := "all unused symbols"
		if repos != nil {
			what += " of a repository"
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		start = time.Now()
		unused, err := s.DeadCodeCandidatesInReposContext(ctx, []graph.NodeKind{graph.KindFunction}, nil, repos)
		took := time.Since(start)
		cancel()
		found := fmt.Sprintf("%d unused", len(unused))
		if err != nil {
			found = fmt.Sprintf("stopped after a minute (%v)", err)
		}
		result(what, took, 30*time.Second, found)
	}
}
GO
gofmt -l "$pkg/edges_time_test.go"
timed() { say "$1"; LABEL=$1 LIMITED=$2 go test -count=1 -timeout 40m -run '^TestSaveEdgesTime$' -v ./$pkg 2>&1 | grep -vE '^(=== |[0-9]{4}/)' | cut -c1-420 | tee "times-${2:-0}.txt"; [ "${PIPESTATUS[0]}" = 0 ] || { echo "FAIL $1"; bad=1; }; }
changed=$(git diff --name-only --diff-filter=M "$base" HEAD -- "$pkg")
timed "with the change" 1
git checkout -q $base -- $changed && timed "before the change" ""
git checkout -q HEAD -- $changed
# Everything that a save does has a fixed limit in the test above. The importers of a file are read by a tool, not by a save. That read goes through all nodes
# of the project in both versions, also with the right statistics: 105 ms in the first run of this check, which had set a limit of 100 ms without knowing that.
# So it is compared with the old version at the same statistics: at most 10 % and 10 ms slower.
$PY - times-1.txt times-0.txt <<'PY' || { echo "FAIL the importers of a file"; bad=1; }
import re, sys

times = []
for name in sys.argv[1:]:
    text = open(name, encoding='utf-8', errors='replace').read()
    times.append({m[1]: float(m[2]) for m in re.finditer(r'statistics of (.*?) \| importers of a file: ([0-9.]+) ms', text)})
new, old = times
assert len(new) == len(old) == 5, (new, old)
slower = [k for k in new if new[k] > old[k] * 1.1 + 10]
for k in new:
    print(f"RESULT importers of a file, statistics of {k}: {new[k]:.1f} ms with the change, {old[k]:.1f} ms without {'SLOWER' if k in slower else ''}")
sys.exit(bool(slower))
PY
# The list of unused symbols: before the change it can take hours with the statistics of a few edges, so it is stopped after a minute there.
# Rule, fixed before the start: with the change it takes, whatever the statistics, at most 25 % and 0.2 s longer than before the change with the right ones.
$PY - times-1.txt times-0.txt <<'PY' || { echo "FAIL the list of unused symbols"; bad=1; }
import re, sys

lists = []
for name in sys.argv[1:]:
    text = open(name, encoding='utf-8', errors='replace').read()
    lists.append({(m[2], m[1]): (float(m[3]), m[4]) for m in re.finditer(r'statistics of (.*?) \| (all unused symbols(?: of a repository)?): ([0-9.]+) ms, (.*)', text)})
new, old = lists
assert len(new) == len(old) == 10, (new, old)
wrong = False
for (what, state), (ms, found) in new.items():
    right, all_found = old[what, 'all edges']
    assert 'stopped' not in all_found, 'the old version is slow with the right statistics, too'
    late = 'stopped' in found or ms > right * 1.25 + 200
    wrong |= late
    before, before_found = old[what, state]
    print(f"RESULT {what}, statistics of {state}: {ms:.0f} ms with the change ({found}), {before:.0f} ms before ({before_found}) {'SLOWER' if late else ''}")
sys.exit(wrong)
PY
rm -f times-1.txt times-0.txt
rm "$pkg/edges_time_test.go"
step "gofmt" fmt
# The statement for the repositories that a saved file joins, as it was before: with the statistics that the program writes into small stores, and in the plan test.
name=TestRepoCouplingPlansHoldForAnyStatistics
git show "$base:$pkg/reach_coupling.go" > "${RUNNER_TEMP:-/tmp}/old.go"
cat > "${RUNNER_TEMP:-/tmp}/old.py" <<'PY'
import re, sys

given, target, how = sys.argv[1:]
const = re.compile(r"const repoCouplingPairsForFilesSQL = .*?`\n\n", re.S)
old = const.findall(open(given, encoding='utf-8').read())
s = open(target, encoding='utf-8').read()
assert len(old) == 1 and len(const.findall(s)) == 1, (len(old), len(const.findall(s)))
assert 'INDEXED BY edges' not in old[0] and 'edgesBy' not in old[0], 'the old statement names an index of the edges'
if how == 'replace':
    s = const.sub(lambda m: old[0], s)
    open(target, 'w', encoding='utf-8', newline='\n').write(s)
else:
    print(old[0].replace('repoCouplingPairsForFilesSQL', 'oldCouplingForFilesSQL', 1))
PY
cat > $pkg/coupling_old_text_test.go <<'GO'
package store_sqlite

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

GO
python3 "${RUNNER_TEMP:-/tmp}/old.py" "${RUNNER_TEMP:-/tmp}/old.go" $pkg/reach_coupling.go print >> $pkg/coupling_old_text_test.go || { echo "RESULT BAD  the old statement could not be read"; bad=1; finish; }
cat >> $pkg/coupling_old_text_test.go <<'GO'
func TestCouplingOldText(t *testing.T) {
	walk := regexp.MustCompile(`^(SCAN (n|e|nf|nt|o|i|ni)\b|SEARCH (n|e|nf|nt|o|i|ni) .*\(view_gen=\?\)$)`)
	ways := []struct {
		name  string
		write func(*testing.T, *Store)
	}{
		{"at the end of a bulk load", func(t *testing.T, s *Store) {
			s.writeMu.Lock()
			err := s.refreshPlannerStatsLocked(context.Background())
			s.writeMu.Unlock()
			require.NoError(t, err)
		}},
		{"by the refresh of a running store", func(t *testing.T, s *Store) {
			for range 4 {
				_, err := s.EnsurePlannerStatsFresh(context.Background())
				require.NoError(t, err)
			}
		}},
	}
	for _, way := range ways {
		for _, links := range []int{3, 13, 24, 25, 60, 100, 150, 700, 1800, 5000, 9000} {
			size := (links + 2) / 3
			id := func(i int) string { return fmt.Sprintf("a/f%d.go::F%d", i%size/4, i%size) }
			var nodes []*graph.Node
			var edges []*graph.Edge
			for i := range size {
				file := fmt.Sprintf("a/f%d.go", i/4)
				nodes = append(nodes, &graph.Node{ID: id(i), Kind: graph.KindFunction, Name: fmt.Sprint("F", i), FilePath: file, RepoPrefix: "a"})
				for line := 1; line <= 3 && len(edges) < links; line++ {
					edges = append(edges, &graph.Edge{From: id(i), To: id(i + line), Kind: graph.EdgeCalls, FilePath: file, Line: line, Confidence: 1})
				}
			}
			inBothIndexOrders(t, nodes, edges, func(t *testing.T, store *Store, bulk bool) {
			order := "indexes as Open makes them"
			if bulk {
				order = "indexes as a bulk load leaves them"
			}
			way.write(t, store)
			recycleStatsReadPool(store.db, store.writerDB)
			var stats string
			err := store.db.QueryRow(`SELECT coalesce(group_concat(idx || ' ' || stat, ', '), 'none') FROM (SELECT idx, stat FROM sqlite_stat1 WHERE tbl = 'edges' ORDER BY rowid)`).Scan(&stats)
			require.NoError(t, err)
			fmt.Printf("TABLE %s | %s | %d links | statistics of the edges: %.420s\n", order, way.name, len(edges), stats)
			files := `["a/f0.go"]`
			for _, q := range []struct{ name, text string }{{"old", oldCouplingForFilesSQL}, {"new", repoCouplingPairsForFilesSQL}} {
				plan := explainQueryPlanArgs(t, store, q.text, files, 0, files, files, 0, 0, 0)
				var walks []string
				for _, line := range plan {
					if line = trimPlanLine(line); walk.MatchString(line) {
						walks = append(walks, line)
					}
				}
				verdict := "by index"
				if len(walks) > 0 {
					verdict = "WALKS " + strings.Join(walks, " ; ")
				}
				fmt.Printf("TABLE   %s: %s\n", q.name, verdict)
				if q.name == "new" && len(walks) > 0 {
					t.Errorf("the new statement walks with %d links, statistics written %s, %s: %v", len(edges), way.name, order, walks)
				}
			}
			})
		}
	}
}
GO
gofmt -w $pkg/coupling_old_text_test.go
say "both statements, at each size"
go test -count=1 -timeout 20m -v -run '^TestCouplingOldText$' ./$pkg > out.txt 2>&1 || { bad=1; grep -v '^TABLE' out.txt | tail -40 | cut -c1-300; }
grep '^TABLE' out.txt | cut -c1-600
[ "$(grep -c '^TABLE   old' out.txt)" = 44 ] && [ "$(grep -c '^TABLE   new' out.txt)" = 44 ] || { echo "FAIL the table is not complete"; bad=1; }
grep -q '^TABLE   old: WALKS' out.txt || { echo "FAIL the table shows no walk of the old statement: its pattern may be wrong"; bad=1; }
rm $pkg/coupling_old_text_test.go

say "the test with the new statement"
go test -count=1 -timeout 20m -run "^$name\$" -v ./$pkg > new.txt 2>&1 || bad=1
grep -E '^ *--- ' new.txt
say "the test with the old statement"
python3 "${RUNNER_TEMP:-/tmp}/old.py" "${RUNNER_TEMP:-/tmp}/old.go" $pkg/reach_coupling.go replace && go vet ./$pkg || { echo "RESULT BAD  the old statement does not compile"; bad=1; finish; }
git diff --stat -- $pkg/reach_coupling.go | tail -1
go test -count=1 -timeout 20m -run "^$name\$" -v ./$pkg > old.txt 2>&1
grep -E '^ *--- |walks the' old.txt | cut -c1-260 | sed -n 1,60p
git checkout -q HEAD -- $pkg/reach_coupling.go
for order in fresh_from_Open after_a_bulk_load; do
  for n in 8 20 50 600; do
    t=$name/measured_with_${n}_nodes/$order
    grep -qE "^ *--- PASS: $t " new.txt && echo "OK   new statement, $n nodes, $order: passes" || { echo "FAIL new statement, $n nodes, $order: does not pass"; bad=1; }
    # Measured with 600 nodes, the old statement goes wrong only in the order that a bulk load leaves.
    [ "$n $order" = "600 fresh_from_Open" ] && continue
    grep -qE "^ *--- FAIL: $t " old.txt && echo "OK   old statement, $n nodes, $order: fails" || { echo "FAIL old statement, $n nodes, $order: does not fail"; bad=1; }
  done
done
tests "the tests of the change, three times" ./$pkg 40m '^(TestSaveFinds|TestSaveGives|TestRepoCoupling|TestReplaceFiles|TestCrossRepo|TestPerSave|TestReceiverMutation|TestScanReceiver|TestMovedLines|TestDeadCode|TestAnalysisPageReads|TestMeasuredStatistics|TestRebindGo|TestSQLiteRebindGo|TestReceiverRebind|TestSweepPlanLockReceiver|TestGenerationScan|TestSQLiteContractFile|TestSQLiteFileEviction|TestContractFileEviction|TestEvictFile)' -count=3
step "golangci-lint" lint
finish
fi
new='^TestSaveFindsItsEdgesByIndexInAStoreMeasuredWithAFewFunctions$'
red "owner edges without the index named" file_batch_evict.go "$new" 'DELETE FROM edges` + edgesByToHint + `
WHERE to_key' 'DELETE FROM edges
WHERE to_key'
red "a known edge of a receiver" method_receiver_rebind_batch.go "$new" '    CROSS JOIN edges AS old NOT INDEXED ON old.id = r.edge_id
    WHERE EXISTS' '    CROSS JOIN edges AS old ON old.id = r.edge_id
    WHERE EXISTS'
red "receivers bound twice" method_receiver_rebind_batch.go "$new" 'edges AS old NOT INDEXED ON old.id = r.edge_id
    )' 'edges AS old ON old.id = r.edge_id
    )'
red "no second try without the index, owner edges" file_batch_evict.go '^TestSaveGivesTheSameResultWithoutTheEdgeIndexes$' 'countEdgeWrite(readIndexed(evictedOwnerEdgesDeleteSQL, func(query string) (sql.Result, error) {
		return tx.Exec(query, plan.affectedJSON, plan.filesJSON, s.viewGen,
			string(graph.EdgeProvides), string(graph.EdgeConsumes), string(graph.EdgeHandlesRoute))
	}))' 'countEdgeWrite(tx.Exec(evictedOwnerEdgesDeleteSQL, plan.affectedJSON, plan.filesJSON, s.viewGen,
		string(graph.EdgeProvides), string(graph.EdgeConsumes), string(graph.EdgeHandlesRoute)))'
red "edges recorded in a saved file without the index named" file_replace_evict.go '^TestSaveFindsItsEdgesByIndexInAStoreMeasuredWhileSmall$' 'return edgesByFileHint + `' 'return `'
red "links to other repositories without the index named" store_analysis.go '^TestSaveFindsItsEdgesByIndexInAStoreMeasuredWhileSmall$' 'FROM edges e`+edgesByFileHint+`' 'FROM edges e`+`'
red "edges leaving a saved file without the index named" file_replace_evict.go "$new" 'return edgesByFromHint + `' 'return `'
red "removal of the edges leaving a file without the index named" file_batch_evict.go "$new" 'hint = edgesByFromHint' 'hint = ""'
red "calls through a receiver" receiver_mutation_projection.go "$new" 'edges AS e NOT INDEXED ON' 'edges AS e ON'
red "importers without the index named" store_aggregators.go "$new" 'CROSS JOIN edges e` + edgesByToHint + ` ON e.to_key' 'CROSS JOIN edges e ON e.to_key'
red "unused symbols without the index named" store_analysis.go "$new" 'probe := `NOT EXISTS (SELECT 1 FROM edges e` + edgesByToHint + `' 'probe := `NOT EXISTS (SELECT 1 FROM edges e'
red "symbols without an edge of one kind, without the index named" store_analysis.go "$new" 'probe = `NOT EXISTS (SELECT 1 FROM edges e` + edgesByToHint + `' 'probe = `NOT EXISTS (SELECT 1 FROM edges e'
red "unused symbols of a repository without the index named" scoped_dead_code.go "$new" 'probe := `NOT EXISTS (SELECT 1 FROM edges e` + edgesByToHint' 'probe := `NOT EXISTS (SELECT 1 FROM edges e`'
second='^TestSaveGivesTheSameResultWithoutTheEdgeIndexes$'
red "no second try without the index, unused symbols" scoped_outline.go "$second" '			" INDEXED BY edges_by_to", "",
' ''
red "no second try without the index, saved file" file_replace_evict.go "$second" 'readIndexed(replacedEdgesSQL(which), func(query string) (*sql.Rows, error) {
		return tx.QueryContext(ctx, query, whichArgs...)
	})' 'tx.QueryContext(ctx, replacedEdgesSQL(which), whichArgs...)'
red "no second try without the index, other repositories" store_analysis.go "$second" 'readIndexed(q, func(query string) (*sql.Rows, error) { return s.db.Query(query, args...) })' 's.db.Query(q, args...)'
red "no second try without the index, importers" store_aggregators.go "$second" 'readIndexed(fileImportersSQL, func(query string) (*sql.Rows, error) {
		return s.db.Query(query, string(graph.EdgeImports), filePath, filePath, s.viewGen)
	})' 's.db.Query(fileImportersSQL, string(graph.EdgeImports), filePath, filePath, s.viewGen)'
plans='^TestRepoCouplingPlansHoldForAnyStatistics$'
red "joined repositories, edges of a file without the index named" reach_coupling.go "$plans" 'SELECT e.id FROM edges e` + edgesByFileHint + `' 'SELECT e.id FROM edges e'
red "joined repositories, edges into a node nobody owns without the index named" reach_coupling.go "$plans" 'CROSS JOIN edges i` + edgesByToHint + `' 'CROSS JOIN edges i'
red "joined repositories, no answer for a store with one repository" reach_coupling.go '^TestRepoCouplingReadsReportEveryPair$' 's.db, repoCouplingFirstTwoSQL); err != nil || len(first) < 2' 's.db, repoCouplingFirstTwoSQL); err != nil || len(first) < 1'
red "no second try without the index, joined repositories" reach_coupling.go "$second" 'readIndexed(query, func(query string) (*sql.Rows, error) { return db.QueryContext(ctx, query, args...) })' 'db.QueryContext(ctx, query, args...)'
tests "the callers of the joined repositories" ./internal/reach 30m '.'
tests "the whole package" ./$pkg 60m '.'
finish
