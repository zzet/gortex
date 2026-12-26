#!/usr/bin/env bash
# One daemon test, with the change (this commit) and without it (the parent
# pull request's head), in turns on the same busy machine.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
base=0a866b6eb40852f690aa29aa4f9b767c3d402b2a
git log -1 --format='with the change: %H' HEAD^
git worktree add -q --detach ../without "$base" || exit 2
root=$PWD
go test -c -trimpath -race -o /tmp/with.test ./cmd/gortex || exit 2
(cd ../without && go test -c -trimpath -race -o /tmp/without.test ./cmd/gortex) || exit 2
busy=$((PART * 4))
echo "$(nproc) processors, $busy busy processes"
for _ in $(seq $busy); do sh -c 'while :; do :; done' & done
trap 'kill $(jobs -p) 2>/dev/null' EXIT
one() {
	dir=$root; [ "$1" = without ] && dir=$root/../without
	(cd "$dir/cmd/gortex" && timeout 300 "/tmp/$1.test" -test.v -test.run '^TestDispatcher_BulkWindowSameSession$' > /tmp/one.log 2>&1)
	code=$?
	echo "$1 $2 exit $code $(grep -oE 'closed get_symbol_source: [0-9.]+[mµ]?s' /tmp/one.log | cut -d' ' -f3 | tr '\n' ' ') failed: $(grep -oE -- '--- FAIL: [^ ]+' /tmp/one.log | cut -c11- | tail -n 1)" | tee -a /tmp/all.log
}
end=$((SECONDS + 3600))
for i in $(seq 24); do
	[ $SECONDS -gt $end ] && break
	if [ $((i % 2)) = 0 ]; then one with "$i"; one without "$i"; else one without "$i"; one with "$i"; fi
done
for w in with without; do
	echo "RESULT $w: $(grep -c "^$w " /tmp/all.log) runs, $(grep "^$w " /tmp/all.log | grep -vc 'exit 0') red"
done
