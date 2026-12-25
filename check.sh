#!/bin/bash
# A save that adds a Go field looks up again the uses that may mean it (#2736).
# Part 1: format, vet, linter, the new tests five times with the race detector, and once without the change, where they have to fail.
# Parts 2 to 5: the whole packages, with the same runner and settings as the full suite. Part 6: what the additional look-up costs a save.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
base=4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1
[ "$(git rev-parse HEAD^^)" = $base ] || { echo "RESULT BAD not one commit on the release candidate"; exit 1; }
code=(internal/indexer/member_links.go internal/indexer/incremental_batch.go internal/indexer/capability_prior.go)
tests='^(TestFieldUsesFindATypeDeclaredInALaterSave|TestAddedFieldLeavesConfirmedUses|TestWorktreeFieldUsesFindATypeDeclaredInALaterSave)$'
race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
log=$(mktemp); bad=0
step() { # <name> <command...>
  local name=$1 from=$SECONDS; shift
  if "$@" > "$log" 2>&1; then echo "RESULT ok   $name ($((SECONDS - from)) s)"; tail -n 6 "$log"; return 0; fi
  bad=1; echo "RESULT BAD  $name ($((SECONDS - from)) s)"
  grep -nE -- '--- FAIL|^FAIL|^panic|DATA RACE|\.go:[0-9]+:[0-9]+: ' "$log" | head -60
  grep -A40 'Error Trace' "$log" | cut -c1-400 | head -300
  tail -n 30 "$log" | cut -c1-400
}
vet() { go build ./... && for n in 1 2; do go vet -tags "gortex_indexer_sharded gortex_indexer_shard$n" ./internal/indexer || return 1; done; }
format() { local out; out=$(gofmt -l internal/indexer); echo "$out"; [ -z "$out" ]; }
lint() { go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 && GOMEMLIMIT=6GiB "$(go env GOPATH)/bin/golangci-lint" run --timeout=15m ./internal/indexer/...; }
case $PART in
1)
  step "format" format
  step "build, vet of both halves" vet
  step "the new tests, five times, race detector" go test "${race[@]}" -count=5 -timeout 40m -run "$tests" ./internal/indexer
  step "the other tests of moved types" go test "${race[@]}" -count=1 -timeout 30m -run 'Link|Moved|Restub|Field|Capability' ./internal/indexer
  step "linter" lint
  git show $base:${code[0]} > ${code[0]}; git show $base:${code[1]} > ${code[1]}; git show $base:${code[2]} > ${code[2]}
  go test -count=1 -timeout 30m -run "$tests" ./internal/indexer > "$log" 2>&1
  echo "without the change, failed:"; grep -oE -- '--- FAIL: [^ ]+' "$log" | sort | cut -c11-
  echo "without the change, passed:"; go test -count=1 -v -timeout 30m -run "$tests" ./internal/indexer 2>/dev/null | grep -oE -- '--- PASS: [^ ]+' | sort | cut -c11-
  for t in TestFieldUsesFindATypeDeclaredInALaterSave TestAddedFieldLeavesConfirmedUses TestWorktreeFieldUsesFindATypeDeclaredInALaterSave; do
    if grep -q -- "--- FAIL: $t " "$log"; then echo "RESULT ok   $t fails without the change"; else echo "RESULT BAD  $t doesn't notice that the change is gone"; bad=1; fi
  done
  exit $bad;;
6)
  cat > internal/indexer/added_field_cost_test.go <<'GOFILE'
package indexer

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// A package with a field Name that many functions read, and saves that add a new type with a field Name (or another name) to it.
func TestAddedFieldCost(t *testing.T) {
	for _, reads := range []int{1000, 5000, 15000, 40000} {
		files := map[string]string{
			"go.mod":     "module example.test/cost\n\ngo 1.24\n",
			"hub/hub.go": "package hub\n\ntype Hub struct{ Name string }\n",
		}
		for f := range reads / 500 {
			var b strings.Builder
			b.WriteString("package hub\n")
			for i := range 500 {
				fmt.Fprintf(&b, "\nfunc Read%d_%d(h *Hub) string { return h.Name }\n", f, i)
			}
			files[fmt.Sprintf("hub/reads%d.go", f)] = b.String()
		}
		r := newLinkRepo(t, files)
		took := map[string][]time.Duration{}
		for i := range 11 {
			for _, field := range []string{"Name", fmt.Sprintf("Other%d", i)} {
				kind := "a field of the common name"
				if field != "Name" {
					kind = "a field of a new name"
				}
				content := fmt.Sprintf("package hub\n\ntype New%s%d struct{ %s string }\n", field, i, field)
				from := time.Now()
				r.save(map[string]string{fmt.Sprintf("hub/new%s%d.go", strings.ToLower(field), i): content})
				if i > 0 {
					took[kind] = append(took[kind], time.Since(from))
				}
			}
		}
		for kind, all := range took {
			slices.Sort(all)
			fmt.Printf("COST %d reads, a save that adds %s: median %v, slowest %v\n", reads, kind, all[len(all)/2].Round(time.Millisecond), all[len(all)-1].Round(time.Millisecond))
		}
	}
}
GOFILE
  for round in 1 2; do
    for version in before after; do
      for f in "${code[@]}"; do if [ $version = before ]; then git show $base:$f > $f; else git show HEAD:$f > $f; fi; done
      go test -count=1 -timeout 50m -run '^TestAddedFieldCost$' -v ./internal/indexer > "$log" 2>&1 || { echo "RESULT BAD cost, $version"; tail -30 "$log"; bad=1; }
      grep '^COST' "$log" | sort | sed "s/^COST/COST $version, round $round:/"
    done
  done
  [ $bad = 0 ] && echo "RESULT ok   cost measured"
  exit $bad;;
*)
  groups=(- - indexer:1/2 indexer:2/2 mcp store); group=${groups[$PART]}
  export TEST_RACE=true GORTEX_TEST_DEEP=1
  go run ./scripts/ci-test --partition "$group" > "$log" 2>&1; code=$?
  echo "== failed tests, with the lines before them"
  grep -vE 'store_sqlite: |^=== (RUN|PAUSE|CONT)|"level":"(debug|info)"' "$log" | grep -B 40 -A 6 -- '--- FAIL' | cut -c1-400 | tail -n 400
  if [ $code = 0 ]; then echo "RESULT ok   $group: exit 0, $(grep -c -- '--- PASS' "$log") tests listed as passed"
  else echo "RESULT BAD  $group: exit $code, failed: $(grep -oE -- '--- FAIL: [^ ]+' "$log" | sort -u | cut -c11- | tr '\n' ' ')"; tail -n 60 "$log" | cut -c1-300; fi
  exit $code;;
esac
