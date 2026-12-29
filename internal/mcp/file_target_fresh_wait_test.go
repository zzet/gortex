//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

// A file target must include a function that the awaited edit adds to the file,
// and the call must then wait for what that function needs in turn.
func TestFileTargetsIncludeAFunctionAddedDuringTheWait(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	const added = "repo/target.go::Added"
	for name, tc := range map[string]struct {
		operation string
		// callerLag is how long after the target file its caller is published.
		callerLag time.Duration
		found     func(payload map[string]any) any
	}{
		"impact":                         {"impact", 0, func(p map[string]any) any { return p["total_affected"] }},
		"guards":                         {"guards", 0, func(p map[string]any) any { return p["total"] }},
		"impact, caller published later": {"impact", 250 * time.Millisecond, func(p map[string]any) any { return p["total_affected"] }},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, mutate := explicitFreshnessFixture(t)
			s.guardRules = []config.GuardRule{{Name: "no-db", Kind: "boundary", Source: "repo/target.go", Target: "repo/db.go", Severity: "error"}}
			s.graph.AddNode(viewRepoNode("repo/db.go::Query", "Query", graph.KindFunction, "repo/db.go", 1))
			call := func(from, to, file string) {
				s.graph.AddEdge(&graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: file, Line: 2, Confidence: 1, Origin: graph.OriginASTResolved})
			}
			target, caller := s.multiIndexer.ResolveFilePath("repo/target.go"), s.multiIndexer.ResolveFilePath("repo/late.go")
			require.NoError(t, os.WriteFile(caller, []byte("package repo\n\nfunc LateCaller() { Added() }\n"), 0o644))
			watcher := s.currentWatcher().(*explicitTierWatcher)
			report := func(published ...string) {
				watcher.mu.Lock()
				defer watcher.mu.Unlock()
				watcher.paths = map[string]indexer.MutationTierState{}
				for _, path := range []string{target, caller} {
					state := indexer.MutationTierState{Generation: 1, AckAt: time.Now(), FileGraphAt: time.Now()}
					for _, done := range published {
						if done == path {
							state.RelationsAt = time.Now()
						}
					}
					watcher.paths[path] = state
				}
			}
			request := func() map[string]any {
				return freshLabelArgs(map[string]any{"operation": tc.operation, "target": map[string]any{"file": "repo/target.go"}}, 20*time.Second)
			}
			require.Zero(t, tc.found(resultJSON(t, callFacadeThroughMiddleware(t, s, t.Context(), "change", request()))))

			report()
			published := make(chan struct{})
			go func() {
				defer close(published)
				time.Sleep(200 * time.Millisecond)
				mutate()
				s.graph.AddNode(viewRepoNode(added, "Added", graph.KindFunction, "repo/target.go", 5))
				call(added, "repo/db.go::Query", "repo/target.go")
				if tc.callerLag > 0 {
					report(target)
					time.Sleep(tc.callerLag)
					mutate()
				}
				s.graph.AddNode(viewRepoNode("repo/late.go::LateCaller", "LateCaller", graph.KindFunction, "repo/late.go", 1))
				call("repo/late.go::LateCaller", added, "repo/late.go")
				report(target, caller)
			}()
			res := callFacadeThroughMiddleware(t, s, t.Context(), "change", request())
			<-published
			fields := requireFreshLabels(t, res)
			payload := resultJSON(t, res)
			require.Equal(t, float64(1), tc.found(payload), "the function added during the wait is missing: %v", payload)
			require.Equal(t, true, fields["fresh"], "%v", fields)
			require.GreaterOrEqual(t, fields["waited_ms"], float64(100)+float64(tc.callerLag.Milliseconds()), "the label must carry the whole wait")
		})
	}
}
