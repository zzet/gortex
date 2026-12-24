#!/bin/bash
# How large does the log of the database get while edits never leave a gap, and is it reset before the writes end? The same writes run
# against v0.64.14 and against the commit below this branch's own one ("new"), taking turns, on Windows with the default temp folder,
# where the stores of users are too: 10 times each with small sizes (15 s, the clean-up starts at 16 MiB), 5 times each with the sizes
# the daemon uses (60 s, 256 MiB). Then 5 times each with small sizes on the other disk, which our CI uses.
# Rule, written before the numbers, for the default temp folder: "new" is clearly worse when its largest log (middle of the runs) is
# more than 1.25 x that of v0.64.14 at either size, or when at least 3 fewer of its 10 small runs (2 fewer of its 5 large ones) had a
# reset before the writes ended. The other disk is only printed.
set -uo pipefail
export LC_ALL=C
SMALL=${SMALL:-10}; LARGE=${LARGE:-5}; OTHER=${OTHER:-5}
T=$(mktemp -d); S=internal/graph/store_sqlite; here=$PWD
step() { echo "== $(date '+%T') $*"; }
go version; git log --format='  %h %s' -1 'HEAD^'; echo "temp folder: ${TEMP:-$T}, other disk: ${RUNNER_TEMP:-$T}"
git fetch -q --no-tags origin refs/tags/v0.64.14:refs/tags/v0.64.14 2> /dev/null
git -c core.longpaths=true worktree add -q --detach ../old v0.64.14 || { echo "RESULT BAD, v0.64.14 can't be checked out"; exit 1; }
cat > "$T/measure.go" <<'EOF_GO'
package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The writes of TestPerformanceReclaimBoundsTheLogUnderOverlappingAnnouncements,
// with functions that both versions have. It only measures.
func TestMeasureLogGrowth(t *testing.T) {
	runFor, pause, slow := 15*time.Second, 160*time.Millisecond, time.Duration(1)
	if os.Getenv("MEASURE_SIZE") == "daemon" {
		runFor, pause, slow = 60*time.Second, 38*time.Millisecond, 4
	} else {
		setCopyBudget(t, 128<<20, 1<<20, 0)
		t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "16")
		t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_CEILING_MB", "128")
		setWALReclaimCadence(t, 1250*time.Millisecond, 1250*time.Millisecond, 1250*time.Millisecond)
	}
	s, path := openWALReclaimStore(t)
	defer func() { _ = s.Close() }()
	seedWALChurnTable(t, s)
	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	loop := func(n int, body func(worker int)) {
		for w := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration(w) * 60 * time.Millisecond)
				for {
					select {
					case <-stop:
						return
					default:
					}
					body(w)
				}
			}()
		}
	}
	loop(8, func(int) {
		release := s.AnnounceWrite()
		time.Sleep(slow * 500 * time.Millisecond)
		release()
	})
	loop(5, func(w int) {
		hold := slow * time.Duration(10+15*w) * time.Millisecond
		if w == 4 {
			hold = slow * 900 * time.Millisecond
		}
		if tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true}); err == nil {
			var n int
			_ = tx.QueryRow(`SELECT count(*) FROM wal_churn WHERE id % 97 = 0`).Scan(&n)
			time.Sleep(hold)
			_ = tx.Rollback()
		}
		time.Sleep(4 * hold)
	})
	var largest, resets int64
	var writes int
	var slowest, first time.Duration
	begin := time.Now()
	for time.Since(begin) < runFor {
		before := time.Now()
		require.NoError(t, churnWriteOnce(s, writes))
		slowest = max(slowest, time.Since(before))
		writes++
		largest = max(largest, walFileSize(path+"-wal"))
		if resets = s.WALReclaimStats().Resets; resets > 0 && first == 0 {
			first = time.Since(begin)
		}
		time.Sleep(pause)
	}
	close(stop)
	wg.Wait()
	fmt.Printf("MEASURED writes %d largest %.1f resets %d first %.1f slowest %.2f\n", writes, float64(largest)/(1<<20), resets, first.Seconds(), slowest.Seconds())
}
EOF_GO
step "two test programs"
for v in old new; do
  dir=$here; [ $v = old ] && dir=$here/../old
  cp "$T/measure.go" "$dir/$S/log_growth_measure_test.go"
  (cd "$dir" && go test -c -o "$T/$v.exe" ./$S) || { echo "RESULT BAD, the program for $v doesn't build"; exit 1; }
done
cmp -s "$T/old.exe" "$T/new.exe" && { echo "RESULT BAD, both programs are the same"; exit 1; }
one() { # where, size, version, folder for the store
  local dir=$here rc line; [ $3 = old ] && dir=$here/../old
  if [ -n "${4:-}" ]; then
    (cd "$dir/$S" && TMP=$4 TEMP=$4 TMPDIR=$4 MEASURE_SIZE=$2 "$T/$3.exe" -test.run '^TestMeasureLogGrowth$' -test.count=1 -test.v -test.timeout 5m) > "$T/out.txt" 2>&1; rc=$?
  else
    (cd "$dir/$S" && MEASURE_SIZE=$2 "$T/$3.exe" -test.run '^TestMeasureLogGrowth$' -test.count=1 -test.v -test.timeout 5m) > "$T/out.txt" 2>&1; rc=$?
  fi
  line=$(grep -m1 '^MEASURED' "$T/out.txt")
  if [ $rc != 0 ] || [ -z "$line" ]; then echo "RESULT BAD, $1 $2 $3 failed, code $rc"; tail -20 "$T/out.txt" | cut -c1-300; line="MEASURED failed"; fi
  echo "$1 $2 $3 $line" | tee -a "$T/all.txt"
}
turns() { # where, size, number, folder
  local i
  for i in $(seq 1 "$3"); do
    if [ $((i % 2)) = 1 ]; then one $1 $2 old "${4:-}"; one $1 $2 new "${4:-}"; else one $1 $2 new "${4:-}"; one $1 $2 old "${4:-}"; fi
  done
}
step "default temp folder, small sizes"; turns default small "$SMALL"
step "default temp folder, sizes of the daemon"; turns default daemon "$LARGE"
if [ -n "${RUNNER_TEMP:-}" ]; then step "other disk, small sizes"; mkdir -p "$RUNNER_TEMP/log"; turns other small "$OTHER" "$RUNNER_TEMP/log"; fi
step "summary"
grep -q 'MEASURED failed' "$T/all.txt" && { echo "RESULT BAD, some runs failed"; exit 1; }
summary() { # where, size -> prints; sets worse
  local v out
  for v in old new; do
    awk -v a=$1 -v b=$2 -v v=$v '$1 == a && $2 == b && $3 == v { n++; x[n] = $8 + 0; w[n] = $6 + 0; if ($10 > 0) { r++; f[r] = $12 + 0 }; if ($14 + 0 > s) s = $14 + 0 }
      function order(y, m,  i, j, t) { for (i = 1; i <= m; i++) for (j = i + 1; j <= m; j++) if (y[j] < y[i]) { t = y[i]; y[i] = y[j]; y[j] = t } }
      END { order(x, n); order(w, n); order(f, r + 0); m = int((n + 1) / 2)
        printf "RESULT %s, %s, %s: %d runs, largest log in MiB %.1f (%.1f to %.1f), %d writes, reset before the end in %d runs%s, slowest write %.2f s\n", (a == "default" ? "default temp folder" : "other disk"), (b == "small" ? "small sizes" : "sizes of the daemon"), (v == "old" ? "v0.64.14" : "new"), n, x[m], x[1], x[n], w[m], r, (r ? sprintf(" (first one after %.1f s in the middle)", f[int((r + 1) / 2)]) : ""), s
        printf "SUM %s %d\n", x[m], r }' "$T/all.txt" > "$T/$v.sum" || cat "$T/$v.sum"
    grep '^RESULT' "$T/$v.sum"
  done
  read -r _ xo ro < <(grep '^SUM' "$T/old.sum"); read -r _ xn rn < <(grep '^SUM' "$T/new.sum")
  verdict=$(awk -v xo=$xo -v ro=$ro -v xn=$xn -v rn=$rn -v least=$3 'BEGIN { printf "%.2f x, %s", xn / xo, (xn > 1.25 * xo || ro - rn >= least) ? "CLEARLY WORSE" : "not clearly worse" }')
  echo "RESULT ${4:-rule} $1 $2: largest log $verdict"
}
summary default small 3; summary default daemon 2
grep -q '^other' "$T/all.txt" && summary other small 2 "only printed,"
step "end"
