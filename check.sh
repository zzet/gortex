#!/bin/bash
# The lint job of the CI was shut down halfway three times within a day. How much memory does the linter need, and which setting keeps it
# well below the 16 GB of the machine without taking much longer?
# Part 1: as in the CI (GOMEMLIMIT 9GiB). Part 2: two checks at a time. Part 3: GOMEMLIMIT 6GiB and GOGC 50. Part 4: two at a time and GOGC 50.
# Rule, written before the run: usable is a setting that finishes without findings, always leaves at least 3,000 MB of memory, and takes at
# most 1.5 times as long as part 1 (or at most 20 minutes, if part 1 is shut down).
set -uo pipefail
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing" GOTOOLCHAIN=local
version=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml)
name="golangci-lint-$version-linux-amd64"; tmp=$(mktemp -d)
(cd "$tmp" && curl -sSfLO "https://github.com/golangci/golangci-lint/releases/download/v$version/$name.tar.gz" \
  && curl -sSfLO "https://github.com/golangci/golangci-lint/releases/download/v$version/golangci-lint-$version-checksums.txt" \
  && grep " $name.tar.gz\$" "golangci-lint-$version-checksums.txt" | sha256sum -c - && tar xzf "$name.tar.gz") || { echo "RESULT BAD no linter"; exit 1; }
echo "tested $(git rev-parse HEAD^)"; nproc; grep -m1 'model name' /proc/cpuinfo; free -m | sed -n 1,3p
args=(run --timeout=30m); export GOMEMLIMIT=9GiB; what="as in the CI"
case "${PART:-1}" in
  2) args+=(--concurrency=2); what="two at a time" ;;
  3) export GOMEMLIMIT=6GiB GOGC=50; what="GOMEMLIMIT 6GiB, GOGC 50" ;;
  4) args+=(--concurrency=2); export GOGC=50; what="two at a time, GOGC 50" ;;
esac
( while sleep 5; do free -m | awk -v t="$SECONDS" 'NR==2{print "MEM " t " s: used " $3 " MB, free for use " $7 " MB"} NR==3{print "SWAP used " $3}'; done ) > "$tmp/mem" & watch=$!
( while sleep 30; do tail -n 2 "$tmp/mem" | paste -sd' ' -; done ) & show=$!
start=$SECONDS
/usr/bin/time -v "$tmp/$name/golangci-lint" "${args[@]}" > "$tmp/out" 2> "$tmp/err"; code=$?
kill $watch $show 2>/dev/null
grep -E 'Maximum resident|Elapsed|Percent of CPU' "$tmp/err"
least=$(grep -oE 'free for use [0-9]+' "$tmp/mem" | awk '{print $4}' | sort -n | head -1)
swap=$(grep -oE 'SWAP used [0-9]+' "$tmp/mem" | awk '{print $3}' | sort -n | tail -1)
tail -n 20 "$tmp/out"
[ $code = 0 ] || grep -v 'Maximum\|Page size' "$tmp/err" | tail -n 15
echo "RESULT $what: exit $code after $((SECONDS-start)) s, least memory left $least MB, most swap used $swap MB"
exit $code
