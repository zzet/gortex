#!/bin/bash
# A save finds the repositories it joins while a bulk load has dropped the index of a file's nodes: the related tests, and the counter-check.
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
step "everything compiles" go build ./...
step "the package and its tests compile" go vet ./$pkg ./internal/reach
[ $bad = 0 ] || finish
step "gofmt" fmt
related=$(names $pkg/save_edge_index_test.go $pkg/edge_kind_pages_test.go $pkg/reach_coupling_test.go)
tests "the related tests, twice, with race" ./$pkg 25m "$related" -count=2
tests "the tests of the caller, with race" ./internal/reach 20m 'Coupling|Frontier'
red "the second try keeps the name of the index of a file's nodes" edge_kind_pages.go '^TestSaveGivesTheSameResultWithoutTheEdgeIndexes$' 'INDEXED BY (edges_by_\w+|nodes_by_file)`' 'INDEXED BY edges_by_\w+`'
red "the second try keeps the names of the indexes of edges" edge_kind_pages.go '^TestSaveGivesTheSameResultWithoutTheEdgeIndexes$' 'INDEXED BY (edges_by_\w+|nodes_by_file)`' 'INDEXED BY nodes_by_file`'
finish
