#!/usr/bin/env bash
# The two reads behind the hotspot ranking (EdgeAdjacencyForKinds, CommunityCrossingsByKind) with and without
# the compact edges of pull request 2802: query plans, times, and what a write-ahead log in use does to them.
# Both sides index the same tree on the same machine. Then two ordinary reads (the callers of a symbol, the usages of
# a name), also on a third side "plain": the pull request without the ifnull around the texts of an edge.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
before=0a9b5970be5debdf7c5655038206b36eb132a5ae
after=02e29275bbd14174db88846918ee5b29c5513b46
work=${RUNNER_TEMP:-/tmp}/hotspot
mkdir -p "$work"
git cat-file -e "$after" 2>/dev/null || git fetch -q origin refs/pull/2802/head || exit 1
git clone -q . "$work/repo" && git -C "$work/repo" checkout -q --detach $before || exit 1

cat > "$work/hotspot_reads_test.go" <<'GO'
package store_sqlite

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path"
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

func anys[T ~string](values []T) (out []any) {
	for _, v := range values {
		out = append(out, string(v))
	}
	return out
}

// eachRow calls row for every result; row scans it with the function it gets.
func eachRow(t *testing.T, s *Store, query string, args []any, row func(scan func(...any) error) error) {
	t.Helper()
	rows, err := s.db.Query(query, args...)
	must(t, err)
	defer rows.Close()
	for rows.Next() {
		must(t, row(rows.Scan))
	}
	must(t, rows.Err())
}

// The same pairs, but the edges are read as numbers and the ids once per node.
func adjacencyByKeys(t *testing.T, s *Store, edgeKinds []graph.EdgeKind, nodeKinds []graph.NodeKind, yield func(from, to string)) {
	ids := map[int64]string{}
	eachRow(t, s, `SELECT d.key, n.id FROM nodes AS n CROSS JOIN symbol_ids AS d ON d.text = n.id WHERE n.kind IN (`+inPlaceholders(len(nodeKinds))+`) AND n.view_gen = ?`,
		append(anys(nodeKinds), s.viewGen), func(scan func(...any) error) error {
			var key int64
			var id string
			err := scan(&key, &id)
			ids[key] = id
			return err
		})
	eachRow(t, s, `SELECT from_key, to_key FROM edges WHERE kind IN (`+inPlaceholders(len(edgeKinds))+`) AND view_gen = ?`,
		append(anys(edgeKinds), s.viewGen), func(scan func(...any) error) error {
			var from, to int64
			if err := scan(&from, &to); err != nil {
				return err
			}
			if a, ok := ids[from]; ok {
				if b, ok := ids[to]; ok {
					yield(a, b)
				}
			}
			return nil
		})
}

// The same counts, but every id of the map is looked up once and the edges are read as numbers.
func crossingsByKeys(t *testing.T, s *Store, edgeKinds []graph.EdgeKind, community map[string]string) map[string]int {
	type member struct{ id, community string }
	members := make(map[int64]member, len(community))
	ids := make([]string, 0, len(community))
	for id := range community {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for part := range slices.Chunk(ids, 1000) {
		list, err := json.Marshal(part)
		must(t, err)
		eachRow(t, s, `SELECT key, text FROM symbol_ids WHERE text IN (SELECT value FROM json_each(?))`, []any{string(list)}, func(scan func(...any) error) error {
			var key int64
			var id string
			err := scan(&key, &id)
			members[key] = member{id, community[id]}
			return err
		})
	}
	counts := map[string]int{}
	eachRow(t, s, `SELECT from_key, to_key FROM edges WHERE kind IN (`+inPlaceholders(len(edgeKinds))+`) AND view_gen = ?`,
		append(anys(edgeKinds), s.viewGen), func(scan func(...any) error) error {
			var from, to int64
			if err := scan(&from, &to); err != nil {
				return err
			}
			if a, ok := members[from]; ok {
				if b, ok := members[to]; ok && a.community != b.community {
					counts[a.id]++
				}
			}
			return nil
		})
	return counts
}

// logState reads the write-ahead log and returns its frames, the pages they belong to, and how many entries of the
// log's index a reader visits on average to find out that a page is not in the log (SQLite's walFindFrame: one
// table of 8192 entries for 4096 frames, the page number times 383 as the first place, then the next free one).
func logState(t *testing.T, file string, pages int) (frames, distinct int, visited float64) {
	f, err := os.Open(file)
	must(t, err)
	defer f.Close()
	info, err := f.Stat()
	must(t, err)
	seen := map[uint32]bool{}
	var tables [][8192]uint32
	head := make([]byte, 4)
	for at := int64(32); at+24+4096 <= info.Size(); at += 24 + 4096 {
		_, err := f.ReadAt(head, at)
		must(t, err)
		page := binary.BigEndian.Uint32(head)
		if frames == 0 || (frames >= 4062 && (frames-4062)%4096 == 0) {
			tables = append(tables, [8192]uint32{})
		}
		table := &tables[len(tables)-1]
		place := page * 383 % 8192
		for table[place] != 0 {
			place = (place + 1) % 8192
		}
		table[place] = page
		seen[page] = true
		frames++
	}
	random, looked := rand.New(rand.NewSource(1)), 0
	for looked < 5000 && pages > 0 && len(tables) > 0 {
		looked++
		page := uint32(random.Intn(pages) + 1)
		if seen[page] {
			continue // found early: counted as nothing, so the number is a lower limit
		}
		for i := range tables {
			for place := page * 383 % 8192; tables[i][place] != 0; place = (place + 1) % 8192 {
				visited++
			}
			visited++
		}
	}
	return frames, len(seen), visited / float64(max(looked, 1))
}

// TestOrdinaryReads times the callers of one symbol and the usages of one name, each for 300 symbols.
func TestOrdinaryReads(t *testing.T) {
	file := os.Getenv("HOTSPOT_STORE")
	if file == "" {
		t.Skip("no store")
	}
	s, err := Open(file)
	must(t, err)
	t.Cleanup(func() { _ = s.Close() })
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	ids := s.NodeIDsByKinds([]graph.NodeKind{graph.KindFunction, graph.KindMethod})
	slices.Sort(ids)
	rand.New(rand.NewSource(3)).Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
	ids = ids[:300]
	name := func(id string) string {
		_, symbol, _ := strings.Cut(id, "::")
		return symbol[strings.LastIndex(symbol, ".")+1:]
	}
	for _, read := range []struct {
		name string
		run  func(id string) int
	}{
		{"callers of a symbol", func(id string) int { return len(s.GetInEdges(id)) }},
		{"usages of a name", func(id string) (n int) {
			var same []string
			for _, node := range s.FindNodesByName(name(id)) {
				same = append(same, node.ID)
			}
			for _, edges := range s.GetInEdgesByNodeIDs(same) {
				n += len(edges)
			}
			return n
		}},
	} {
		var medians []float64
		rows := 0
		for _, id := range ids {
			var times []float64
			for range 12 {
				start := time.Now()
				n := read.run(id)
				times = append(times, float64(time.Since(start).Nanoseconds())/1e6)
				if len(times) == 1 {
					rows += n
				}
			}
			times = times[2:]
			slices.Sort(times)
			medians = append(medians, times[len(times)/2])
		}
		sum := 0.0
		for _, m := range medians {
			sum += m
		}
		slices.Sort(medians)
		fmt.Printf("  %-20s %8d edges | ms per read: median %7.3f p95 %8.3f | all 300 together %9.1f\n", read.name, rows, medians[150], medians[285], sum)
	}
}

func TestHotspotReads(t *testing.T) {
	file := os.Getenv("HOTSPOT_STORE")
	if file == "" {
		t.Skip("no store")
	}
	s, err := Open(file)
	must(t, err)
	t.Cleanup(func() { _ = s.Close() })
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	one := func(query string, args ...any) (n int) {
		must(t, s.db.QueryRow(query, args...).Scan(&n))
		return n
	}
	compact := one(`SELECT count(*) FROM pragma_table_xinfo('edges') WHERE name = 'from_key'`) == 1
	edgeKinds := []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences}
	nodeKinds := []graph.NodeKind{graph.KindFunction, graph.KindMethod}
	community := map[string]string{} // the directory of a symbol stands for its community
	for _, id := range s.NodeIDsByKinds([]graph.NodeKind{graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface, graph.KindVariable, graph.KindField}) {
		community[id] = path.Dir(strings.SplitN(id, "::", 2)[0])
	}
	pages := one(`PRAGMA page_count`)
	fmt.Printf("compact edges %v: %d edges, %d nodes, %d pages, %d ids in the map\n", compact, one(`SELECT count(*) FROM edges`), one(`SELECT count(*) FROM nodes`), pages, len(community))

	explain := func(name, query string, args ...any) {
		fmt.Println("plan:", name)
		eachRow(t, s, "EXPLAIN QUERY PLAN "+query, args, func(scan func(...any) error) error {
			var id, parent, unused int
			var detail string
			err := scan(&id, &parent, &unused, &detail)
			fmt.Println("   ", detail)
			return err
		})
	}
	if compact {
		explain("pairs", `SELECT nf.id, nt.id FROM edges e
			CROSS JOIN nodes nf ON nf.id = (SELECT text FROM symbol_ids WHERE key = e.from_key) AND nf.view_gen = e.view_gen
			CROSS JOIN nodes nt ON nt.id = (SELECT text FROM symbol_ids WHERE key = e.to_key) AND nt.view_gen = e.view_gen
			WHERE e.kind IN (?,?) AND nf.kind IN (?,?) AND nt.kind IN (?,?) AND e.view_gen = ?`, "calls", "references", "function", "method", "function", "method", 0)
		explain("crossings", `SELECT (SELECT text FROM symbol_ids WHERE key = from_key), (SELECT text FROM symbol_ids WHERE key = to_key) FROM edges WHERE kind IN (?,?) AND view_gen = ?`, "calls", "references", 0)
		explain("numbers first, the ids", `SELECT d.key, n.id FROM nodes AS n CROSS JOIN symbol_ids AS d ON d.text = n.id WHERE n.kind IN (?,?) AND n.view_gen = ?`, "function", "method", 0)
		explain("numbers first, the edges", `SELECT from_key, to_key FROM edges WHERE kind IN (?,?) AND view_gen = ?`, "calls", "references", 0)
	} else {
		explain("pairs", `SELECT e.from_id, e.to_id FROM edges e JOIN nodes nf ON e.from_id = nf.id AND nf.view_gen = e.view_gen JOIN nodes nt ON e.to_id = nt.id AND nt.view_gen = e.view_gen
			WHERE e.kind IN (?,?) AND nf.kind IN (?,?) AND nt.kind IN (?,?) AND e.view_gen = ?`, "calls", "references", "function", "method", "function", "method", 0)
		explain("crossings", `SELECT from_id, to_id FROM edges WHERE kind IN (?,?) AND view_gen = ?`, "calls", "references", 0)
	}

	type read struct {
		name string
		run  func() []string
	}
	counted := func(m map[string]int) (out []string) {
		for id, n := range m {
			out = append(out, fmt.Sprint(id, " ", n))
		}
		return out
	}
	reads := []read{
		{"pairs", func() (out []string) {
			for pair := range s.EdgeAdjacencyForKinds(edgeKinds, nodeKinds) {
				out = append(out, pair[0]+" "+pair[1])
			}
			return out
		}},
		{"crossings", func() []string { return counted(s.CommunityCrossingsByKind(edgeKinds, community)) }},
	}
	if compact {
		reads = append(reads,
			read{"pairs, numbers first", func() (out []string) {
				adjacencyByKeys(t, s, edgeKinds, nodeKinds, func(from, to string) { out = append(out, from+" "+to) })
				return out
			}},
			read{"crossings, numbers first", func() []string { return counted(crossingsByKeys(t, s, edgeKinds, community)) }})
	}
	answers := map[string]string{}
	measure := func(state string) {
		frames, distinct, visited := logState(t, file+"-wal", pages)
		fmt.Printf("%s: %d frames of %d pages in the log, %.0f entries visited per page that is not in it\n", state, frames, distinct, visited)
		times := make([][]float64, len(reads))
		for range 3 {
			for i, r := range reads {
				start := time.Now()
				rows := r.run()
				times[i] = append(times[i], float64(time.Since(start).Microseconds())/1000)
				slices.Sort(rows)
				sum := fmt.Sprintf("%d rows %x", len(rows), sha256.Sum256([]byte(strings.Join(rows, "\n"))))
				name := strings.TrimSuffix(r.name, ", numbers first")
				if had, ok := answers[name]; ok && had != sum {
					t.Errorf("%s: %s instead of %s", r.name, sum, had)
				}
				answers[name] = sum
			}
		}
		for i, r := range reads {
			fmt.Printf("  %-26s ms %8.0f %8.0f %8.0f\n", r.name, times[i][0], times[i][1], times[i][2])
		}
	}

	empty := func() {
		var busy, log, moved int
		must(t, s.writerDB.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &log, &moved))
		if busy != 0 {
			t.Fatal("the log could not be emptied")
		}
	}
	frames := func() int {
		info, err := os.Stat(file + "-wal")
		must(t, err)
		return int((info.Size() - 32) / (24 + 4096))
	}
	// A reader that began before the writes keeps the log in use, as any long read of the daemon does.
	fill := func(state string, want int, write func(n int)) {
		empty()
		write(-1)
		reader, err := s.db.Begin()
		must(t, err)
		var known int
		must(t, reader.QueryRow(`SELECT count(*) FROM file_mtimes`).Scan(&known))
		for n := 0; frames() < want; n++ {
			write(n)
		}
		measure(state)
		must(t, reader.Rollback())
	}
	sameRow := func(n int) { must(t, s.SetFileMtime("probe", "same", int64(n+2))) }
	columns := func(table string) string {
		var names []string
		eachRow(t, s, `SELECT name FROM pragma_table_xinfo(?) WHERE hidden = 0 AND name <> 'view_gen' AND NOT (name = 'id' AND ? = 'edges')`, []any{table, table}, func(scan func(...any) error) error {
			var name string
			err := scan(&name)
			names = append(names, name)
			return err
		})
		return strings.Join(names, ", ")
	}
	var files []string
	eachRow(t, s, `SELECT DISTINCT file_path FROM nodes WHERE view_gen = 0 AND file_path LIKE '%.go' ORDER BY file_path`, nil, func(scan func(...any) error) error {
		var name string
		err := scan(&name)
		files = append(files, name)
		return err
	})
	rand.New(rand.NewSource(2)).Shuffle(len(files), func(i, j int) { files[i], files[j] = files[j], files[i] })
	nodeColumns, edgeColumns, layer := columns("nodes"), columns("edges"), 1000
	source := `from_id = n.id`
	if compact {
		source = `from_key = (SELECT key FROM symbol_ids WHERE text = n.id)`
	}
	save := func(int) { // a worktree saves a file: a layer with a copy of its rows
		layer++
		name := files[layer%len(files)]
		tx, err := s.writerDB.Begin()
		must(t, err)
		_, err = tx.Exec(`INSERT INTO nodes (`+nodeColumns+`, view_gen) SELECT `+nodeColumns+`, ? FROM nodes WHERE file_path = ? AND view_gen = 0`, layer, name)
		must(t, err)
		_, err = tx.Exec(`INSERT INTO edges (`+edgeColumns+`, view_gen) SELECT `+edgeColumns+`, ? FROM edges WHERE id IN (
			SELECT e.id FROM nodes AS n CROSS JOIN edges AS e WHERE n.file_path = ? AND n.view_gen = 0 AND e.view_gen = 0 AND e.`+source+`)`, layer, name)
		must(t, err)
		must(t, tx.Commit())
	}
	empty()
	measure("log empty")
	fill("one row written again and again", 16000, sameRow)
	fill("saved files, the same number of frames", 16000, save)
	fill("saved files, a long log", 130000, save)
	empty()
	measure("log empty again, with the layers")
}
GO
gofmt -l "$work/hotspot_reads_test.go"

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
	grep -hoE '"hotspots_warmup":[0-9.]+' "$work/$side.daemon.log" "$work/$side.out" 2>/dev/null | sort -u | tail -n 3
}
bad=0
plain=$after
for side in before after plain; do
	git worktree add -q --detach "$work/$side" "${!side}" || exit 1
	if [ $side = plain ]; then
		sed -i -E "s/ifnull\((\(SELECT text FROM [a-z_]+ WHERE key = (e\.)?[a-z]+_key\)), ''\)/\1/" "$work/plain/internal/graph/store_sqlite/edge_dictionary.go"
		git -C "$work/plain" diff --stat; git -C "$work/plain" diff -U0 | grep -E '^[+]	'
	fi
	cp "$work/hotspot_reads_test.go" "$work/$side/internal/graph/store_sqlite/"
	(cd "$work/$side" && go build -o gortex ./cmd/gortex && go vet ./internal/graph/store_sqlite/ && go test -c -o reads.test ./internal/graph/store_sqlite/) || { echo "RESULT BAD  $side does not build"; exit 1; }
done
for side in before after; do index $side || { echo "RESULT BAD  $side: no index"; exit 1; }; done
for side in before after; do
	echo "=== $side ${!side}"
	(cd "$work/$side/internal/graph/store_sqlite" && HOTSPOT_STORE="$work/$side.sqlite" timeout 45m "$work/$side/reads.test" -test.timeout 44m -test.count=1 -test.v -test.run '^TestHotspotReads$' 2>&1 | grep -vE '^(=== |[0-9]{4}/)'; exit "${PIPESTATUS[0]}")
	if [ $? = 0 ]; then echo "RESULT ok   $side"; else echo "RESULT BAD  $side"; bad=1; fi
done
echo '=== ordinary reads, each side four times, in turns'
for side in before after plain plain after before before plain after after before plain; do
	store=$side; [ $side = plain ] && store=after
	echo "$side"
	(cd "$work/$side/internal/graph/store_sqlite" && HOTSPOT_STORE="$work/$store.sqlite" timeout 15m "$work/$side/reads.test" -test.timeout 14m -test.count=1 -test.run '^TestOrdinaryReads$' 2>&1 | grep -vE '^(=== |PASS|[0-9]{4}/)'; exit "${PIPESTATUS[0]}") || { echo "RESULT BAD  ordinary reads $side"; bad=1; }
done
exit $bad
