#!/bin/bash
# After a pass over many files was stopped, the next one reads only what is left. Tested is the commit below this
# branch's own one. One part. On Linux: format, both halves of the package compile with their tests, the tests of stopped
# passes and the related ones in three rounds with the race detector, then the tests of stopped passes on the code of the
# commit before and with one rule taken out at a time. On Windows: the package compiles, and the tests of stopped passes
# run three times, because the change compares absolute paths.
# One RESULT line per step. The time limits below were written before the first run:
#   tests of stopped passes   30 s each with the race detector, 40 s on Windows. Twice as much for the one that compares
#                             the relations: seven cases, each of them stopped twice
#   every related test        three times its known duration, but at least 20 s
set -uo pipefail
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
bad=0 work=${RUNNER_TEMP:-/tmp}/stopped-pass
mkdir -p "$work"
say(){ if [ "$1" = 0 ]; then echo "RESULT ok $2"; else echo "RESULT BAD $2"; bad=1; fi; }
echo "tested $(git rev-parse HEAD^) on $(uname -s), part ${PART:-1}"
pkg=internal/indexer
code_file=$pkg/indexer.go
rest=TestStoppedPassLeavesOnlyTheRest relations=TestStoppedPassRelationsCatchUp once=TestStoppedPassIsReportedOnce
own="^($rest|$relations|$once)\$" merkle=in_Merkle_mode

# problems <log> <lines>: what went wrong, without the long lists that a failed comparison prints first
problems(){
  grep -E '^ *--- FAIL|panic:|DATA RACE|cannot use|undefined|declared and not used|Error: |expected: [0-9]|actual  : [0-9]|^[[:space:]]+[-+] \(|_test\.go:[0-9]+: [^[:space:]]|^[^ ]+\.go:[0-9]+:' "$1" |
    cut -c1-260 | head -"${2:-60}"
}

# numbers <log>: how many files the next pass read in each failed case
numbers(){
  awk '/expected: [0-9]+$/ {want = $NF} /actual  : [0-9]+$/ {got = $NF}
    /Test:/ && want != "" {name = $NF; sub(/.*\//, "", name); printf "%s%s reads %s files instead of %s", sep, name, got, want; sep = ", "; want = ""}' "$1"
}

# cut_out <old> <new>: replaces the one place where <old> stands
cut_out(){
  python3 - "$code_file" "$@" <<'EOF'
import sys
path, old, new = sys.argv[1:]
text = open(path).read()
if text.count(old) != 1:
    sys.exit(f'{path}: {text.count(old)} places instead of one: {old}')
open(path, 'w').write(text.replace(old, new))
EOF
  [ $? = 0 ] || say 1 "a place in $(basename "$code_file") was not found"
}

# without <what> <cases>: runs the tests on the changed file and puts it back. Each of these cases has to fail. What else
# fails is only named.
without(){
  local what=$1 missing= failed one; shift
  git diff --unified=0 -- $pkg | grep -E '^[-+][^-+]' | head -30
  go test -count=1 -run "$own" -v ./$pkg > "$work/counter.log" 2>&1
  failed=$(grep -oE '^ +--- FAIL: [^ ]+' "$work/counter.log" | awk '{print $3}' | sort)
  for one in "$@"; do grep -qxF "$one" <<< "$failed" || missing+=" $one"; done
  [ -z "$missing" ]; say $? "without $what these fail: $(sed 's/^TestStoppedPass//' <<< "$failed" | paste -sd' ' -) | $(numbers "$work/counter.log")"
  [ -z "$missing" ] || { echo "expected too:$missing"; problems "$work/counter.log" 40; }
  git checkout -q -- $pkg
}

if [ "$(uname -s)" != Linux ]; then
  go vet ./$pkg > "$work/vet.log" 2>&1; code=$?
  say $code "go vet"; [ $code = 0 ] || { problems "$work/vet.log"; exit 1; }
  go test -count=3 -run "$own" -v -timeout 20m ./$pkg > "$work/own.log" 2>&1; code=$?
  for t in $rest $relations $once; do
    passed=$(grep -cE "^--- PASS: $t " "$work/own.log")
    longest=$(grep -E "^--- (PASS|FAIL): $t " "$work/own.log" | sed -E 's/.*\(([0-9.]+)s\).*/\1/' | sort -rn | head -1)
    limit=40; [ $t = $relations ] && limit=80
    [ "$passed" = 3 ] && awk -v a="${longest:-999}" -v b=$limit 'BEGIN {exit !(a <= b)}'
    say $? "$t: $passed of 3 passed, longest ${longest:-?} s, limit $limit s"
  done
  [ $code = 0 ]; say $? "the three rounds ended without an error"
  [ $code = 0 ] || problems "$work/own.log"
  [ $bad = 0 ] && echo "RESULT all good"; exit $bad
fi

[ -z "$(gofmt -l $pkg | tee /dev/stderr)" ]; say $? "format"
for half in 1 2; do
  go vet -tags "gortex_indexer_sharded,gortex_indexer_shard$half" ./$pkg > "$work/vet.log" 2>&1; code=$?
  say $code "go vet, half $half of the tests"; [ $code = 0 ] || problems "$work/vet.log"
done
[ $bad = 0 ] || exit 1
echo "$SECONDS s since the start"

race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
go test "${race[@]}" -c -o "$work/new.test" ./$pkg > "$work/build.log" 2>&1; code=$?
say $code "the tests build with the race detector"; [ $code = 0 ] || { problems "$work/build.log"; exit 1; }
names=$(cd $pkg && python3 - <<'EOF'
import pathlib, re
files = ('stopped_pass*', 'tsconfig_*', 'resolution_*', 'reindex_write_refused*', 'ts_alias_write_budget*', 'deferred_fence_gates*', 'nuxt_auto_import*',
         'incremental_batch*', 'incremental_reindex*', 'incremental_resolve*', 'incremental_restub*', 'incremental_reuse*', 'js_import_carry_save*',
         'multi_reconcile_sqlite*', 'per_save_restore*', 'warmup_wal_boundary*', 'watcher_batch_reads*', 'watcher_catchup*', 'watcher_delete_mtime*',
         'watcher_relation*', 'watcher_retry*', 'whole_index_incremental*', 'content_skip_census*', 'extractor_stale_rows*',
         'extractor_version_restage*', 'reconcile_clean_census*')
texts = [f.read_text() for pattern in files for f in pathlib.Path('.').glob(pattern + '_test.go')]
# Tests behind the build tag "performance" aren't in the binary.
print('|'.join(sorted({n for t in texts if '//go:build performance' not in t for n in re.findall(r'^func (Test\w+)\(', t, re.M)} - {'TestMain'})))
EOF
)
[ "$(tr '|' '\n' <<< "$names" | wc -l)" -ge 120 ]; code=$?
say $code "$(tr '|' '\n' <<< "$names" | wc -l | tr -d ' ') tests chosen"; [ $code = 0 ] || exit 1
for i in 1 2 3; do
  (cd $pkg && "$work/new.test" -test.run "^($names)\$" -test.v -test.timeout 15m) > "$work/round$i.log" 2>&1
  echo "round $i: exit $?, $SECONDS s since the start"
done
python3 - "$work" "$names" <<'EOF'
import json, pathlib, re, sys
work, names = pathlib.Path(sys.argv[1]), sys.argv[2].split('|')
known = json.loads(pathlib.Path('internal/citest/durations.json').read_text())['groups']['indexer']['tests']
longest, wrong, skipped = {}, {}, set()
for log in sorted(work.glob('round*.log')):
    ended = {}
    for state, name, seconds in re.findall(r'^--- (PASS|FAIL|SKIP): (\S+) \(([\d.]+)s\)', log.read_text(errors='replace'), re.M):
        ended[name] = state
        longest[name] = max(longest.get(name, 0), float(seconds))
        if state == 'SKIP':
            skipped.add(name)
    for name in names:
        if ended.get(name) not in ('PASS', 'SKIP'):
            wrong.setdefault(name, []).append(f'{log.stem} {ended.get(name, "did not end")}')
bad = 0
def say(ok, text):
    global bad
    bad |= not ok
    print('RESULT', 'ok' if ok else 'BAD', text)
say(not wrong, f'{len(names)} tests, three rounds with the race detector: {len(names) - len(wrong)} always passed, {len(skipped)} of them are skipped here' + (f'; not passed: {wrong}' if wrong else ''))
own = [n for n in names if n.startswith('TestStoppedPass')]
say(len(own) == 3 and not skipped & set(own), 'the three tests of stopped passes ran')
limit = {n: 60 if n.endswith('RelationsCatchUp') else 30 if n in own else max(20, 3 * known.get(n, 0)) for n in names}
slow = {n: (longest[n], round(limit[n])) for n in names if longest.get(n, 0) > limit[n]}
say(not slow, 'time limits: ' + (f'too slow (seconds, limit): {slow}' if slow else 'all kept') + '; stopped passes ' + ', '.join(f'{longest.get(n, 0):.1f} of {limit[n]} s' for n in own))
(work / 'failed.txt').write_text('\n'.join(sorted(wrong)))
sys.exit(bad)
EOF
[ $? = 0 ] || bad=1
if [ -s "$work/failed.txt" ]; then
  for i in 1 2 3; do problems "$work/round$i.log" 25; done
  # Did they fail before this change, too?
  git worktree add -q --detach "$work/before" HEAD^^
  (cd "$work/before" && go test "${race[@]}" -c -o "$work/old.test" ./$pkg) > "$work/build.log" 2>&1 || problems "$work/build.log" 10
  (cd "$work/before/$pkg" && "$work/old.test" -test.run "^($(paste -sd'|' "$work/failed.txt"))\$" -test.v -test.count=3 -test.timeout 10m) > "$work/old.log" 2>&1
  echo "the same tests on the commit before, three times each (a new test is missing there):"
  grep -E '^--- ' "$work/old.log" | awk '{print $2, $3}' | sort | uniq -c
fi

git show "HEAD^^:$code_file" > $code_file
without "the change" $rest/{config_changed,edited,edited_beside_a_config} $relations/{config_changed,edited}
cut_out $'\t\t\t\tcompletion.retryScoped = true\n\t\t\t\tcompletion.failed = slices.DeleteFunc(' $'\t\t\t\tcompletion.failed = slices.DeleteFunc('
without "the word that the list is complete" $rest/edited_beside_a_config
rule='return stale && !merkleMode && !idx.inputsStaleForFile(idx.relKey(path))'
cut_out "$rule" $'_ = stale\n\t\t\t\t\treturn !merkleMode && !idx.inputsStaleForFile(idx.relKey(path))'
without "the files that used a deleted one" $rest/{config_changed,edited} $relations/{config_changed,edited}
cut_out "$rule" 'return stale && !idx.inputsStaleForFile(idx.relKey(path))'
without "the rule for the Merkle mode" $relations/{edited,edited_beside_a_config}_$merkle
cut_out "$rule" 'return stale && !merkleMode'
without "the files of a changed config or an earlier stop" $rest/config_changed $relations/{config_changed,edited}
cut_out $'\t}\n\tif idx.resolutionRetry != nil && !fullRoot {' $'\t} else if idx.resolutionRetry != nil && !fullRoot {'
without "the named files when the config changes again" $relations/{config_changed,config_changed_$merkle}
echo "$SECONDS s since the start"
[ $bad = 0 ] && echo "RESULT all good"; exit $bad
