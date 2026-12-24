#!/bin/bash
# TestEdgeTextCacheLoadsOnUse failed beside other tests and passed alone. A read of all edges can ask for two loads of the texts, and the
# second one sets the counter back to 0 while the test compares it. The patch below repairs the test. Both versions run 300 times with
# race, in turns of 50, while three other processes repeat the other tests of the edge texts, so that processors and disk are busy.
# Rule, written before the numbers: the repaired test fails 0 of 300 times. How often the old one fails, and where, is only printed.
# Then the repaired test has to notice two deliberate mistakes.
set -uo pipefail
export LC_ALL=C
ROUNDS=${ROUNDS:-6}; EACH=${EACH:-50}; T=$(mktemp -d); S=./internal/graph/store_sqlite; F=$S/edge_text_cache_test.go; bad=0
NAME=TestEdgeTextCacheLoadsOnUse
FLAGS=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
step() { echo "== $(date '+%T') $*"; }
result() { echo "RESULT $1: $2"; [ "$2" = "${2#FAIL}" ] || bad=1; }
go version; git log --format='  %h %s' -1 'HEAD^'
step "two test programs"
go test -c "${FLAGS[@]}" -o "$T/old" $S || { echo "RESULT BAD, the old version doesn't build"; exit 1; }
cat > "$T/change.patch" <<'EOF_PATCH'
diff --git a/internal/graph/store_sqlite/edge_text_cache_test.go b/internal/graph/store_sqlite/edge_text_cache_test.go
index 87f7d7ad4..b4bb6c749 100644
--- a/internal/graph/store_sqlite/edge_text_cache_test.go
+++ b/internal/graph/store_sqlite/edge_text_cache_test.go
@@ -228,13 +228,24 @@ func TestEdgeTextCacheLoadsOnUse(t *testing.T) {
 	}
 	require.Eventually(t, loaded(0), 10*time.Second, time.Millisecond)
 	first := loader.loaded.Load()
-	lookups := loader.lookups.Load()
-	s.AllEdges()
-	require.Equal(t, lookups, loader.lookups.Load(), "every text is in memory")
+	// The read that asked for this load can ask for another one before it ends,
+	// and the end of a load sets lookups back to 0.
+	require.Eventually(t, func() bool {
+		lookups := loader.lookups.Load()
+		s.AllEdges()
+		return loader.lookups.Load() == lookups
+	}, 10*time.Second, time.Millisecond, "every text is in memory")
 
 	require.NoError(t, s.AddBatchChecked(nil, edgeTextEdges("second", 3000)))
 	require.Eventually(t, loaded(first.symbols.last), 10*time.Second, time.Millisecond)
 
+	// Without the worker no load that is still running replaces full. A read that
+	// wants one leaves a request in wake.
+	s.stopEdgeTextWorker()
+	for len(loader.wake) > 0 {
+		<-loader.wake
+	}
+	loader.lookups.Store(0)
 	full := *loader.loaded.Load()
 	full.full = true
 	loader.loaded.Store(&full)
@@ -243,7 +254,7 @@ func TestEdgeTextCacheLoadsOnUse(t *testing.T) {
 		s.AllEdges()
 	}
 	require.Greater(t, loader.lookups.Load(), int64(edgeTextLoadAfter))
-	require.Same(t, &full, loader.loaded.Load())
+	require.Empty(t, loader.wake, "no load for texts over the limit")
 }
 
 func TestEdgeTextCacheSetting(t *testing.T) {
EOF_PATCH
git apply "$T/change.patch" || { echo "RESULT BAD, the change doesn't apply"; exit 1; }
git add -A; git diff --cached --stat | tail -2
go test -c "${FLAGS[@]}" -o "$T/new" $S || { echo "RESULT BAD, the new version doesn't build"; exit 1; }
cmp -s "$T/old" "$T/new" && { echo "RESULT BAD, both programs are the same"; exit 1; }
[ -z "$(gofmt -s -l $F)" ] && result "gofmt" PASS || result "gofmt" "FAIL: $(gofmt -s -d $F | head -20)"
go vet $S > "$T/vet.txt" 2>&1 && result "vet" PASS || { result "vet" FAIL; head -20 "$T/vet.txt"; }
others='EdgeText|EdgeKey|KeySweep|EdgesOfIDsWithoutTheirIndex|LostText'
beside() { # number: repeats the other tests of the edge texts until the file "stop" is there
  local n=0 f=0
  while [ ! -e "$T/stop" ]; do
    (cd $S && "$T/new" -test.run "$others" -test.skip "^$NAME\$" -test.count=1 -test.v -test.timeout 10m) > "$T/beside-$1.txt" 2>&1 || { f=$((f+1)); grep -E '^--- FAIL|panic' "$T/beside-$1.txt" | sed 's/^/  beside: /' | head -5; }
    n=$((n+1))
  done
  echo "  process $1 beside it: $n rounds, $f with a failure, $(grep -c '^--- PASS' "$T/beside-$1.txt") tests passed in the last one"
}
step "300 times each, in turns"
for i in 1 2 3; do beside $i & done
for round in $(seq 1 "$ROUNDS"); do
  order="old new"; [ $((round % 2)) = 0 ] && order="new old"
  for v in $order; do
    t=$SECONDS
    (cd $S && "$T/$v" -test.run "^$NAME\$" -test.count="$EACH" -test.v -test.timeout 20m) >> "$T/$v.txt" 2>&1
    echo "  round $round, $v: exit code $?, $((SECONDS-t)) s"
  done
done
touch "$T/stop"; wait
tell() { # version
  local p f; p=$(grep -c "^--- PASS: $NAME " "$T/$1.txt"); f=$(grep -c "^--- FAIL: $NAME " "$T/$1.txt")
  echo "$1: $p passed, $f failed, data races $(grep -c 'DATA RACE' "$T/$1.txt")"
}
step "numbers"
for v in old new; do
  tell $v; echo "  failed lines:"; grep -oE '^ +edge_text_cache_test.go:[0-9]+: *$' "$T/$v.txt" | sort | uniq -c
  echo "  numbers compared:"; grep -E '^[[:space:]]*(Error: |expected: |actual  ?: |Messages: )' "$T/$v.txt" | sed -E 's/^[[:space:]]+//; s/[[:space:]]+/ /g' | sort | uniq -c | sort -rn | head -40
done
N=$((ROUNDS * EACH)); p=$(grep -c "^--- PASS: $NAME " "$T/new.txt")
[ "$p" = "$N" ] && ! grep -qE '^--- FAIL|DATA RACE|^panic' "$T/new.txt" && result "the repaired test" "PASS, $p of $N passed" || { result "the repaired test" "FAIL, $p of $N passed"; grep -nE -A12 '^ +edge_text_cache_test.go:[0-9]+' "$T/new.txt" | head -60; }
o=$(grep -c "^--- FAIL: $NAME " "$T/old.txt"); echo "RESULT the old test: $o of $N failed"
step "two deliberate mistakes"
mistake() { # name, file, sed expression, text that has to be among the failures
  cp "$2" "$T/kept.go"; sed -i -E "$3" "$2"
  cmp -s "$2" "$T/kept.go" && { result "$1" "FAIL, the mistake wasn't made"; return; }
  if go test -c "${FLAGS[@]}" -o "$T/mistake" $S > "$T/build.txt" 2>&1; then
    (cd $S && "$T/mistake" -test.run "^$NAME\$" -test.count=5 -test.v -test.timeout 10m) > "$T/m.txt" 2>&1
    f=$(grep -c "^--- FAIL: $NAME " "$T/m.txt"); m=$(grep -cE "Messages:.*$4" "$T/m.txt")
    [ "$f" = 5 ] && [ "$m" = 5 ] && result "$1" "PASS, noticed 5 of 5 times" || { result "$1" "FAIL, noticed $f of 5 times, $m for the expected reason"; tail -30 "$T/m.txt" | cut -c1-200; }
  else result "$1" "FAIL, doesn't build"; head -10 "$T/build.txt"; fi
  cp "$T/kept.go" "$2"
}
mistake "texts over the limit are asked for again" $S/edge_text_cache.go 's/texts != nil \&\& texts.full/texts != nil \&\& false \&\& texts.full/' "no load for texts over the limit"
mistake "reads don't use the loaded texts" $S/edge_text_cache.go 's/^(\t\tif loaded := s\.edgeTextLoader\.loaded\.Load\(\); loaded != nil) \{/\1 \&\& loaded.symbols.last < 0 {/' "every text is in memory"
step "lint"
if [ -z "${NOLINT:-}" ]; then
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 && "$(go env GOPATH)/bin/golangci-lint" run --timeout 20m $S/... > "$T/lint.txt" 2>&1 && result lint "PASS: $(tail -1 "$T/lint.txt")" || { result lint FAIL; tail -40 "$T/lint.txt"; }
fi
step "end, code $bad"; exit $bad
