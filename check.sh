#!/bin/bash
# search_symbols with a name in a worktree without an index of its own: a partial answer when the files can't all be read.
# The tests.
set -uo pipefail
bad=0
PY=python3 race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
[ "${RUNNER_OS:-}" = Windows ] && PY=python race=()
base=f5e23b19b5717c6f9be4369cc9ec9252cdd11818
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
mc=internal/mcp f=internal/mcp/source_name_search.go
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
  GOMEMLIMIT=9GiB "$dir/$name/golangci-lint" run --timeout=15m ./$mc/...
)
new=$mc/source_name_search_partial_test.go
# red <label> <old text> <new text>: with this change to the code, at least one of the new tests has to fail
red() {
  say "has to fail: $1"
  $PY - "$f" "$2" "$3" <<'PY' || { echo "FAIL the text to change is not there: $1"; bad=1; return; }
import sys
name, old, new = sys.argv[1:]
s = open(name, encoding='utf-8').read()
assert s.count(old) == 1, s.count(old)
open(name, 'w', encoding='utf-8', newline='\n').write(s.replace(old, new))
PY
  go vet ./$mc || { echo "FAIL does not compile: $1"; bad=1; git checkout -q HEAD -- $f; return; }
  go test ${race[@]+"${race[@]}"} -count=1 -timeout 15m -run "$(names $new)" ./$mc > out.txt 2>&1
  local rc=$?
  grep -E '^ *--- FAIL|Error:' out.txt | cut -c1-200 | sed -n 1,12p
  if [ $rc != 0 ] && grep -qE '^ *--- FAIL' out.txt; then echo "OK   fails: $1"; else tail -5 out.txt; echo "FAIL does not fail: $1"; bad=1; fi
  git checkout -q HEAD -- $f
}
[ "${RUNNER_OS:-}" = Windows ] || step "gofmt" fmt
step "vet" go vet ./$mc
[ $bad = 0 ] || finish
tests "the new tests, five times" ./$mc 30m "$(names $new)" -count=5
tests "the tests for live searches and fresh reads" ./$mc 60m "$(names $mc/source_*_test.go $mc/view_search*_test.go $mc/fresh_*_test.go $mc/freshness_*_test.go $mc/result_first_budget_test.go $mc/tools_search_text*_test.go $mc/individual_file_grants_test.go $mc/linked_pending*_test.go $mc/pending_source*_test.go)"
if [ "${RUNNER_OS:-}" != Windows ]; then
  step "golangci-lint" lint
  red "no partial answer at the time limit" 'case errors.Is(err, context.DeadlineExceeded) && !strict && parentCtx.Err() == nil:' 'case errors.Is(err, context.DeadlineExceeded) && strict && parentCtx.Err() == nil:'
  red "no partial answer with too many files" 'if strict || fallbackErr != nil || view.sourceFallback != nil || parentCtx.Err() != nil {' 'if !strict || fallbackErr != nil || view.sourceFallback != nil || parentCtx.Err() != nil {'
  red "the limit is spent again each time" 'if partial != "" && remembers && ' 'if partial != "" && !remembers && '
  red "files with pending edits are left out" 'for _, path := range view.sourcePendingPaths {' 'for _, path := range view.sourcePendingPaths[:0] {'
fi
finish
