//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

const contractWaitTarget = "repo/target.go::Target"

// contractWaitFixture is a watched primary. pend reports an edit of the
// target's file as unpublished; publish adds a caller of the target and ends
// that state.
func contractWaitFixture(t *testing.T) (s *Server, pend, publish func()) {
	t.Helper()
	s, _, mutate := explicitFreshnessFixture(t)
	watcher := s.currentWatcher().(*explicitTierWatcher)
	path := s.multiIndexer.ResolveFilePath("repo/target.go")
	generation := uint64(0)
	report := func(published bool) {
		state := indexer.MutationTierState{Generation: generation, AckAt: time.Now(), FileGraphAt: time.Now()}
		if published {
			state.RelationsAt = time.Now()
		}
		watcher.mu.Lock()
		defer watcher.mu.Unlock()
		watcher.paths = map[string]indexer.MutationTierState{path: state}
	}
	pend = func() {
		generation++
		report(false)
	}
	publish = func() {
		mutate()
		s.graph.AddNode(viewRepoNode("repo/late.go::LateCaller", "LateCaller", graph.KindFunction, "repo/late.go", 1))
		s.graph.AddEdge(&graph.Edge{From: "repo/late.go::LateCaller", To: contractWaitTarget, Kind: graph.EdgeCalls,
			FilePath: "repo/late.go", Line: 2, Confidence: 1, Origin: graph.OriginASTResolved})
		report(true)
	}
	return s, pend, publish
}

func contractWaitArgs(source map[string]any, wait time.Duration) map[string]any {
	return map[string]any{"operation": "contract", "source": source, "output": map[string]any{"format": "json"},
		"require_fresh": true, "wait_deadline": time.Now().Add(wait).Format(time.RFC3339Nano)}
}

// stubContractDiff makes source=diff report the target and counts how often
// the change is read. during runs inside each read.
func stubContractDiff(t *testing.T, during func(read int)) (reads *int) {
	t.Helper()
	reads = new(int)
	prev := contractGitDiffFn
	t.Cleanup(func() { contractGitDiffFn = prev })
	contractGitDiffFn = func(context.Context, graph.Reader, string, string, string, string) (*analysis.DiffResult, error) {
		*reads++
		during(*reads)
		return &analysis.DiffResult{
			ChangedSymbols: []analysis.ChangedSymbol{{ID: contractWaitTarget, Name: "Target", Kind: string(graph.KindFunction), FilePath: "repo/target.go"}},
			ChangedFiles:   []string{"repo/target.go"},
		}, nil
	}
	return reads
}

func TestChangeContractReadsTheGraphItWaitedFor(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	for name, source := range map[string]map[string]any{
		"symbols": {"source": "symbols", "symbols": contractWaitTarget},
		"ranges":  {"source": "ranges", "ranges": []any{map[string]any{"file": "repo/target.go", "start_line": 1, "end_line": 1}}},
	} {
		t.Run(name, func(t *testing.T) {
			s, pend, publish := contractWaitFixture(t)
			pend()
			published := make(chan struct{})
			go func() {
				defer close(published)
				time.Sleep(200 * time.Millisecond)
				publish()
			}()
			res := callFacadeThroughMiddleware(t, s, t.Context(), "change", contractWaitArgs(source, 20*time.Second))
			<-published
			require.False(t, res.IsError, resultText(res))
			payload := resultJSON(t, res)
			require.Len(t, payload["changed_symbols"], 1, resultText(res))
			require.Equal(t, float64(1), payload["blast"].(map[string]any)["total_affected"], "the caller published during the wait is missing")
			require.NotContains(t, payload, "graph_freshness")
			require.NotContains(t, payload, "pending_files")
		})
	}
}

func TestChangeContractReadsAgainOnlyAfterASuccessfulWait(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	diff := map[string]any{"source": "diff"}
	call := func(t *testing.T, s *Server, args map[string]any) map[string]any {
		t.Helper()
		res := callFacadeThroughMiddleware(t, s, t.Context(), "change", args)
		require.False(t, res.IsError, resultText(res))
		return resultJSON(t, res)
	}
	t.Run("nothing pending", func(t *testing.T) {
		s, _, _ := contractWaitFixture(t)
		reads := stubContractDiff(t, func(int) {})
		require.NotContains(t, call(t, s, contractWaitArgs(diff, 20*time.Second)), "graph_freshness")
		require.Equal(t, 1, *reads)
	})
	t.Run("published before the wait began", func(t *testing.T) {
		s, pend, publish := contractWaitFixture(t)
		pend()
		// The read has already started when the edit lands.
		reads := stubContractDiff(t, func(read int) {
			if read == 1 {
				publish()
			}
		})
		require.NotContains(t, call(t, s, contractWaitArgs(diff, 20*time.Second)), "graph_freshness")
		require.Equal(t, 2, *reads)
	})
	t.Run("another edit during the second read", func(t *testing.T) {
		s, pend, publish := contractWaitFixture(t)
		pend()
		reads := stubContractDiff(t, func(read int) {
			if read == 1 {
				publish()
			} else {
				pend()
			}
		})
		payload := call(t, s, contractWaitArgs(diff, 20*time.Second))
		require.Equal(t, "pending", payload["graph_freshness"])
		require.Equal(t, false, payload["complete"])
		require.Equal(t, 2, *reads)
	})
	t.Run("wait expired", func(t *testing.T) {
		s, pend, _ := contractWaitFixture(t)
		pend()
		reads := stubContractDiff(t, func(int) {})
		payload := call(t, s, contractWaitArgs(diff, 250*time.Millisecond))
		require.Equal(t, "pending", payload["graph_freshness"])
		require.Equal(t, 1, *reads)
	})
	t.Run("not asked to wait", func(t *testing.T) {
		s, pend, publish := contractWaitFixture(t)
		pend()
		reads := stubContractDiff(t, func(int) { publish() })
		args := contractWaitArgs(diff, 0)
		delete(args, "require_fresh")
		delete(args, "wait_deadline")
		require.Equal(t, "pending", call(t, s, args)["graph_freshness"])
		require.Equal(t, 1, *reads)
	})
}
