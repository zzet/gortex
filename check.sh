#!/usr/bin/env bash
# SQLite chooses an index by statistics that the store measures from time to time. When a small project is indexed first and a large
# one after it, the statistics of the small one stay for a while. Which statements then read a whole table or a whole generation,
# although they don't with the statistics of the large store?
# SQLite takes the number of rows of a table from the last row that sqlite_stat1 holds for it, and that is an index measured while the
# store was small. So every statement is planned three times for each state of the statistics: as it is, and with one more row that is
# the last one and says how many edges the table holds: at least 100,000 or at least 2,000,000, or as many as were measured, if more.
# Every statement on edges that the tests of the store package run is collected, with a hook in a copy of database/sql.
# Printed are: every statement whose plan differs with and without the row, sorted into worse (it reads a whole table or generation
# only with the row), other and better, and what still reads a whole table with the row. Plans only, no times.
# Part 1: the next version with pull request 2802. Part 2: the same, and the statements of a save name their index. Part 3: the next
# version without 2802. Part 4: v0.64.14.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
case "${PART:-1}" in
1) side=edd433cb06f3dcbc8f687133d8fd4137b6c8ccaf layout=keys ;;
2) side=6b4e3e317da74bb296f2b34db889ec5449b37bdc layout=keys ;;
3) side=23c7e0ade304c4ccd070d52d0b3dc96ca43d3e26 layout=texts ;;
*) side=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2 layout=texts ;;
esac
git cat-file -e "$side" 2>/dev/null || git fetch -q origin "$side" || { echo "no commit $side"; exit 1; }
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
		if !strings.Contains(query, "edges") || !strings.Contains(upper, "WHERE") && !strings.Contains(upper, " ON ") || strings.Contains(upper, "CREATE ") || strings.HasPrefix(strings.TrimSpace(upper), "EXPLAIN") {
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
	s, err := Open(filepath.Join(dir, "plans.sqlite"))
	must(err)
	defer s.Close()
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	for _, q := range tempMakes {
		_, _ = s.writerDB.Exec(q)
	}
	run := func(q string, args ...any) {
		_, err := s.writerDB.Exec(q, args...)
		must(err)
	}
	texts := func(q string, args ...any) []string {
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
	run(`ANALYZE sqlite_schema`)
	fresh := texts(`SELECT tbl || ' ' || idx || '=' || stat FROM sqlite_stat1 WHERE idx IS NOT NULL ORDER BY rowid`)
	indexes := texts(`SELECT name FROM sqlite_schema WHERE type = 'index'`)
	fmt.Printf("PLAN fresh store: %s\n", strings.Join(fresh, "; "))

	// set writes what a new store holds, then what was measured since, then the row of the table.
	set := func(measured string, tableRows int) {
		run(`DELETE FROM sqlite_stat1`)
		for _, row := range fresh {
			name, stat, _ := strings.Cut(row, "=")
			table, index, _ := strings.Cut(name, " ")
			run(`INSERT INTO sqlite_stat1 (tbl, idx, stat) VALUES (?, ?, ?)`, table, index, stat)
		}
		for _, row := range strings.Split(measured, ";") {
			index, stat, _ := strings.Cut(row, "=")
			if !slices.Contains(indexes, index) {
				continue
			}
			table, _, _ := strings.Cut(index, "_")
			run(`DELETE FROM sqlite_stat1 WHERE idx = ?`, index)
			run(`INSERT INTO sqlite_stat1 (tbl, idx, stat) VALUES (?, ?, ?)`, table, index, stat)
		}
		if tableRows > 0 {
			run(`INSERT INTO sqlite_stat1 (tbl, idx, stat) VALUES ('edges', NULL, ?)`, fmt.Sprint(tableRows))
		}
		run(`ANALYZE sqlite_schema`)
	}
	number := regexp.MustCompile(`(SUBQUERY|MATERIALIZE|CO-ROUTINE) \d+`)
	plan := func(q string) ([]string, error) {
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
	whole := func(detail string) bool {
		if strings.HasPrefix(detail, "SCAN ") {
			return !strings.Contains(detail, "VIRTUAL TABLE") && !strings.Contains(detail, "CONSTANT ROW")
		}
		return strings.HasSuffix(detail, "(view_gen=?)")
	}
	shapes := make([]string, 0, len(seen))
	for shape := range seen {
		shapes = append(shapes, shape)
	}
	slices.Sort(shapes)

	type state struct {
		name, rows string
		edges      int
	}
	var states []state
	for _, line := range strings.Split(os.Getenv("PLAN_STATES"), "|") {
		name, rows, _ := strings.Cut(line, ":")
		edges := 0
		_, _ = fmt.Sscan(name, &edges)
		states = append(states, state{name, rows, edges})
	}
	large := map[string][]string{}
	set(states[0].rows, 0)
	unplanned := 0
	for _, shape := range shapes {
		if p, err := plan(seen[shape]); err == nil {
			large[shape] = p
		} else {
			unplanned++
		}
	}
	walks := func(shape string, plan []string) []string {
		var out []string
		for _, detail := range plan {
			if whole(detail) && !slices.Contains(large[shape], detail) {
				out = append(out, detail)
			}
		}
		return out
	}
	type difference struct{ kind, shape, without, with string }
	where := map[difference][]string{}
	still := map[string][]string{}
	stillWalks := map[string][]string{}
	var totals []string
	for _, st := range states {
		set(st.rows, 0)
		bare := map[string][]string{}
		slow := 0
		for shape := range large {
			p, err := plan(seen[shape])
			must(err)
			bare[shape] = p
			if len(walks(shape, p)) > 0 {
				slow++
			}
		}
		total := fmt.Sprintf("PLAN TOTAL %s: %d statements read a whole table or generation", st.name, slow)
		for _, least := range []int{100000, 2000000} {
			set(st.rows, max(least, st.edges))
			count := map[string]int{}
			for shape := range large {
				p, err := plan(seen[shape])
				must(err)
				before, after := walks(shape, bare[shape]), walks(shape, p)
				label := fmt.Sprintf("%s, row %d", st.name, least)
				if len(after) > 0 {
					count["still"]++
					still[shape] = append(still[shape], label)
					if w := strings.Join(after, " | "); !slices.Contains(stillWalks[shape], w) {
						stillWalks[shape] = append(stillWalks[shape], w)
					}
				}
				if slices.Equal(p, bare[shape]) {
					continue
				}
				kind := "other"
				if slices.ContainsFunc(after, func(d string) bool { return !slices.Contains(before, d) }) {
					kind = "worse"
				} else if len(before) > len(after) {
					kind = "better"
				}
				count[kind]++
				d := difference{kind, shape, strings.Join(bare[shape], " | "), strings.Join(p, " | ")}
				where[d] = append(where[d], label)
			}
			total += fmt.Sprintf("; with the row of at least %d: %d still do, plans that differ: %d worse, %d other, %d better", least, count["still"], count["worse"], count["other"], count["better"])
		}
		totals = append(totals, total)
	}
	short := func(text string, n int) string { return text[:min(len(text), n)] }
	keys := make([]difference, 0, len(where))
	for d := range where {
		keys = append(keys, d)
	}
	slices.SortFunc(keys, func(a, b difference) int {
		return strings.Compare(a.kind+a.shape+a.without+a.with, b.kind+b.shape+b.without+b.with)
	})
	for _, kind := range []string{"worse", "other", "better"} {
		n := 0
		for _, d := range keys {
			if d.kind != kind {
				continue
			}
			n++
			from, text, _ := strings.Cut(d.shape, "\n")
			fmt.Printf("PLAN %s %d %s\n     at: %s\n     without: %s\n     with: %s\n     statement: %s\n", strings.ToUpper(kind), n, from, strings.Join(where[d], "; "), short(d.without, 1100), short(d.with, 1100), short(text, 420))
		}
	}
	n := 0
	for _, shape := range shapes {
		if len(still[shape]) > 0 {
			n++
			from, text, _ := strings.Cut(shape, "\n")
			fmt.Printf("PLAN STILL %d %s\n     at: %s\n     walks: %s\n     statement: %s\n", n, from, strings.Join(still[shape], "; "), short(strings.Join(stillWalks[shape], " || "), 700), short(text, 420))
		}
	}
	for _, total := range totals {
		fmt.Println(total)
	}
	fmt.Printf("PLAN END %d statements on edges, %d not planned\n", len(shapes), unplanned)
}
GO
src="$(go env GOROOT)/src/database/sql/sql.go"
awk '{ print } /^func \(db \*DB\) (prepareDC|execDC|queryDC)\(/ { print "\tif StatementHook != nil {\n\t\tStatementHook(query)\n\t}"; n++ } END { print "\n// StatementHook sees every statement.\nvar StatementHook func(query string)"; exit n != 3 }' "$src" > "$work/sql.go" || { echo 'RESULT BAD  no place for the hook'; exit 1; }
printf '{"Replace": {"%s": "%s"}}\n' "$src" "$work/sql.go" > "$work/overlay.json"

# What was measured when the store held n edges, with the nodes measured at the same time or again after the large project came. The
# numbers of the edges are those the store keeps: with pull request 2802 it raises them (measuredKeyStat).
PLAN_STATES=$(python3 - "$layout" <<'PY'
import sys
LARGE = 2670445
NODES = 'nodes_by_kind=1466778 1001 201;nodes_by_file=1466778 69 69;nodes_by_generation=1466778 1001 1;nodes_by_name=1466778 1001 3 2 1 1 1 1 1;nodes_by_repo=1466778 1001 1001;nodes_by_repo_language_name=1466776 1001 167 167 3'
def nodes(n):
    return ';'.join(name + '=' + ' '.join(str(min(int(x), max(n, 1))) for x in stat.split()) for name, stat in (row.split('=') for row in NODES.split(';')))
def edges(n):
    generation = n if n <= 1000 else 1001
    source, line, kind = min(n // 4, 19), min(n // 6, 4), min(n // 6, 501) # edges of one source, on one line, of one kind
    if sys.argv[1] == 'texts':
        return f'edges_by_from_line={n} {generation} {source} {line};edges_by_from_line_kind={n} {generation} {source} {line} {line};edges_by_generation={n} {generation} 1;edges_by_kind={n} {kind};edges_by_kind_generation={n} {kind} {kind}'
    up = lambda seen, least: max(seen, min(least, n // 2))
    g = up(generation, 1000000)
    return f'edges_by_from_line_kind={n} {g} {up(source, 50)} {up(line, 5)} {up(line, 4)} 1 1;edges_by_generation={n} {g};edges_by_kind={n} {g} {up(kind, 50000)}'
states = [f'{LARGE} edges, large nodes:{edges(LARGE)};{NODES}', '0 edges, nothing measured:', f'0 edges, large nodes:{NODES}']
for n in (13, 120, 400, 1000, 2000, 3000, 10000, 30000, 100000, 300000, 1000000):
    states += [f'{n} edges, small nodes:{edges(n)};{nodes(n // 4)}', f'{n} edges, large nodes:{edges(n)};{NODES}']
print('|'.join(states))
PY
)
export PLAN_STATES
echo "$PLAN_STATES" | tr '|' '\n' | cut -c1-520
git worktree add -q --detach "$work/side" "$side" || exit 1
cp "$work/plans_test.go" "$work/side/$store/plans_test.go"
sed -i 's/^\tcode := m\.Run()$/\tcode := m.Run()\n\tlistPlans()/' "$work/side/$store/pristine_store_test.go"
grep -q listPlans "$work/side/$store/pristine_store_test.go" || { echo 'RESULT BAD  no place in TestMain'; exit 1; }
(cd "$work/side" && go test -overlay "$work/overlay.json" -count=1 -v -timeout 60m ./$store > "$work/side.txt" 2>&1)
grep -E '^--- FAIL|^panic:|^FAIL|^ok ' "$work/side.txt" | head -20
grep -A5 '^PLAN ' "$work/side.txt" | grep -E '^PLAN |^     ' | cut -c1-1300
grep -q '^PLAN END' "$work/side.txt" || { echo 'RESULT BAD  no list'; tail -30 "$work/side.txt" | cut -c1-300; exit 1; }
echo "RESULT ok   the list for $(git log -1 --format=%h "$side")"
