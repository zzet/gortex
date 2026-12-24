#!/bin/bash
# Second round. In the first one (same limits), the linter as in the CI and with two checks at a time was shut down with the machine's 16 GB used up;
# GOMEMLIMIT 6GiB with GOGC 50 finished in 1085 s but left only 2523 MB, two at a time with GOGC 50 left 423 MB.
# Part 1: 6GiB, GOGC 50, two at a time. Part 2: 4GiB, GOGC 50. Part 3: as in the CI, with 10 GB more swap. Part 4: 6GiB, GOGC 50, with 10 GB more swap.
# Rule, written before the run: usable is a setting that finishes without findings within 20 minutes and always leaves at least 3,000 MB of memory,
# or, with more swap, at least 6,000 MB of memory and swap together.
set -uo pipefail
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing" GOTOOLCHAIN=local
version=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml)
name="golangci-lint-$version-linux-amd64"; tmp=$(mktemp -d)
(cd "$tmp" && curl -sSfLO "https://github.com/golangci/golangci-lint/releases/download/v$version/$name.tar.gz" \
  && curl -sSfLO "https://github.com/golangci/golangci-lint/releases/download/v$version/golangci-lint-$version-checksums.txt" \
  && grep " $name.tar.gz\$" "golangci-lint-$version-checksums.txt" | sha256sum -c - && tar xzf "$name.tar.gz") || { echo "RESULT BAD no linter"; exit 1; }
echo "tested $(git rev-parse HEAD^)"; nproc; grep -m1 'model name' /proc/cpuinfo; free -m | sed -n 1,3p
args=(run --timeout=30m); export GOMEMLIMIT=9GiB; what="as in the CI"
more_swap() { # 10 GB on the disk with the most room
  local d=/; [ -d /mnt ] && [ "$(df --output=avail -k /mnt | tail -1)" -gt "$(df --output=avail -k / | tail -1)" ] && d=/mnt
  sudo fallocate -l 10G "$d/more.swap" && sudo chmod 600 "$d/more.swap" && sudo mkswap -q "$d/more.swap" && sudo swapon "$d/more.swap" || { echo "RESULT BAD no swap"; exit 1; }
  free -m | sed -n 1,3p; }
case "${PART:-1}" in
  1) args+=(--concurrency=2); export GOMEMLIMIT=6GiB GOGC=50; what="GOMEMLIMIT 6GiB, GOGC 50, two at a time" ;;
  2) export GOMEMLIMIT=4GiB GOGC=50; what="GOMEMLIMIT 4GiB, GOGC 50" ;;
  3) more_swap; what="as in the CI, more swap" ;;
  4) more_swap; export GOMEMLIMIT=6GiB GOGC=50; what="GOMEMLIMIT 6GiB, GOGC 50, more swap" ;;
esac
( while sleep 5; do free -m | awk -v t="$SECONDS" 'NR==2{print "MEM " t " s: used " $3 " MB, free for use " $7 " MB"} NR==3{print "SWAP used " $3}'; done ) > "$tmp/mem" & watch=$!
( while sleep 30; do tail -n 2 "$tmp/mem" | paste -sd' ' -; done ) & show=$!
start=$SECONDS
/usr/bin/time -v "$tmp/$name/golangci-lint" "${args[@]}" > "$tmp/out" 2> "$tmp/err"; code=$?
kill $watch $show 2>/dev/null
grep -E 'Maximum resident|Elapsed|Percent of CPU' "$tmp/err"
least=$(grep -oE 'free for use [0-9]+' "$tmp/mem" | awk '{print $4}' | sort -n | head -1)
total=$(free -m | awk 'NR==3{print $2}')
both=$(paste -sd' \n' "$tmp/mem" | awk -v t="$total" '{n=$10+t-$14; if(m==""||n<m)m=n} END{print m}')
swap=$(grep -oE 'SWAP used [0-9]+' "$tmp/mem" | awk '{print $3}' | sort -n | tail -1)
tail -n 20 "$tmp/out"
[ $code = 0 ] || grep -v 'Maximum\|Page size' "$tmp/err" | tail -n 15
echo "RESULT $what: exit $code after $((SECONDS-start)) s, least memory left $least MB, most swap used $swap MB, least memory and swap together $both MB"
exit $code
