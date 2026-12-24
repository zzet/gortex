#!/usr/bin/env bash
# A combined branch: does everything still compile together, and do the tables
# and version numbers that several changes touch still fit?
# The full test suite runs in the pull request itself.
# Part 1: everything compiles and the shared tables fit. Part 2: the linter as in the CI.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
flags=(-race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
bad=0
step() {
	local name=$1 log start=$SECONDS code
	shift
	log=$(mktemp)
	"$@" > "$log" 2>&1
	code=$?
	if [ $code = 0 ]; then
		echo "RESULT ok   $name ($((SECONDS - start)) s)"
	else
		echo "RESULT BAD  $name: exit $code ($((SECONDS - start)) s)"
		head -n 300 "$log"
		bad=1
	fi
}
formatted() {
	local base files out
	git fetch -q --no-tags origin main || return 2
	base=$(git merge-base HEAD^ FETCH_HEAD) || return 2
	files=$(git diff --name-only --diff-filter=d "$base" HEAD^ -- '*.go' | grep -v '/testdata/')
	echo "$(printf '%s\n' "$files" | grep -c .) changed Go files"
	[ -z "$files" ] && return 0
	out=$(printf '%s\n' "$files" | xargs gofmt -l) || return 1
	[ -z "$out" ] || { echo "not formatted:"; echo "$out"; return 1; }
}
tests() {
	local package=$1 pattern=$2 log
	log=$(mktemp)
	go test "${flags[@]}" -count=1 -v -run "$pattern" "$package" > "$log" 2>&1
	local code=$? passed
	passed=$(grep -c '^--- PASS' "$log")
	grep -E '^--- |^ok|^FAIL' "$log" >&2
	if [ $code != 0 ] || [ "$passed" = 0 ]; then
		echo "RESULT BAD  $package $pattern: exit $code, $passed passed"
		grep -vE '^=== |store_sqlite: |^--- PASS' "$log" | grep -B 40 -A 6 -E -- '--- FAIL|^panic:|DATA RACE|^#|: undefined' | head -n 300
		bad=1
	else
		echo "RESULT ok   $package $pattern: $passed passed"
	fi
}
if [ "$PART" = 2 ]; then
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
version=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml)
name="golangci-lint-$version-linux-amd64"; tmp=$(mktemp -d)
(cd "$tmp" && curl -sSfLO "https://github.com/golangci/golangci-lint/releases/download/v$version/$name.tar.gz" \
  && curl -sSfLO "https://github.com/golangci/golangci-lint/releases/download/v$version/golangci-lint-$version-checksums.txt" \
  && grep " $name.tar.gz\$" "golangci-lint-$version-checksums.txt" | sha256sum -c - && tar xzf "$name.tar.gz") || { echo "RESULT BAD no linter"; exit 1; }
echo "tested $(git rev-parse HEAD^)"; nproc; free -m | sed -n 1,3p
args=(run --timeout=30m)
# As in the workflow: 10 GB of swap, and the linter frees its memory earlier.
file="$(df --output=avail,target / /mnt | sort -n | awk 'END{print $2}')/linter.swap"
sudo fallocate -l 10G "$file" && sudo chmod 600 "$file" && sudo mkswap "$file" > /dev/null && sudo swapon "$file" || echo "NOTE no extra swap"
export GOMEMLIMIT=6GiB GOGC=50
( while sleep 5; do free -m | awk -v t="$SECONDS" 'NR==2{print "MEM " t " s: used " $3 " MB, free for use " $7 " MB"} NR==3{print "SWAP used " $3}' ; done ) > "$tmp/mem" & watch=$!
( while sleep 60; do tail -n 2 "$tmp/mem" | paste -sd' ' -; done ) & show=$!
start=$SECONDS
/usr/bin/time -v "$tmp/$name/golangci-lint" "${args[@]}" > "$tmp/out" 2> "$tmp/err"; code=$?
kill $watch $show 2>/dev/null
grep -E 'Maximum resident|Elapsed|Percent of CPU' "$tmp/err"
echo "least memory left: $(grep -oE 'free for use [0-9]+' "$tmp/mem" | awk '{print $4}' | sort -n | head -1) MB"
echo "most swap used: $(grep -oE 'SWAP used [0-9]+' "$tmp/mem" | awk '{print $3}' | sort -n | tail -1) MB"
tail -n 40 "$tmp/out"
[ $code = 0 ] && echo "RESULT ok linter without findings after $((SECONDS-start)) s" || { grep -v 'Maximum\|Page size' "$tmp/err" | tail -n 20; echo "RESULT BAD linter exit $code after $((SECONDS-start)) s"; }
exit $code
fi
git log -1 --format='tested commit %H %s' HEAD^
step 'every package loads (go list -test)' bash -c 'go list -test ./... > /dev/null'
step 'formatting' formatted
step 'go vet of all packages' go vet "${flags[@]}" ./...
for half in 1 2; do
	step "go vet of internal/indexer, half $half" go vet "${flags[@]}" -tags "gortex_indexer_sharded gortex_indexer_shard$half" ./internal/indexer
done
tests ./internal/resolver '^TestResolverVersionIsPinned$'
tests ./internal/mcp '^(TestClosedTools.*|TestContractCoreCapabilityTable.*)$'
tests ./internal/indexer '^TestDeltaWriterCapabilityChecklistIsComplete$'
for half in 1 2; do
	step "go vet of internal/mcp, half $half" go vet "${flags[@]}" -tags "gortex_mcp_sharded gortex_mcp_shard$half" ./internal/mcp
done
[ $bad = 0 ] && echo 'RESULT ok   all of part 1'
exit $bad
