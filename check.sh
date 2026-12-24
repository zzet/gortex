#!/usr/bin/env bash
# SQLite chooses an index by statistics, and between two that look equal by the order in which they were made. A store whose first
# project came through a bulk load has them in another order than a new one, because the bulk load drops most of them and makes them
# again. Which statements read a whole table, a whole generation or everything of one kind because of that, with the statistics of a
# large project and with those of a small one that was indexed first?
# Every statement on edges or nodes that the tests of the store package run is collected, with a hook in a copy of database/sql, and planned in
# two stores: a new one, and one that went through the program's own bulk load. The intended plan is that of a new store with the
# statistics of a large project; printed is what differs from it, and at which statistics. Plans only, no times.
# Three versions on one machine: the next version with pull request 2802, the next version without it, and v0.64.14.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
work=${RUNNER_TEMP:-/tmp}/plans
mkdir -p "$work"
store=internal/graph/store_sqlite

cat > "$work/plans_test.go" <<'GO'
package store_sqlite

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

var (
	seenMu    sync.Mutex
	seen      = map[string]string{} // caller and shape, with the statement
	tempMakes []string
	manyArgs  = regexp.MustCompile(`\(\s*\?\s*(,\s*\?\s*)+\)`)
	manyRows  = regexp.MustCompile(`\(\.\.\.\)(\s*,\s*\(\.\.\.\))+`)
	helpers   = regexp.MustCompile(`^(readIndexed|queryEdgesOf|outlineRows|countEdgeWrite|countNodeWrite|func\d+)`)
)

func init() {
	sql.StatementHook = func(query string) {
		upper := strings.ToUpper(query)
		if strings.Contains(upper, "CREATE TEMP") {
			seenMu.Lock()
			if !slices.Contains(tempMakes, query) {
				tempMakes = append(tempMakes, query)
			}
			seenMu.Unlock()
			return
		}
		if !strings.Contains(query, "edges") && !strings.Contains(query, "nodes") || !strings.Contains(upper, "WHERE") && !strings.Contains(upper, " ON ") || strings.Contains(upper, "CREATE ") || strings.HasPrefix(strings.TrimSpace(upper), "EXPLAIN") {
			return
		}
		pcs := make([]uintptr, 48)
		frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
		var where []string
		for len(where) < 2 {
			f, more := frames.Next()
			if strings.Contains(f.File, "/store_sqlite/") {
				if strings.HasSuffix(f.File, "_test.go") {
					break
				}
				name := f.Function[strings.LastIndex(f.Function, "/")+1:]
				name = strings.TrimPrefix(strings.NewReplacer("(*Store).", "", "[...]", "").Replace(name), "store_sqlite.")
				if !helpers.MatchString(name) {
					where = append(where, filepath.Base(f.File)+" "+name)
				}
			}
			if !more {
				break
			}
		}
		if len(where) == 0 {
			return // a statement of a test
		}
		shape := strings.Join(where, " < ") + "\n" + manyRows.ReplaceAllString(manyArgs.ReplaceAllString(strings.Join(strings.Fields(query), " "), "(...)"), "(...)")
		seenMu.Lock()
		if _, ok := seen[shape]; !ok {
			seen[shape] = query
		}
		seenMu.Unlock()
	}
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

// listPlans plans every statement in an empty store of the same schema, for each state of the statistics.
func listPlans() {
	sql.StatementHook = nil
	dir, err := os.MkdirTemp("", "plans")
	must(err)
	defer os.RemoveAll(dir)
	open := func(name string, bulk bool) *Store {
		s, err := Open(filepath.Join(dir, name))
		must(err)
		if bulk {
			s.BeginBulkLoad()
			node := func(id, file string) *graph.Node {
				return &graph.Node{ID: id, Kind: graph.KindFunction, Name: id, FilePath: file, Language: "go", StartLine: 1, EndLine: 2}
			}
			s.AddBatch([]*graph.Node{node("a.go::A", "a.go"), node("b.go::B", "b.go")}, []*graph.Edge{{From: "a.go::A", To: "b.go::B", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 1}})
			must(s.FlushBulk())
		}
		s.stopCheckpointLoop()
		s.stopMaintenanceLane()
		for _, q := range tempMakes {
			_, _ = s.writerDB.Exec(q)
		}
		return s
	}
	run := func(s *Store, q string, args ...any) {
		_, err := s.writerDB.Exec(q, args...)
		must(err)
	}
	texts := func(s *Store, q string, args ...any) []string {
		rows, err := s.writerDB.Query(q, args...)
		must(err)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var text string
			must(rows.Scan(&text))
			out = append(out, text)
		}
		must(rows.Err())
		return out
	}
	created, loaded := open("created.sqlite", false), open("loaded.sqlite", true)
	defer created.Close()
	defer loaded.Close()
	run(created, `ANALYZE`) // a new store of the older versions has no table of statistics yet
	run(loaded, `ANALYZE`)
	if os.Getenv("PLAN_LAYOUT") == "texts" { // and none of its rows, only the empty table was missing
		run(created, `DELETE FROM sqlite_stat1`)
	}
	fresh := texts(created, `SELECT tbl || ' ' || idx || '=' || stat FROM sqlite_stat1 WHERE idx IS NOT NULL ORDER BY rowid`)
	fmt.Printf("PLAN rows of a new store: %s\n", strings.Join(fresh, "; "))
	var indexes []string
	for _, s := range []*Store{created, loaded} {
		if os.Getenv("PLAN_LAYOUT") == "texts" { // these two are built after the first load
			run(s, `DROP INDEX IF EXISTS edges_by_file_generation`)
			run(s, `DROP INDEX IF EXISTS edges_by_kind_generation`)
			run(s, `CREATE INDEX IF NOT EXISTS edges_by_file_generation ON edges(file_path, view_gen)`)
			run(s, `CREATE INDEX IF NOT EXISTS edges_by_kind_generation ON edges(kind, view_gen)`)
		}
		indexes = texts(s, `SELECT name FROM sqlite_schema WHERE type = 'index' AND tbl_name IN ('nodes', 'edges') ORDER BY rowid`)
		fmt.Printf("PLAN order of the indexes: %s\n", strings.Join(indexes, " "))
	}
	for _, idx := range bulkDroppableIndexes {
		if !slices.Contains(indexes, idx.name) {
			fmt.Printf("PLAN missing after the bulk load: %s\n", idx.name)
		}
	}
	// set writes what a new store holds, then what was measured since.
	set := func(s *Store, measured string) {
		run(s, `DELETE FROM sqlite_stat1`)
		_, _ = s.writerDB.Exec(`DELETE FROM sqlite_stat4`)
		for _, row := range fresh {
			name, stat, _ := strings.Cut(row, "=")
			table, index, _ := strings.Cut(name, " ")
			run(s, `INSERT INTO sqlite_stat1 (tbl, idx, stat) VALUES (?, ?, ?)`, table, index, stat)
		}
		for _, row := range strings.Split(measured, ";") {
			index, stat, _ := strings.Cut(row, "=")
			if !slices.Contains(indexes, index) {
				continue
			}
			table, _, _ := strings.Cut(index, "_")
			run(s, `DELETE FROM sqlite_stat1 WHERE idx = ?`, index)
			run(s, `INSERT INTO sqlite_stat1 (tbl, idx, stat) VALUES (?, ?, ?)`, table, index, stat)
		}
		run(s, `ANALYZE sqlite_schema`)
	}
	number := regexp.MustCompile(`(SUBQUERY|MATERIALIZE|CO-ROUTINE) \d+`)
	plan := func(s *Store, q string) ([]string, error) {
		rows, err := s.writerDB.Query(`EXPLAIN QUERY PLAN `+q, make([]any, sqlParamCount(q))...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				return nil, err
			}
			if !strings.Contains(detail, "BLOOM FILTER") {
				out = append(out, number.ReplaceAllString(detail, "$1"))
			}
		}
		return out, rows.Err()
	}
	ofKind := regexp.MustCompile(`\((view_gen=\? AND kind=\?|kind=\?|kind=\? AND view_gen=\?|repo_prefix=\?|repo_prefix=\? AND view_gen=\?|view_gen=\? AND repo_prefix=\?)\)$`)
	// read counts, for each table of a plan, how often it is read as a whole and how often for everything of one kind or repository.
	read := func(plan []string) (whole, some map[string]int) {
		whole, some = map[string]int{}, map[string]int{}
		for _, detail := range plan {
			words := strings.Fields(detail)
			switch {
			case len(words) < 2:
			case words[0] == "SCAN" && !strings.Contains(detail, "VIRTUAL TABLE") && !strings.Contains(detail, "CONSTANT ROW"), strings.HasSuffix(detail, "(view_gen=?)"):
				whole[words[1]]++
			case ofKind.MatchString(detail):
				some[words[1]]++
			}
		}
		return whole, some
	}
	// kind says what a plan reads that the intended one doesn't: everything, everything of one kind, or something else.
	kind := func(got, intended []string) string {
		if slices.Equal(got, intended) {
			return ""
		}
		whole, some := read(got)
		wholeIntended, someIntended := read(intended)
		for table, n := range whole {
			if n > wholeIntended[table] {
				return "WHOLE"
			}
		}
		for table, n := range some {
			if n+whole[table] > someIntended[table]+wholeIntended[table] {
				return "KIND"
			}
		}
		return "OTHER"
	}
	shapes := make([]string, 0, len(seen))
	for shape := range seen {
		shapes = append(shapes, shape)
	}
	slices.Sort(shapes)

	type state struct{ name, rows string }
	var states []state
	for _, line := range strings.Split(os.Getenv("PLAN_STATES"), "|") {
		name, rows, _ := strings.Cut(line, ":")
		states = append(states, state{name, rows})
	}
	// The intended plan is that of a new store with the statistics of a large project.
	intended := map[string][]string{}
	set(created, states[0].rows)
	unplanned := 0
	for _, shape := range shapes {
		if p, err := plan(created, seen[shape]); err == nil {
			intended[shape] = p
		} else {
			unplanned++
		}
	}
	short := func(text string, n int) string {
		if len(text) > n {
			return text[:n] + "..."
		}
		return text
	}
	type found struct {
		plan            string
		loaded, inBoth  []string // at which statistics: after a bulk load, and those where a new store has the same plan
		onlyInANewStore []string
	}
	worst := map[string]string{}
	plans := map[string][]*found{}
	note := func(shape, text string) *found {
		for _, f := range plans[shape] {
			if f.plan == text {
				return f
			}
		}
		f := &found{plan: text}
		plans[shape] = append(plans[shape], f)
		return f
	}
	rank := map[string]int{"": 0, "OTHER": 1, "KIND": 2, "WHOLE": 3}
	var totals []string
	for _, st := range states {
		set(created, st.rows)
		set(loaded, st.rows)
		count := map[string]int{}
		for shape := range intended {
			a, err := plan(created, seen[shape])
			must(err)
			b, err := plan(loaded, seen[shape])
			must(err)
			inA, inB := kind(a, intended[shape]), kind(b, intended[shape])
			count["new "+inA]++
			count["loaded "+inB]++
			if rank[inB] > rank[worst[shape]] {
				worst[shape] = inB
			}
			textA, textB := strings.Join(a, " | "), strings.Join(b, " | ")
			if inB != "" {
				f := note(shape, textB)
				f.loaded = append(f.loaded, st.name)
				if textA == textB {
					f.inBoth = append(f.inBoth, st.name)
				}
			}
			if inA != "" && textA != textB {
				f := note(shape, textA)
				f.onlyInANewStore = append(f.onlyInANewStore, st.name)
			}
		}
		totals = append(totals, fmt.Sprintf("PLAN TOTAL %s: after a bulk load %d read a whole table or generation, %d everything of a kind, %d differ otherwise; in a new store %d, %d, %d",
			st.name, count["loaded WHOLE"], count["loaded KIND"], count["loaded OTHER"], count["new WHOLE"], count["new KIND"], count["new OTHER"]))
	}
	fmt.Printf("PLAN LIST %d statements, %d can't be planned here\n", len(shapes), unplanned)
	for _, line := range totals {
		fmt.Println(line)
	}
	for _, want := range []string{"WHOLE", "KIND", "OTHER"} {
		n := 0
		for _, shape := range shapes {
			if worst[shape] != want {
				continue
			}
			n++
			from, text, _ := strings.Cut(shape, "\n")
			fmt.Printf("PLAN %s %d %s\n     intended: %s\n     statement: %s\n", want, n, from, short(strings.Join(intended[shape], " | "), 1100), short(text, 1200))
			for _, f := range plans[shape] {
				fmt.Printf("     plan: %s\n     loaded at: %s\n     new too at: %s\n     new only at: %s\n", short(f.plan, 1100), strings.Join(f.loaded, "; "), strings.Join(f.inBoth, "; "), strings.Join(f.onlyInANewStore, "; "))
			}
		}
	}
	fmt.Println("PLAN END")
}
GO
src="$(go env GOROOT)/src/database/sql/sql.go"
awk '{ print } /^func \(db \*DB\) (prepareDC|execDC|queryDC)\(/ { print "\tif StatementHook != nil {\n\t\tStatementHook(query)\n\t}"; n++ } END { print "\n// StatementHook sees every statement.\nvar StatementHook func(query string)"; exit n != 3 }' "$src" > "$work/sql.go" || { echo 'RESULT BAD  no place for the hook'; exit 1; }
printf '{"Replace": {"%s": "%s"}}\n' "$src" "$work/sql.go" > "$work/overlay.json"

# What was measured when the store held n edges, with the nodes measured at the same time or again after the large project came. The
# numbers of the edges are those the store keeps: with pull request 2802 it raises them (measuredKeyStat).
states() {
	python3 - "$1" <<'PY'
import sys
# The rows of real stores of a large project, one per layout.
if sys.argv[1] == 'texts':
    NODES = 'nodes_by_kind=622104 501 334;nodes_by_file=622104 24 13;nodes_by_generation=622104 1001 1;nodes_by_name=622104 3 1 1 1 1 1 1 1;nodes_by_repo=622104 1001 1001;nodes_by_repo_kind=622104 1001 501;nodes_by_repo_language_name=622104 1001 223 3 2;nodes_go_receiver_type=11812 501 19 3 2;nodes_stats_histogram=622104 1001 501 334 334'
else:
    NODES = 'nodes_by_kind=622090 501 334;nodes_by_file=622090 24 13;nodes_by_generation=622090 1001 1;nodes_by_name=622090 1001 1 1 1 1 1 1 1;nodes_by_repo=622090 1001 1001;nodes_by_repo_kind=622090 1001 401 223;nodes_by_repo_language_name=622090 1001 223 126 2;nodes_go_receiver_type=11812 501 19 3 2;nodes_stats_histogram=622090 1001 501 334 251'
def nodes(n):
    def cut(name, stat):
        most = max(n // 40, 1) if name == 'nodes_go_receiver_type' else max(n, 1)
        return name + '=' + ' '.join(str(min(int(x), most)) for x in stat.split())
    return ';'.join(cut(*row.split('=')) for row in NODES.split(';'))
def edges(n):
    generation = n if n <= 1000 else 1001
    source, line, kind = max(min(n // 4, 6), 1), max(min(n // 6, 2), 1), max(min(n // 6, 334), 1) # edges of one source, on one line, of one kind
    if sys.argv[1] == 'texts':
        return f'edges_by_from_line={n} {generation} {source} {line};edges_by_from_line_kind={n} {generation} {source} {line} {line};edges_by_generation={n} {generation} 1;edges_by_kind={n} {kind};edges_by_kind_generation={n} {kind} {kind}'
    up = lambda seen, least: max(seen, min(least, n // 2))
    g = up(generation, 1000000)
    return f'edges_by_from_line_kind={n} {g} {up(source, 50)} {up(line, 5)} {up(line, 4)} 1 1;edges_by_generation={n} {g};edges_by_kind={n} {g} {up(kind, 50000)}'
# Names of the states: large; 0- nothing measured; 0L no edges, the nodes of a large project; 0/n13 no edges, 13 nodes;
# 13s measured with 13 edges and as many nodes as belong to them; 13L the same edges and the nodes of a large project.
states = [f'large:{edges(1437462)};{NODES}', '0-:', f'0L:{NODES}'] + [f'0/n{n}:{nodes(n)}' for n in (1, 4, 100, 250, 2500, 25000)]
for n in (1, 2, 5, 13, 50, 120, 250, 400, 700, 1000, 2000, 3000, 5000, 10000, 30000, 100000, 300000, 1000000):
    states += [f'{n}s:{edges(n)};{nodes(n // 4)}', f'{n}L:{edges(n)};{NODES}']
print('|'.join(states))
PY
}
versions='next:23c7e0ade304c4ccd070d52d0b3dc96ca43d3e26:texts v06414:9c9e5c224a63a3d6104ede376fc38ddbf76a17e2:texts'
for v in $versions; do # one after the other, so that the driver is compiled once
	IFS=: read -r name side layout <<< "$v"
	git cat-file -e "$side" 2>/dev/null || git fetch -q origin "$side" || { echo "no commit $side"; exit 1; }
	git worktree add -q --detach "$work/$name" "$side" || exit 1
	cp "$work/plans_test.go" "$work/$name/$store/plans_test.go"
	sed -i 's/^\tcode := m\.Run()$/\tcode := m.Run()\n\tlistPlans()/' "$work/$name/$store/pristine_store_test.go"
	grep -q listPlans "$work/$name/$store/pristine_store_test.go" || { echo 'RESULT BAD  no place in TestMain'; exit 1; }
	(cd "$work/$name" && go test -overlay "$work/overlay.json" -c -o "$work/$name.test" "./$store") || { echo "RESULT BAD  $name doesn't compile"; exit 1; }
	echo "compiled $name after $SECONDS s"
done
pids=
for v in $versions; do
	IFS=: read -r name side layout <<< "$v"
	(cd "$work/$name/$store" && PLAN_STATES=$(states "$layout") PLAN_LAYOUT=$layout "$work/$name.test" -test.v -test.timeout 80m > "$work/$name.txt" 2>&1) &
	pids="$pids $!"
done
wait $pids
bad=0
for v in $versions; do
	IFS=: read -r name side layout <<< "$v"
	echo "=== $name $side"
	grep -E '^--- FAIL|^panic:|^FAIL|^PASS' "$work/$name.txt" | head -20
	awk '/^PLAN /{p=1; print; next} /^     (intended|statement|plan|loaded at|new too at|new only at): /{ if (p) print; next } {p=0}' "$work/$name.txt" | cut -c1-1300
	grep -q '^PLAN END' "$work/$name.txt" || { echo "RESULT BAD  no list for $name"; tail -30 "$work/$name.txt" | cut -c1-300; bad=1; }
done
[ $bad = 0 ] && echo "RESULT ok   the lists after $SECONDS s"
exit $bad
