#!/bin/bash
# Does the exact-name rule of a search over several commit layers also hold when the question is limited to one repository?
# The same small tree as in internal/query/view_candidates_layers_test.go: a base and one or two commit layers against a new index
# of the final tree. Every question is asked twice, without a limit and limited to the only repository there is, so both must give the same.
set -uo pipefail
cat > internal/query/zz_scoped_layers_test.go <<'GO'
package query

import (
	"fmt"
	"slices"
	"testing"
)

func TestScopedQuestionOverLayers(t *testing.T) {
	base := append(slices.Clone(layeredBase), layeredFiller()...)
	for layers := 1; layers <= len(layeredCommits); layers++ {
		commits := layeredCommits[:layers]
		view := newLayeredViewEngine(t, base, commits)
		fresh := newFreshEngine(t, layeredFinalTree(base, commits))
		for _, query := range []string{"ConfigLoader", "Config", "LoaderPool", "config loader"} {
			for _, scoped := range []bool{false, true} {
				opts := QueryOptions{}
				if scoped {
					opts.RepoAllow = map[string]bool{"repo": true}
				}
				want, got := candidateLanes(fresh, query, 20, opts), candidateLanes(view, query, 20, opts)
				fmt.Printf("RESULT %d commit layers | %q | limited to the repository: %v | same as a new index: %v | %d against %d entries\n", layers, query, scoped, slices.Equal(got, want), len(got), len(want))
				if !slices.Equal(got, want) {
					fmt.Printf("  layers    %v\n  new index %v\n", got, want)
				}
			}
		}
	}
}
GO
go vet ./internal/query || { echo "RESULT BAD does not compile"; exit 1; }
go test -count=1 -run 'TestScopedQuestionOverLayers|TestLayeredViewSearch' -v ./internal/query 2>&1 | tail -150
echo "RESULT exit ${PIPESTATUS[0]}"
