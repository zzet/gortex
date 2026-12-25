#!/bin/bash
# The impact of a change ("who uses this, directly and indirectly") lists an indirect user although the first link read is only a name match,
# for one symbol and for several symbols asked at once.
# Compiles the change, runs its test with the race detector (5 times), runs it again without the change and without each part of it,
# then all tests of internal/reach, internal/analysis and internal/mcp with the race detector, go vet and the linter.
# Rule, written before the run: every "RESULT" line has to say ok. Without the change, and without each of its parts, the test must fail.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
CHANGE=$(git rev-parse HEAD^); BASE=b4f7f96e3444a23d35b4d7255b944dfc4207737b; W=internal/reach/impact_walk.go
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
OUT=$RUNNER_TEMP/out; mkdir -p "$OUT"; failed=0
say() { echo "RESULT $*"; }
clock() { printf '%dm%02ds' $((SECONDS / 60)) $((SECONDS % 60)); }
[ "$(git rev-parse "$CHANGE~2")" = $BASE ] || { say "BAD the change is not two commits on $BASE"; exit 1; }
show() {
  echo "--- which"; grep -E '^ *--- FAIL' "$OUT/last.txt" | sed -E 's/ \([0-9.]+s\)//' | sort | uniq -c | head -n 60
  echo "--- what"; grep -nE '^FAIL|^panic|^fatal error|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:|_test\.go:[0-9]+:|Error Trace:|Error:|Messages:|expected|actual' "$OUT/last.txt" | cut -c1-330 | head -n "${1:-160}"
}
passes() {
  local what=$1; shift
  if "$@" >"$OUT/last.txt" 2>&1; then say "ok   $what ($(clock)): $(grep -c '^ *--- PASS' "$OUT/last.txt") passed one by one, last line: $(tail -n 1 "$OUT/last.txt" | cut -c1-120)"
  else say "BAD  $what ($(clock))"; failed=1; show 200; echo "--- end of the output"; tail -n 30 "$OUT/last.txt" | cut -c1-400; fi
}
must_fail() {
  local what=$1 needle=$2; shift 2
  if "$@" >"$OUT/last.txt" 2>&1; then say "BAD  $what: the test passes ($(clock))"; failed=1
  elif grep -qE '^ *--- FAIL' "$OUT/last.txt" && grep -qF -- "$needle" "$OUT/last.txt"; then say "ok   $what: the test fails ($(clock))"; show 40
  else say "BAD  $what: it fails in another way ($(clock))"; failed=1; tail -n 30 "$OUT/last.txt" | cut -c1-400; fi
}
some=(go test -v -count=1 -timeout=20m -run '^TestAnalyzeImpact_NameMatchGivesWayAcrossSymbols$' ./internal/analysis/)
one=(go test -v -count=1 -timeout=20m -run '^TestAnalyzeImpact_NameMatchGivesWayToBetterEdge$' ./internal/analysis/)
echo "part ${PART:-1}, change under test: $CHANGE on $BASE"
case ${PART:-1} in
1)
  mapfile -t files < <(git diff --name-only --diff-filter=d $BASE "$CHANGE" -- '*.go'); printf 'changed: %s\n' "${files[@]}"
  passes "it compiles" go build -trimpath -o "$OUT/gortex" ./cmd/gortex/
  unformatted=$(gofmt -s -l "${files[@]}")
  if [ -z "$unformatted" ]; then say "ok   gofmt"; else say "BAD  gofmt $unformatted"; gofmt -s -d $unformatted; failed=1; fi
  passes "the test with one symbol once" "${one[@]}"
  passes "the test with two symbols once" "${some[@]}"
  passes "the impact tests, 5 times" go test "${RACE[@]}" -v -count=5 -timeout=30m -run 'Impact|Reach' ./internal/analysis/ ./internal/reach/
  git checkout -q $BASE -- $W internal/analysis/impact.go
  must_fail "without the change" "depth 2 =" "${one[@]}"
  git checkout -q "$CHANGE" -- $W internal/analysis/impact.go
  sed -i 's/if e.Kind == graph.EdgeCalls && outranks(e, c.call) {/if e.Kind == graph.EdgeCalls \&\& c.call == nil {/' $W; git diff --stat
  must_fail "without the part for the calls of a file" "depth 2 =" "${one[@]}"
  git checkout -q "$CHANGE" -- $W
  sed -i 's/if outranks(e, c.first) {/if c.first == nil {/' $W; git diff --stat
  must_fail "without the part for functions" "depth 2 =" "${one[@]}"
  git checkout -q "$CHANGE" -- $W
  sed -i 's/!NameOnly(is.Conf, is.Label)/!NameOnly(is.Conf, graph.ConfidenceLabelFor(edge.Kind, is.Conf))/' $W; git diff --stat
  must_fail "with the label by kind instead of the listed one" "depth 2 =" "${one[@]}"
  git checkout -q "$CHANGE" -- $W; git diff --quiet || { say "BAD the change isn't restored"; exit 1; }
  git checkout -q "$CHANGE^" -- internal/analysis/impact.go; git diff --cached --stat
  must_fail "without the merge of several symbols" "depth 2 =" "${some[@]}"
  for r in reach,_left_first reach,_right_first sqlite,_left_first sqlite,_right_first live,_left_first live,_right_first; do
    want=1; [ "${r%%,*}" = live ] && want=0
    n=$(grep -cE "^ *--- FAIL: TestAnalyzeImpact_NameMatchGivesWayAcrossSymbols/$r " "$OUT/last.txt")
    if [ "$n" = $want ]; then say "ok   without the merge of several symbols, $r: $([ $want = 1 ] && echo fails || echo passes)"; else say "BAD  without the merge of several symbols, $r: $n failures, expected $want"; failed=1; fi
  done
  git checkout -q "$CHANGE" -- internal/analysis/impact.go; git diff --quiet && git diff --cached --quiet || { say "BAD the change isn't restored"; exit 1; }
  passes "go vet" go vet ./internal/reach/ ./internal/analysis/
  passes "all tests of reach and analysis" go test "${RACE[@]}" -count=1 -timeout=40m ./internal/reach/ ./internal/analysis/
  url=https://github.com/golangci/golangci-lint/releases/download/v2.14.0 tar=golangci-lint-2.14.0-linux-amd64.tar.gz
  (mkdir -p "$OUT/lint" && cd "$OUT/lint" && curl -sSfLO $url/$tar && curl -sSfLO $url/golangci-lint-2.14.0-checksums.txt &&
    grep " $tar\$" golangci-lint-2.14.0-checksums.txt | sha256sum -c - && tar xzf $tar --strip-components=1)
  passes "golangci-lint" "$OUT/lint/golangci-lint" run --timeout=20m ./internal/reach/ ./internal/analysis/ ;;
2) passes "all tests of internal/mcp" env TEST_RACE=true go run ./scripts/ci-test --partition mcp ;;
esac
exit $failed
