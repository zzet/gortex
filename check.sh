#!/bin/bash
# Two older tests failed on Windows in the first check of the commit under test:
#   TestBatchPendingCohortRefusalKeepsEveryPriorEntry/newer-pointer and TestNativePendingCallChainExplicitBaseKeepsCanonicalRoot.
# In the run of the whole package by CI's own runner they passed. Is the change the reason, or the folder for temporary files?
# 1. Both tests alone, 10 processes each, with the change and without it, in three folders for temporary files:
#      ci     folder and home as CI's test runner sets them (workerEnv in internal/citest/runner.go)
#      short  the usual folder of the machine, named as the machine names it (RUNNER~1)
#      long   the same folder with its long name
# 2. The group of older tests in which they failed, in one process, twice each: ci and short, with the change and without it.
# Rule, written before the run: "all good" if both tests pass 10 of 10 times in the folder "ci" with the change and without it, they pass in the group in "ci" as well,
#   and with the change they fail nowhere more often than without it.
# The commit under test is the parent of this branch's own commit.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
C=$(git rev-parse HEAD^); echo "tested commit $(git log -1 --format='%H %s' "$C")"
CHANGED="internal/mcp/tools_fileops.go internal/mcp/relation_freshness.go"
T1=TestBatchPendingCohortRefusalKeepsEveryPriorEntry
T2=TestNativePendingCallChainExplicitBaseKeepsCanonicalRoot
GROUP='WorktreePath|RequireFresh|Freshness|Busy|Pending|Relation|LinkedCheckout|SafeDelete'
W=$RUNNER_TEMP/two; mkdir -p "$W"; W=$(cygpath -u "$W")
bad=0

git checkout -q "$C" -- $CHANGED; go test -c -o "$W/with.exe" ./internal/mcp || { echo "RESULT BAD the version with the change doesn't compile"; exit 1; }
git checkout -q "$C^" -- $CHANGED; git diff --stat "$C" -- $CHANGED | tail -1
go test -c -o "$W/without.exe" ./internal/mcp || { echo "RESULT BAD the version without the change doesn't compile"; exit 1; }
git checkout -q "$C" -- $CHANGED

SHORT=$(cmd //c 'echo %TEMP%' | tr -d '\r'); LONG=$(cygpath -l -w "$SHORT")
R=$(cygpath -w "$RUNNER_TEMP")'\gt\j1\w0'; mkdir -p "$(cygpath -u "$R\\h")" "$(cygpath -u "$R\\t")"
folder() { # <ci, short or long> <command...>
  local f=$1; shift
  case $f in
    ci) env HOME="$R\\h" USERPROFILE="$R\\h" APPDATA="$R\\h\\AppData\\Roaming" LOCALAPPDATA="$R\\h\\AppData\\Local" TMPDIR="$R\\t" TMP="$R\\t" TEMP="$R\\t" "$@" ;;
    short) env TMP="$SHORT" TEMP="$SHORT" "$@" ;;
    long) env TMP="$LONG" TEMP="$LONG" "$@" ;;
  esac
}
for f in ci short long; do echo "folder $f: a Windows program sees TEMP=$(folder $f cmd //c 'echo %TEMP%' | tr -d '\r')"; done

text() { # <test> <file>: everything that the test printed, without the program's own log
  awk -v t="$1" '$0 ~ "^=== RUN +" t "$" {on=1} ended && !/^ / {exit} on {print} on && $0 ~ "^--- (FAIL|PASS|SKIP): " t " " {ended=1}' "$2" | grep -vE '"level":"(info|debug)"|^[0-9/]+ [0-9:]+ store_sqlite|store_sqlite: ' | cut -c1-2500
}
count() { # <test> <folder> <version> <word>: in how many of the ten files does the test end with this word
  local n=0 i; for i in 1 2 3 4 5 6 7 8 9 10; do grep -q "^--- $4: $1 " "$W/one-$2-$3-$i.txt" && n=$((n+1)); done; echo $n
}
declare -A FAILED
for f in ci short long; do for v in with without; do
  for i in 1 2 3 4 5 6 7 8 9 10; do
    (cd internal/mcp && folder $f "$W/$v.exe" -test.run "^($T1|$T2)\$" -test.v -test.paniconexit0 -test.timeout=5m) > "$W/one-$f-$v-$i.txt" 2>&1
  done
  for t in $T1 $T2; do
    p=$(count $t $f $v PASS); x=$(count $t $f $v FAIL); FAILED[$f,$v,$t]=$((10-p))
    echo "ROW $f | $v the change | $t: passed $p of 10, failed $x, neither $((10-p-x))"
    shown=0
    for i in 1 2 3 4 5 6 7 8 9 10; do
      grep -q "^--- PASS: $t " "$W/one-$f-$v-$i.txt" && continue
      shown=$((shown+1)); [ $shown -gt 2 ] && continue
      echo "----- full text: $t, folder $f, $v the change, round $i"
      if grep -q "^--- FAIL: $t " "$W/one-$f-$v-$i.txt"; then text $t "$W/one-$f-$v-$i.txt"; else tail -60 "$W/one-$f-$v-$i.txt" | cut -c1-2500; fi
      echo "----- end"
    done
  done
done; done

for f in ci short; do for v in with without; do for i in 1 2; do
  o=$W/group-$f-$v-$i.txt; s=$SECONDS
  (cd internal/mcp && folder $f "$W/$v.exe" -test.run "$GROUP" -test.v -test.paniconexit0 -test.timeout=20m) > "$o" 2>&1; rc=$?
  names=$(grep -oE '^--- FAIL: [^ ]+' "$o" | cut -c11- | sort -u | tr '\n' ' ')
  echo "ROW group in one process | $f | $v the change | round $i: exit $rc, $(grep -c '^--- PASS' "$o") passed, failed: ${names:-none} | $((SECONDS-s)) s"
  if [ $f = ci ]; then case " $names" in *" $T1 "*|*" $T2 "*) echo "RESULT BAD group in the folder ci, $v the change: ${names}"; bad=1 ;; esac; [ "$(grep -c '^--- PASS' "$o")" -gt 300 ] || { echo "RESULT BAD group: too few tests ran"; bad=1; }; fi
  for t in $names; do echo "----- full text: $t, group, folder $f, $v the change, round $i"; text "$t" "$o" | head -400; echo "----- end"; done
done; done; done

for t in $T1 $T2; do
  for v in with without; do n=${FAILED[ci,$v,$t]}; if [ "$n" = 0 ]; then echo "RESULT ok   folder ci, $v the change: $t passes 10 of 10 times"; else echo "RESULT BAD folder ci, $v the change: $t doesn't pass $n of 10 times"; bad=1; fi; done
  for f in ci short long; do a=${FAILED[$f,with,$t]}; b=${FAILED[$f,without,$t]}; if [ "$a" -gt "$b" ]; then echo "RESULT BAD folder $f: $t fails $a times with the change and $b times without it"; bad=1; fi; done
done
if [ $bad = 0 ]; then echo "RESULT all good"; else echo "RESULT BAD, see above"; fi
exit $bad
