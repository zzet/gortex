#!/usr/bin/env bash
# The merge of pull request 2802 (whole numbers instead of texts in the edges) with the next version.
# Part 1: it builds, vet, vet for Windows, lint, and the tests of the graph packages without the race detector.
# Part 2: the store's tests as CI runs them.
# Part 3: the plan of every statement in the files that both sides had changed, before the merge (the next version) and after it,
# with the index statistics of a large store, and with those of a store of 120 edges where they lead to another plan.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
before=1ebdfd9cabaef6fab1b1de1d1efa5659866be953
ours=$(git rev-parse HEAD^)
git cat-file -e "$before" 2>/dev/null || git fetch -q origin "$before" || { echo "no commit $before"; exit 1; }
git log -1 --format='tested commit %H %s' "$ours"
work=${RUNNER_TEMP:-/tmp}/merge
mkdir -p "$work"
store=internal/graph/store_sqlite
bad=0

if [ "${PART:-1}" = 1 ]; then
	check() { # <name> <lines to show> <command>
		local name=$1 show=$2; shift 2
		if "$@" > "$work/out.txt" 2>&1; then echo "RESULT ok   $name"; else echo "RESULT BAD  $name"; grep -vE '^ok |no test files' "$work/out.txt" | head -n "$show" | cut -c1-600; bad=1; fi
	}
	check 'build' 60 go build ./...
	[ $bad = 0 ] || exit 1
	check 'vet' 60 go vet ./...
	check 'vet for Windows' 30 env CGO_ENABLED=0 GOOS=windows go vet ./$store
	check 'format' 20 bash -c '[ -z "$(gofmt -l internal/graph internal/indexer | tee /dev/stderr)" ]'
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 && check 'lint' 60 "$(go env GOPATH)/bin/golangci-lint" run --timeout=30m ./internal/graph/... ./internal/indexer/...
	go test -count=1 -timeout 45m ./internal/graph/... > "$work/test.txt" 2>&1 && echo 'RESULT ok   tests of the graph packages' || {
		echo 'RESULT BAD  tests of the graph packages'; bad=1
		grep -E '^\s*--- FAIL|^panic|^FAIL' "$work/test.txt" | sort | uniq -c | head -60
		grep -vE 'store_sqlite: |"level":"(debug|info)"|^ok ' "$work/test.txt" | grep -B 25 -A 6 -- '--- FAIL' | cut -c1-700 | tail -n 300
	}
	exit $bad
fi

if [ "${PART:-1}" = 2 ]; then
	TEST_RACE=true GORTEX_TEST_DEEP=1 go run ./scripts/ci-test --partition store > "$work/test.txt" 2>&1
	code=$?
	grep -vE 'store_sqlite: |^=== (RUN|PAUSE|CONT)|"level":"(debug|info)"' "$work/test.txt" | grep -B 40 -A 6 -- '--- FAIL' | cut -c1-700 | tail -n 400
	if [ $code = 0 ]; then echo "RESULT ok   store, $(grep -c -- '--- PASS' "$work/test.txt") tests"
	else echo "RESULT BAD  store: $(grep -oE -- '--- FAIL: [^ ]+' "$work/test.txt" | sort -u | cut -c11- | tr '\n' ' ')"; tail -n 40 "$work/test.txt" | cut -c1-400; fi
	exit $code
fi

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

// listPlans plans every statement twice in an empty store of the same schema.
func listPlans() {
	sql.StatementHook = nil
	dir, err := os.MkdirTemp("", "plans")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	s, err := Open(filepath.Join(dir, "plans.sqlite"))
	if err != nil {
		panic(err)
	}
	defer s.Close()
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	for _, q := range tempMakes {
		_, _ = s.writerDB.Exec(q)
	}
	set := func(rows string) {
		_, _ = s.writerDB.Exec(`ANALYZE sqlite_schema`)
		for _, row := range strings.Split(rows, ";") {
			index, stat, _ := strings.Cut(row, "=")
			table, _, _ := strings.Cut(index, "_")
			if _, err := s.writerDB.Exec(`DELETE FROM sqlite_stat1 WHERE idx = ?`, index); err != nil {
				panic(err)
			}
			if _, err := s.writerDB.Exec(`INSERT INTO sqlite_stat1 (tbl, idx, stat) VALUES (?, ?, ?)`, table, index, stat); err != nil {
				panic(err)
			}
		}
		if _, err := s.writerDB.Exec(`ANALYZE sqlite_schema`); err != nil {
			panic(err)
		}
	}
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
			out = append(out, detail)
		}
		return out, rows.Err()
	}
	shapes := make([]string, 0, len(seen))
	for shape := range seen {
		shapes = append(shapes, shape)
	}
	slices.Sort(shapes)
	nodes := ";nodes_by_file=1466778 69 69;nodes_by_generation=1466778 1001 1;nodes_by_kind=1466778 1001 201;nodes_by_name=1466778 1001 3 2 1 1 1 1 1;nodes_by_repo=1466778 1001 1001;nodes_by_repo_language_name=1466776 1001 167 167 3"
	large := map[string][]string{}
	set(os.Getenv("PLAN_LARGE") + nodes)
	unplanned := 0
	for _, shape := range shapes {
		p, err := plan(seen[shape])
		if err != nil {
			unplanned++
			fmt.Printf("PLAN none: %s: %v\n", strings.ReplaceAll(shape[:min(len(shape), 260)], "\n", ": "), err)
			continue
		}
		large[shape] = p
	}
	set(os.Getenv("PLAN_SMALL") + nodes)
	small := map[string][]string{}
	for shape := range large {
		p, err := plan(seen[shape])
		if err != nil {
			panic(err)
		}
		small[shape] = p
	}
	files := regexp.MustCompile(os.Getenv("PLAN_FILES"))
	listed := 0
	for _, shape := range shapes {
		where, text, _ := strings.Cut(shape, "\n")
		if _, ok := large[shape]; !ok || !files.MatchString(where) {
			continue
		}
		listed++
		fmt.Printf("PLAN %s\n     statement: %s\n     large store: %s\n", where, text[:min(len(text), 900)], strings.Join(large[shape], " | "))
		if !slices.Equal(large[shape], small[shape]) {
			fmt.Printf("     small store: %s\n", strings.Join(small[shape], " | "))
		}
	}
	fmt.Printf("PLAN LIST %d statements seen, %d not planned, %d of the ported files\n", len(shapes), unplanned, listed)
}

GO
src="$(go env GOROOT)/src/database/sql/sql.go"
awk '{ print } /^func \(db \*DB\) (prepareDC|execDC|queryDC)\(/ { print "\tif StatementHook != nil {\n\t\tStatementHook(query)\n\t}"; n++ } END { print "\n// StatementHook sees every statement.\nvar StatementHook func(query string)"; exit n != 3 }' "$src" > "$work/sql.go" || { echo 'RESULT BAD  no place for the hook'; exit 1; }
printf '{"Replace": {"%s": "%s"}}\n' "$src" "$work/sql.go" > "$work/overlay.json"
export PLAN_FILES='(^|< )(reach_coupling|file_batch_evict|file_replace_evict|unresolved_pages|analysis_projection|dataflow_batch|scoped_projection|payload_generation_copy)\.go '
for side in before ours; do
	git worktree add -q --detach "$work/$side" "${!side}" || exit 1
	cp "$work/plans_test.go" "$work/$side/$store/plans_test.go"
	sed -i 's/^\tcode := m\.Run()$/\tcode := m.Run()\n\tlistPlans()/' "$work/$side/$store/pristine_store_test.go"
	grep -q listPlans "$work/$side/$store/pristine_store_test.go" || { echo "RESULT BAD  no place in TestMain, $side"; exit 1; }
	if [ $side = ours ]; then
		export PLAN_LARGE='edges_by_from_line_kind=2670445 1000000 50 5 4 1 1;edges_by_generation=2670445 1000000;edges_by_kind=2670445 1000000 50000'
		export PLAN_SMALL='edges_by_from_line_kind=120 120 50 5 4 1 1;edges_by_generation=120 120;edges_by_kind=120 120 120'
	else
		export PLAN_LARGE='edges_by_from_line=2670445 1001 19 4;edges_by_from_line_kind=2670445 1001 19 4 4;edges_by_generation=2670445 1001 1;edges_by_kind=2670445 501;edges_by_kind_generation=2670445 501 501'
		export PLAN_SMALL='edges_by_from_line=120 120 50 5;edges_by_from_line_kind=120 120 50 5 4;edges_by_generation=120 120 1;edges_by_kind=120 120;edges_by_kind_generation=120 120 120'
	fi
	echo "=== $side ${!side}"
	(cd "$work/$side" && go test -overlay "$work/overlay.json" -count=1 -v -timeout 50m ./$store > "$work/$side.txt" 2>&1)
	grep -E '^--- FAIL|^panic:|^FAIL|^ok ' "$work/$side.txt" | head -20
	grep -A3 '^PLAN ' "$work/$side.txt" | grep -E '^PLAN |^     ' | cut -c1-1800
	grep -q '^PLAN LIST ' "$work/$side.txt" || { echo "RESULT BAD  no list for $side"; tail -30 "$work/$side.txt" | cut -c1-300; bad=1; }
done
[ $bad = 0 ] && echo 'RESULT ok   both lists'
exit $bad
