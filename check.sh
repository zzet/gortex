#!/bin/bash
# What does a save cost that adds a field to a type whose name very many parameters have? With the change and without it, two rounds.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
base=4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1
[ "$(git rev-parse HEAD^^)" = $base ] || { echo "RESULT BAD the change is not one commit on the base"; exit 1; }
code=(internal/indexer/member_links.go internal/indexer/incremental_batch.go internal/indexer/capability_prior.go)
log=$(mktemp); bad=0
cat > internal/indexer/type_name_cost_test.go <<'GOFILE'
package indexer

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// A package with a type client, and others whose functions have a parameter of that name. Every save adds a new field to a type:
// to client, and to one that shares its name with nothing.
func typeNameCostFiles(params int) map[string]string {
	files := map[string]string{
		"go.mod":        "module example.test/cost\n\ngo 1.24\n",
		"hub/client.go": "package hub\n\ntype client struct{ first string }\n",
		"hub/alone.go":  "package hub\n\ntype alone struct{ first string }\n",
	}
	for f := range params / 100 {
		var b strings.Builder
		fmt.Fprintf(&b, "package p%d\n", f)
		for i := range 100 {
			fmt.Fprintf(&b, "\nfunc F%d(client int) int { return client + %d }\n", i, i)
		}
		files[fmt.Sprintf("p%d/funcs.go", f)] = b.String()
	}
	return files
}

func typeNameCost(what string, save func(path, content string)) {
	took := map[string][]time.Duration{}
	for i := range 13 {
		for _, name := range []string{"client", "alone"} {
			from := time.Now()
			save("hub/"+name+".go", fmt.Sprintf("package hub\n\ntype %s struct{ first, other%d string }\n", name, i))
			if i > 1 {
				took[name] = append(took[name], time.Since(from))
			}
		}
	}
	for _, name := range []string{"client", "alone"} {
		all := took[name]
		slices.Sort(all)
		fmt.Printf("COST %s, a field for %s: median %v, slowest %v\n", what, name, all[len(all)/2].Round(100*time.Microsecond), all[len(all)-1].Round(100*time.Microsecond))
	}
}

func TestTypeNameCost(t *testing.T) {
	for _, params := range []int{1000, 2000, 3000, 10000} {
		what := fmt.Sprintf("%d parameters", params)
		t.Run(what, func(t *testing.T) {
			r := newLinkRepo(t, typeNameCostFiles(params))
			named := map[graph.NodeKind]int{}
			for _, n := range r.store.FindNodesByName("client") {
				named[n.Kind]++
			}
			fmt.Printf("NAMED %s: %v nodes are named client\n", what, named)
			typeNameCost(what, func(path, content string) { r.save(map[string]string{path: content}) })
		})
	}
	for _, params := range []int{1000, 2000, 3000, 10000} {
		what := fmt.Sprintf("linked worktree, %d parameters", params)
		t.Run(what, func(t *testing.T) {
			f, _, l := mcpChainFixture(t, typeNameCostFiles(params), false)
			typeNameCost(what, func(path, content string) {
				mcpEdit(t, l, f, func() { builderWriteFile(t, f.worktree, path, content) })
			})
		})
	}
}
GOFILE
for round in 1 2; do
  versions="before after"; [ $round = 2 ] && versions="after before"
  for version in $versions; do
    for f in "${code[@]}"; do if [ $version = before ]; then git show $base:$f > $f; else git show HEAD:$f > $f; fi; done
    go test -count=1 -timeout 40m -run '^TestTypeNameCost$' -v ./internal/indexer > "$log" 2>&1 || { echo "RESULT BAD cost, $version"; tail -30 "$log"; bad=1; }
    grep -E '^NAMED' "$log" | sort -u
    grep '^COST' "$log" | sort | sed "s/^COST/COST $version, round $round:/"
  done
done
[ $bad = 0 ] && echo "RESULT ok   cost measured"
exit $bad
