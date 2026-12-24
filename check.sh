#!/bin/bash
# A save that moves lines writes the stored nodes by their key. The tests, and how long such a save takes.
set -uo pipefail
bad=0
PY=python3 race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
[ "${RUNNER_OS:-}" = Windows ] && PY=python race=()
base=23c7e0ade304c4ccd070d52d0b3dc96ca43d3e26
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
pkg=internal/graph/store_sqlite f=internal/graph/store_sqlite/file_replace_evict.go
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

# red <label> <test> <old text> <new text>: with this change to the code, the test has to fail
red() {
  say "has to fail: $1"
  $PY - "$f" "$3" "$4" <<'PY' || { echo "FAIL the text to change is not there: $1"; bad=1; return; }
import sys
name, old, new = sys.argv[1:]
s = open(name, encoding='utf-8').read()
assert s.count(old) == 1, s.count(old)
open(name, 'w', encoding='utf-8', newline='\n').write(s.replace(old, new))
PY
  go vet ./$pkg || { echo "FAIL does not compile: $1"; bad=1; git checkout -q HEAD -- $f; return; }
  go test -count=1 -timeout 15m -run "$2" ./$pkg > out.txt 2>&1
  local rc=$?
  grep -E '^ *--- FAIL|Error:|SCAN' out.txt | cut -c1-200 | sed -n 1,12p
  if [ $rc != 0 ] && grep -qE '^ *--- FAIL' out.txt; then echo "OK   fails: $1"; else tail -5 out.txt; echo "FAIL does not fail: $1"; bad=1; fi
  git checkout -q HEAD -- $f
}
# How long a save takes that moves every line of a file, in a store of 400,000 nodes.
cat > "$pkg/lines_time_test.go" <<'GO'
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

func TestNodeLinesTime(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "lines.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) {
		if _, err := conn.ExecContext(ctx, `INSERT INTO nodes (id, view_gen, kind, name, file_path, start_line, end_line, language, repo_prefix, workspace_id)
WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 399999)
SELECT printf('big/f%d.go::F%d', i / 200, i), 0, 'function', printf('F%d', i), printf('big/f%d.go', i / 200), i % 200 + 1, i % 200 + 2, 'go', 'big', 'big' FROM n`); err != nil {
			t.Fatal(err)
		}
	})
	file := 0
	for _, state := range []struct {
		name string
		rows [][3]string
	}{
		{"5 nodes", [][3]string{{"nodes", "nodes_by_file", "5 3 3"}, {"nodes", "nodes_by_generation", "5 5 1"}, {"nodes", "nodes_by_kind", "5 2 2"}, {"nodes", "nodes_by_repo", "5 5 5"}, {"nodes", "nodes_by_repo_kind", "5 5 2"}, {"nodes", "nodes_stats_histogram", "5 5 2 2 2"}}},
		{"50 nodes", [][3]string{{"nodes", "nodes_by_file", "50 10 10"}, {"nodes", "nodes_by_generation", "50 50 1"}, {"nodes", "nodes_by_kind", "50 13 13"}, {"nodes", "nodes_by_repo", "50 50 50"}, {"nodes", "nodes_by_repo_kind", "50 50 13"}, {"nodes", "nodes_stats_histogram", "50 50 13 13 13"}}},
		{"all nodes", [][3]string{{"nodes", "nodes_by_file", "400000 200 200"}, {"nodes", "nodes_by_generation", "400000 1001 1"}, {"nodes", "nodes_by_kind", "400000 1001 1001"}, {"nodes", "nodes_by_repo", "400000 1001 1001"}, {"nodes", "nodes_by_repo_kind", "400000 1001 1001"}, {"nodes", "nodes_stats_histogram", "400000 1001 1001 1001 1001"}}},
	} {
		withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) { writeBatchUpdatePlanLockStats(t, ctx, conn, state.rows) })
		for range 3 {
			file += 100
			path := fmt.Sprintf("big/f%d.go", file)
			var nodes []*graph.Node
			for i := range 200 {
				name := fmt.Sprintf("F%d", file*200+i)
				nodes = append(nodes, &graph.Node{ID: path + "::" + name, Kind: graph.KindFunction, Name: name, FilePath: path,
					StartLine: i + 4, EndLine: i + 5, Language: "go", RepoPrefix: "big", WorkspaceID: "big"})
			}
			start := time.Now()
			if _, err := s.ReplaceFiles(FileReplacement{Paths: []string{path}, Nodes: nodes, Target: path}); err != nil {
				t.Fatal(err)
			}
			took := time.Since(start)
			var moved int
			if err := s.db.QueryRow(`SELECT count(*) FROM nodes WHERE file_path = ? AND end_line = start_line + 1 AND start_line BETWEEN 4 AND 203`, path).Scan(&moved); err != nil || moved != 200 {
				t.Fatalf("%d of 200 nodes moved, %v", moved, err)
			}
			fmt.Printf("RESULT %s | statistics of %s | 200 of 400,000 nodes moved in %.1f ms\n", os.Getenv("LABEL"), state.name, float64(took.Microseconds())/1000)
			if os.Getenv("LIMITED") != "" && took > time.Second {
				t.Errorf("%s took %s", state.name, took)
			}
		}
	}
}
GO
gofmt -l "$pkg/lines_time_test.go"
timed() { say "$1"; LABEL=$1 LIMITED=$2 go test -count=1 -timeout 40m -run '^TestNodeLinesTime$' -v ./$pkg 2>&1 | grep -vE '^(=== |[0-9]{4}/)' | cut -c1-240; [ "${PIPESTATUS[0]}" = 0 ] || { echo "FAIL $1"; bad=1; }; }
timed "with the change" 1
git checkout -q $base -- $f ${f%.go}_test.go && timed "before the change" ""
git checkout -q HEAD -- $f ${f%.go}_test.go
rm "$pkg/lines_time_test.go"
step "gofmt" fmt
step "vet" go vet ./$pkg
[ $bad = 0 ] || finish
tests "the tests of the change, three times" ./$pkg 30m '^(TestReplaceFiles|TestMovedLines|TestAssign|TestBatchUpdatePlan)' -count=3
red "the lines through a join" '^TestMovedLinesFindTheirRowsByKey$' '`UPDATE nodes SET start_line = ?, end_line = ?, start_column = ?, end_column = ? WHERE id = ? AND view_gen = ?`' "\`UPDATE nodes SET start_line = json_extract(moved.value, '\$[1]') FROM json_each(?) AS moved WHERE nodes.id = json_extract(moved.value, '\$[0]') AND ? <> ? AND ? <> ? AND nodes.view_gen = ?\`"
red "the columns swapped" '^TestReplaceFilesEqualsRewrite$' 'n.StartColumn, n.EndColumn, n.ID, s.viewGen' 'n.EndColumn, n.StartColumn, n.ID, s.viewGen'
red "a node's end is not written" '^TestReplaceFilesEqualsRewrite$' 'n.StartLine, n.EndLine, n.StartColumn, n.EndColumn, n.ID' 'n.StartLine, n.StartLine, n.StartColumn, n.EndColumn, n.ID'
step "golangci-lint" lint
tests "the whole package" ./$pkg 60m '.'
finish
