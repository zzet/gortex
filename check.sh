#!/bin/bash
# The plan test for the repositories that a saved file joins has to fail with the statement as it was before the change,
# with the statistics that the program itself writes into a small store.
# Rule, fixed before the start: with the old statement the test fails when measured with 8, 20, 50 and 600 nodes; with the new one it passes everywhere;
# and in the table below the new statement never walks a table or a generation, whichever way the statistics were written.
set -uo pipefail
bad=0
base=edd433cb06f3dcbc8f687133d8fd4137b6c8ccaf
pkg=internal/graph/store_sqlite
name=TestRepoCouplingPlansHoldForAnyStatistics
say() { echo "== $(date -u +%T) $*"; }
git cat-file -e "$base" 2> /dev/null || git fetch -q origin "$base" || { echo "RESULT BAD  no commit $base"; exit 1; }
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
python3 "${RUNNER_TEMP:-/tmp}/old.py" "${RUNNER_TEMP:-/tmp}/old.go" $pkg/reach_coupling.go print >> $pkg/coupling_old_text_test.go || { echo "RESULT BAD  the old statement could not be read"; exit 1; }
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
		for _, links := range []int{13, 24, 25, 60, 100, 150, 700, 1800, 5000, 9000} {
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
			store := couplingStore(t, nodes, edges...)
			way.write(t, store)
			recycleStatsReadPool(store.db, store.writerDB)
			var stats string
			err := store.db.QueryRow(`SELECT coalesce(group_concat(idx || ' ' || stat, ', '), 'none') FROM (SELECT idx, stat FROM sqlite_stat1 WHERE tbl = 'edges' ORDER BY rowid)`).Scan(&stats)
			require.NoError(t, err)
			fmt.Printf("TABLE %s | %d links | statistics of the edges: %.330s\n", way.name, len(edges), stats)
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
					t.Errorf("the new statement walks with %d links, statistics written %s: %v", len(edges), way.name, walks)
				}
			}
		}
	}
}
GO
gofmt -l $pkg/coupling_old_text_test.go
say "both statements, at each size"
go test -count=1 -timeout 20m -run '^TestCouplingOldText$' ./$pkg > out.txt 2>&1 || { bad=1; grep -v '^TABLE' out.txt | tail -40 | cut -c1-300; }
grep '^TABLE' out.txt | cut -c1-520
[ "$(grep -c '^TABLE   old' out.txt)" = 20 ] && [ "$(grep -c '^TABLE   new' out.txt)" = 20 ] || { echo "FAIL the table is not complete"; bad=1; }
grep -q '^TABLE   old: WALKS' out.txt || { echo "FAIL the table shows no walk of the old statement: its pattern may be wrong"; bad=1; }
rm $pkg/coupling_old_text_test.go

say "the test with the new statement"
go test -count=1 -timeout 20m -run "^$name\$" -v ./$pkg > new.txt 2>&1 || bad=1
grep -E '^ *--- ' new.txt
say "the test with the old statement"
python3 "${RUNNER_TEMP:-/tmp}/old.py" "${RUNNER_TEMP:-/tmp}/old.go" $pkg/reach_coupling.go replace && go vet ./$pkg || { echo "RESULT BAD  the old statement does not compile"; exit 1; }
git diff --stat -- $pkg/reach_coupling.go | tail -1
go test -count=1 -timeout 20m -run "^$name\$" -v ./$pkg > old.txt 2>&1
grep -E '^ *--- |SCAN|\(view_gen=\?\)' old.txt | cut -c1-260 | sed -n 1,40p
git checkout -q HEAD -- $pkg/reach_coupling.go
for n in 8 20 50 600; do
  grep -qE "^ *--- PASS: $name/measured_with_${n}_nodes " new.txt && echo "OK   new statement, $n nodes: passes" || { echo "FAIL new statement, $n nodes: does not pass"; bad=1; }
  grep -qE "^ *--- FAIL: $name/measured_with_${n}_nodes " old.txt && echo "OK   old statement, $n nodes: fails" || { echo "FAIL old statement, $n nodes: does not fail"; bad=1; }
done
[ $bad = 0 ] && echo "RESULT GREEN" || echo "RESULT RED"
exit $bad
