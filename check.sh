#!/usr/bin/env bash
# Do reads over a file's incoming edges keep their index after the program has measured its index statistics again?
# v0.64.14 indexes one tree. Every version opens its own copy of that store (and converts it where it has to), and runs
# the same reads twice: with the statistics as they are after opening, and after the program's own refresh, which a
# running daemon does once a store has doubled. For the compact edges also with two other ways to keep statistics.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
release=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2
main=0a9b5970be5debdf7c5655038206b36eb132a5ae
next=382c257faca8adaa2fe3dafa314591159dc41f41
compact=02e29275bbd14174db88846918ee5b29c5513b46
work=${RUNNER_TEMP:-/tmp}/refresh
mkdir -p "$work"
git cat-file -e "$compact" 2>/dev/null || git fetch -q origin refs/pull/2802/head || exit 1
for c in $release $main $next $compact; do git cat-file -e "$c" 2>/dev/null || git fetch -q origin "$c" || { echo "no commit $c"; exit 1; }; done
git clone -q . "$work/repo" && git -C "$work/repo" checkout -q --detach $main || exit 1

cat > "$work/refresh_plans_test.go" <<'GO'
package store_sqlite

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func lines(t *testing.T, s *Store, query string, args ...any) (out []string) {
	t.Helper()
	rows, err := s.db.Query(query, args...)
	must(t, err)
	defer rows.Close()
	names, err := rows.Columns()
	must(t, err)
	for rows.Next() {
		values, into := make([]any, len(names)), make([]any, len(names))
		for i := range values {
			into[i] = &values[i]
		}
		must(t, rows.Scan(into...))
		out = append(out, strings.TrimSpace(fmt.Sprintln(values...)))
	}
	must(t, rows.Err())
	return out
}

func plan(t *testing.T, s *Store, name, query string, args ...any) {
	t.Helper()
	for _, line := range lines(t, s, "EXPLAIN QUERY PLAN "+query, args...) {
		if strings.Contains(line, " edges ") {
			fmt.Printf("  plan of %s: %s\n", name, strings.TrimLeft(line, "0123456789 "))
			return
		}
	}
	t.Errorf("%s: no plan over edges", name)
}

func openPlain(t *testing.T, file string) *Store {
	t.Helper()
	s, err := Open(file)
	must(t, err)
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	return s
}

func isCompact(t *testing.T, s *Store) bool {
	t.Helper()
	return len(lines(t, s, `SELECT 1 FROM pragma_table_xinfo('edges') WHERE name = 'from_key'`)) == 1
}

// refresh is what a running daemon does by itself once a store has doubled.
func refresh(t *testing.T, s *Store) {
	t.Helper()
	s.writeMu.Lock()
	err := s.refreshPlannerStatsLocked(context.Background())
	s.writeMu.Unlock()
	must(t, err)
}

func TestIncomingStatements(t *testing.T) {
	file := os.Getenv("INCOMING_STORE")
	if file == "" {
		t.Skip("no store")
	}
	start := time.Now()
	s := openPlain(t, file)
	fmt.Printf("opened after %.0f s\n", time.Since(start).Seconds())
	compact, answers := isCompact(t, s), map[string]string{}
	states := []string{"as after opening", "after the program's own refresh"}
	if compact {
		states = append(states, "fixed row for every index with one", "every index of the edges measured")
	}
	for _, state := range states {
		start := time.Now()
		switch state {
		case states[0]:
		case states[1]:
			refresh(t, s)
		case "fixed row for every index with one":
			for index, stat := range map[string]string{"edges_by_from_line_kind": "2000000 1000000 50 5 4 1 1", "edges_by_generation": "2000000 1000000", "edges_by_kind": "2000000 1000000 50000"} {
				_, err := s.writerDB.Exec(`UPDATE sqlite_stat1 SET stat = ? WHERE idx = ?`, stat, index)
				must(t, err)
			}
		default:
			_, err := s.writerDB.Exec(`PRAGMA analysis_limit = 1000; ANALYZE edges`)
			must(t, err)
		}
		took := time.Since(start).Seconds()
		must(t, s.Close())
		s = openPlain(t, file) // new connections read the rows
		fmt.Printf("== statistics %s (%.1f s); compact edges %v; edges %v\n", state, took, compact, lines(t, s, `SELECT count(*) FROM edges`))
		for _, row := range lines(t, s, `SELECT idx, stat FROM sqlite_stat1 WHERE tbl = 'edges' ORDER BY idx`) {
			fmt.Println("  ", row)
		}
		measureIncoming(t, s, compact, answers)
	}
	must(t, s.Close())
}

// TestIncomingPlanSmall needs no store: 3,000 functions that call each other, the plan before and after a refresh.
func TestIncomingPlanSmall(t *testing.T) {
	s := openPlain(t, filepath.Join(t.TempDir(), "small.sqlite"))
	defer s.Close()
	id := func(i int) string { return fmt.Sprintf("pkg/file%d.go::F%d", i%3000/20, i%3000) }
	var nodes []*graph.Node
	var edges []*graph.Edge
	for i := range 3000 {
		nodes = append(nodes, &graph.Node{ID: id(i), Kind: graph.KindFunction, Name: fmt.Sprintf("F%d", i), FilePath: fmt.Sprintf("pkg/file%d.go", i/20), Language: "go"})
		for k := range 5 {
			edges = append(edges, &graph.Edge{From: id(i), To: id(i*7 + k*13), Kind: graph.EdgeCalls, FilePath: fmt.Sprintf("pkg/file%d.go", i/20), Line: 10*i + k})
		}
	}
	s.AddBatch(nodes, edges)
	columns, target := `from_id, to_id, kind, file_path, line`, `to_id IN (?, ?, ?)`
	if isCompact(t, s) {
		columns, target = `(SELECT text FROM symbol_ids WHERE key = from_key), (SELECT text FROM symbol_ids WHERE key = to_key), kind, (SELECT text FROM edge_paths WHERE key = file_key), line`, `to_key IN (SELECT key FROM symbol_ids WHERE text IN (?, ?, ?))`
	}
	query := `SELECT ` + columns + ` FROM edges WHERE ` + target + ` AND view_gen = ?`
	plan(t, s, "a small store, new", query, id(1), id(2), id(3), 0)
	refresh(t, s)
	plan(t, s, "a small store, after a refresh", query, id(1), id(2), id(3), 0)
}

func measureIncoming(t *testing.T, s *Store, compact bool, answers map[string]string) {
	files := lines(t, s, `SELECT DISTINCT file_path FROM nodes WHERE view_gen = 0 AND file_path LIKE '%.go' ORDER BY file_path`)
	rand.New(rand.NewSource(2)).Shuffle(len(files), func(i, j int) { files[i], files[j] = files[j], files[i] })
	files = files[:60]
	keys := map[string][]string{}
	for _, name := range files {
		seen := map[string]bool{}
		for _, node := range s.GetFileNodes(name) {
			if node.Name == "" || !graph.IsReferenceableSymbol(node.Kind) {
				continue
			}
			for _, key := range graph.UnresolvedNameCandidateIDs(node) {
				if !seen[key] {
					seen[key] = true
					keys[name] = append(keys[name], key)
				}
			}
		}
	}
	columns, target, source := `from_id, to_id, kind, file_path, line`, `to_id IN (%s)`, `from_id NOT IN (%s)`
	if compact {
		columns = `(SELECT text FROM symbol_ids WHERE key = from_key), (SELECT text FROM symbol_ids WHERE key = to_key), kind, (SELECT text FROM edge_paths WHERE key = file_key), line`
		target, source = `to_key IN (SELECT key FROM symbol_ids WHERE text IN (%s))`, `from_key NOT IN (SELECT key FROM symbol_ids WHERE text IN (%s))`
	}
	nodes := `SELECT id FROM nodes WHERE file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?`
	read := func(named string, count int) string {
		return `SELECT ` + columns + ` FROM edges` + named + ` WHERE ` + fmt.Sprintf(target, inPlaceholders(count)) + ` AND view_gen = ?`
	}
	remove := func(named string) string {
		return `DELETE FROM edges` + named + ` WHERE ` + fmt.Sprintf(target, nodes) + ` AND view_gen = ? AND ` + fmt.Sprintf(source, nodes)
	}
	removed := func(query, name string) string {
		list, err := json.Marshal([]string{name})
		must(t, err)
		tx, err := s.writerDB.Begin()
		must(t, err)
		result, err := tx.Exec(query, string(list), 0, 0, string(list), 0)
		must(t, err)
		n, err := result.RowsAffected()
		must(t, err)
		must(t, tx.Rollback())
		return fmt.Sprint(n)
	}
	const named = ` INDEXED BY edges_by_to`
	for _, count := range []int{3, 100, 500, lookupChunkSize} {
		plan(t, s, fmt.Sprintf("references to %d names", count), read("", count), append(make([]any, count), 0)...)
	}
	plan(t, s, "removal", remove(""), `["a"]`, 0, 0, `["a"]`, 0)
	ids := map[string][]string{}
	for _, name := range files {
		for _, node := range s.GetFileNodes(name) {
			ids[name] = append(ids[name], node.ID)
		}
	}
	text := func(edges map[string][]*graph.Edge) string {
		var rows []string
		for _, of := range edges {
			for _, e := range of {
				rows = append(rows, fmt.Sprint(e.From, " ", e.To, " ", e.Kind, " ", e.FilePath, " ", e.Line))
			}
		}
		slices.Sort(rows)
		return strings.Join(rows, "\n")
	}
	for _, step := range []struct {
		name string
		run  func(name string) string
	}{
		{"references to the names", func(name string) string {
			var rows []string
			for _, edges := range s.GetInEdgeIdentitiesByNodeIDs(keys[name]) {
				for _, e := range edges {
					rows = append(rows, strings.TrimSpace(fmt.Sprintln(e.From, e.To, e.Kind, e.FilePath, e.Line)))
				}
			}
			slices.Sort(rows)
			return strings.Join(rows, "\n")
		}},
		{"references to the names, index named", func(name string) string {
			var rows []string
			for part := range slices.Chunk(keys[name], lookupChunkSize) {
				rows = append(rows, lines(t, s, read(named, len(part)), append(toAnyArgs(part), 0)...)...)
			}
			slices.Sort(rows)
			return strings.Join(rows, "\n")
		}},
		{"callers of each symbol, one by one", func(name string) string {
			edges := map[string][]*graph.Edge{}
			for _, id := range ids[name] {
				edges[id] = s.GetInEdges(id)
			}
			return text(edges)
		}},
		{"usages of the file's symbols at once", func(name string) string { return text(s.GetInEdgesByNodeIDs(ids[name])) }},
		{"outgoing edges of the symbols", func(name string) string { return text(s.GetOutEdgesByNodeIDs(ids[name])) }},
		{"number of usages of each symbol", func(name string) string { return fmt.Sprint(s.InDegreeForNodes(ids[name])) }},
		{"summary of the file", func(name string) string {
			var out, in string
			err := s.WithFileEditingContextReader(context.Background(), func(_ context.Context, rows graph.FileEditingContextRows) error {
				out, in = text(rows.GetOutEdgesByNodeIDs(ids[name])), text(rows.GetInEdgesByNodeIDs(ids[name]))
				return nil
			})
			if errors.Is(err, graph.ErrContractProjectionLimit) {
				return "over the row limit of the summary"
			}
			must(t, err)
			return out + "\n--\n" + in
		}},
		{"removal", func(name string) string { return removed(remove(""), name) }},
		{"removal, index named", func(name string) string { return removed(remove(named), name) }},
	} {
		var all []string
		var times []float64
		for _, name := range files {
			if len(keys[name]) == 0 {
				continue
			}
			var of []float64
			for i := range 4 {
				start := time.Now()
				answer := step.run(name)
				of = append(of, float64(time.Since(start).Microseconds())/1000)
				if i == 0 {
					all = append(all, answer)
				}
			}
			of = of[1:] // the first run reads the pages
			slices.Sort(of)
			times = append(times, of[1])
		}
		slices.Sort(times)
		sum := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(all, "\n"))))[:12]
		what := strings.TrimSuffix(step.name, ", index named")
		if had, ok := answers[what]; ok && had != sum {
			t.Errorf("%s: answer %s instead of %s", step.name, sum, had)
		}
		answers[what] = sum
		fmt.Printf("  %-38s ms per file: median %8.3f p95 %8.3f max %8.3f | %d files, answers %s\n", step.name, times[len(times)/2], times[len(times)*95/100], times[len(times)-1], len(times), sum)
	}
}
GO
gofmt -w "$work/refresh_plans_test.go"

run() { # <side> <command>: with folders of its own for each side
	local side=$1; shift
	env -i PATH="$PATH" HOME="$work/$side.home" XDG_CONFIG_HOME="$work/$side.home" XDG_CACHE_HOME="$work/$side.home" XDG_DATA_HOME="$work/$side.home" XDG_RUNTIME_DIR="$work/$side.home" TMPDIR="$work/$side.tmp" \
		GOCACHE="$(go env GOCACHE)" GOMODCACHE="$(go env GOMODCACHE)" GOPATH="$(go env GOPATH)" GORTEX_DAEMON_SOCKET="$work/$side.sock" GORTEX_DAEMON_PIDFILE="$work/$side.pid" GORTEX_DAEMON_LOGFILE="$work/$side.daemon.log" GORTEX_POTION_DOWNLOAD=0 "$@"
}
index() { # the side's own build indexes the same tree
	local side=$1 start=$SECONDS quiet=0 last=0 now pid
	mkdir -p "$work/$side.home" "$work/$side.tmp"
	run "$side" "$work/$side/gortex" daemon start --backend-path "$work/$side.sqlite" --http-addr 127.0.0.1:7701 > "$work/$side.out" 2>&1 &
	for _ in $(seq 120); do curl -fsS -m 3 -o /dev/null http://127.0.0.1:7701/v1/health 2>/dev/null && break; sleep 1; done
	pid=$(pgrep -f "daemon start --backend-path $work/$side.sqlite" | tail -1)
	(cd "$work/repo" && run "$side" "$work/$side/gortex" track --loading-wait 40m "$work/repo") > "$work/$side.track" 2>&1 || { tail -n 30 "$work/$side.track" "$work/$side.out"; return 1; }
	while [ $quiet -lt 20 ] && [ $((SECONDS - start)) -lt 2700 ]; do # until the daemon uses less than a fifth of a processor for 20 s
		sleep 1
		now=$(awk '{print $14 + $15}' "/proc/$pid/stat" 2>/dev/null) || break
		if [ $((now - last)) -gt 20 ] || pgrep -P "$pid" > /dev/null; then quiet=0; else quiet=$((quiet + 1)); fi
		last=$now
	done
	(cd "$work/repo" && run "$side" "$work/$side/gortex" daemon stop) > /dev/null 2>&1
	for _ in $(seq 120); do kill -0 "$pid" 2>/dev/null || break; sleep 1; done
	echo "$side: index built in $((SECONDS - start)) s, $(stat -c %s "$work/$side.sqlite") bytes"
}
bad=0
for side in release main next compact; do
	git worktree add -q --detach "$work/$side" "${!side}" || exit 1
	cp "$work/refresh_plans_test.go" "$work/$side/internal/graph/store_sqlite/"
	(cd "$work/$side" && go vet ./internal/graph/store_sqlite/ && go test -c -o refresh.test ./internal/graph/store_sqlite/) || { echo "RESULT BAD  $side does not build"; exit 1; }
	echo "=== $side, small store"
	(cd "$work/$side/internal/graph/store_sqlite" && "$work/$side/refresh.test" -test.count=1 -test.run '^TestIncomingPlanSmall$' 2>&1 | grep -E 'plan of|FAIL|_test.go') || bad=1
done
(cd "$work/release" && go build -o gortex ./cmd/gortex) || exit 1
index release || { echo "RESULT BAD  no index"; exit 1; }
mv "$work/release.sqlite" "$work/first.sqlite"; [ ! -s "$work/release.sqlite-wal" ] || mv "$work/release.sqlite-wal" "$work/first.sqlite-wal"
for side in release main next compact; do
	echo "=== $side ${!side}"; df -BG --output=avail "$work" | tail -1
	for f in "$work"/first.sqlite*; do cp "$f" "$work/copy.sqlite${f#"$work/first.sqlite"}"; done
	(cd "$work/$side/internal/graph/store_sqlite" && INCOMING_STORE="$work/copy.sqlite" timeout 40m "$work/$side/refresh.test" -test.timeout 39m -test.count=1 -test.v -test.run '^TestIncomingStatements$' 2>&1 | grep -vE '^(=== |[0-9]{4}/)'; exit "${PIPESTATUS[0]}")
	if [ $? = 0 ]; then echo "RESULT ok   $side"; else echo "RESULT BAD  $side"; bad=1; fi
	rm -f "$work"/copy.sqlite*
done
exit $bad
