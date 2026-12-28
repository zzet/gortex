//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

// detectLabelFixture is a watched primary with one uncommitted edit in
// edit.go. mutate publishes an accepted change to its graph.
func detectLabelFixture(t *testing.T) (s *Server, watcher *explicitTierWatcher, edited string, mutate func()) {
	t.Helper()
	s, _, mutate = explicitFreshnessFixture(t)
	watcher = s.currentWatcher().(*explicitTierWatcher)
	root, known := s.multiIndexer.RepoRoot("repo")
	require.True(t, known)
	checkoutMutationGit(t, root, "init", "--initial-branch=main")
	checkoutMutationGit(t, root, "add", "edit.go", "keep.go")
	checkoutMutationGit(t, root, "-c", "user.name=Gortex Test", "-c", "user.email=test@gortex.invalid", "commit", "-q", "-m", "base")
	edited = filepath.Join(root, "edit.go")
	require.NoError(t, os.WriteFile(edited, []byte("package repo\n\nfunc Old() { println() }\n"), 0o644))
	return s, watcher, edited, mutate
}

func callDetectLabel(t *testing.T, s *Server, args map[string]any) (*mcp.CallToolResult, map[string]any) {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = "detect_changes"
	req.Params.Arguments = map[string]any{"format": "json", "repo": "repo"}
	for name, value := range args {
		req.Params.Arguments.(map[string]any)[name] = value
	}
	res, err := s.wrapToolHandler(s.handleDetectChanges)(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, resultText(res))
	fields, _ := resultJSON(t, res)["freshness"].(map[string]any)
	return res, fields
}

func detectFreshArgs(extra map[string]any) map[string]any {
	args := map[string]any{"require_fresh": true, "freshness_scope": "relations",
		"wait_deadline": time.Now().Add(20 * time.Second).Format(time.RFC3339Nano)}
	for name, value := range extra {
		args[name] = value
	}
	return args
}

func requireDetectNotFresh(t *testing.T, fields map[string]any) {
	t.Helper()
	require.Equal(t, false, fields["fresh"], "%v", fields)
	require.Equal(t, freshReasonCommittedBaseAdvance, fields["fresh_reason"], "%v", fields)
	require.NotContains(t, fields, "graph_freshness")
}

func TestDetectReportsTheFreshnessItWaitedFor(t *testing.T) {
	s, watcher, edited, mutate := detectLabelFixture(t)

	res, fields := callDetectLabel(t, s, detectFreshArgs(nil))
	payload := resultJSON(t, res)
	require.NotEmpty(t, payload["changed_symbols"])
	require.Equal(t, true, payload["complete"], resultText(res))
	require.Equal(t, true, fields["fresh"], "%v", fields)
	require.Equal(t, "fresh", fields["graph_freshness"])
	require.Equal(t, "relations", fields["freshness_scope"])
	require.NotContains(t, fields, "fresh_reason")
	require.Equal(t, true, res.Meta.AdditionalFields["freshness"].(map[string]any)["fresh"], "_meta disagrees with the body")

	// An edit published during the wait is part of the answer, so it must not
	// void the label.
	state := indexer.MutationTierState{Generation: 1, AckAt: time.Now(), FileGraphAt: time.Now()}
	watcher.mu.Lock()
	watcher.paths = map[string]indexer.MutationTierState{edited: state}
	watcher.mu.Unlock()
	published := make(chan struct{})
	go func() {
		defer close(published)
		time.Sleep(200 * time.Millisecond)
		mutate()
		watcher.mu.Lock()
		state.RelationsAt = time.Now()
		watcher.paths[edited] = state
		watcher.mu.Unlock()
	}()
	_, fields = callDetectLabel(t, s, detectFreshArgs(nil))
	<-published
	require.Equal(t, true, fields["fresh"], "%v", fields)
	require.GreaterOrEqual(t, fields["waited_ms"], float64(100), "the label must carry the wait")
}

func TestDetectFreshnessReachesEveryOutput(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	s, _, _, _ := detectLabelFixture(t)
	for _, format := range []string{"json", "toon"} {
		t.Run("change facade/"+format, func(t *testing.T) {
			res := callFacadeThroughMiddleware(t, s, t.Context(), "change", map[string]any{
				"operation": "detect", "require_fresh": true, "output": map[string]any{"format": format},
			})
			require.False(t, res.IsError, resultText(res))
			meta, _ := res.Meta.AdditionalFields["freshness"].(map[string]any)
			require.Equal(t, true, meta["fresh"], "%v", meta)
			require.Equal(t, "fresh", meta["graph_freshness"])
			require.NotContains(t, meta, "fresh_reason")
			if format == "json" {
				require.Equal(t, true, resultJSON(t, res)["freshness"].(map[string]any)["fresh"])
			} else {
				require.Contains(t, resultText(res), "relations: fresh (0 files)")
			}
		})
	}
}

func TestDetectClaimsNoFreshnessWithoutProof(t *testing.T) {
	t.Run("not asked for", func(t *testing.T) {
		s, _, _, _ := detectLabelFixture(t)
		_, fields := callDetectLabel(t, s, nil)
		require.NotContains(t, fields, "fresh")
		require.NotContains(t, fields, "graph_freshness")
	})
	t.Run("no healthy watcher", func(t *testing.T) {
		s, _, _, _ := detectLabelFixture(t)
		s.SetWatcher(&explicitTierWatcher{enabled: false})
		_, fields := callDetectLabel(t, s, detectFreshArgs(nil))
		requireDetectNotFresh(t, fields)
	})
	impact := func(during func(), lowerBound bool) func(context.Context, graph.Reader, []string, *analysis.CommunityResult, *analysis.ProcessResult) *analysis.ImpactResult {
		return func(context.Context, graph.Reader, []string, *analysis.CommunityResult, *analysis.ProcessResult) *analysis.ImpactResult {
			during()
			return &analysis.ImpactResult{Risk: analysis.RiskLow, ByDepth: map[int][]analysis.ImpactEntry{}, LowerBound: lowerBound, Truncated: lowerBound}
		}
	}
	t.Run("graph changed during the read", func(t *testing.T) {
		s, _, _, mutate := detectLabelFixture(t)
		stubDetectImpact(t, impact(mutate, false))
		_, fields := callDetectLabel(t, s, detectFreshArgs(nil))
		requireDetectNotFresh(t, fields)
	})
	t.Run("incomplete answer", func(t *testing.T) {
		s, _, _, _ := detectLabelFixture(t)
		stubDetectImpact(t, impact(func() {}, true))
		res, fields := callDetectLabel(t, s, detectFreshArgs(nil))
		require.Equal(t, false, resultJSON(t, res)["complete"])
		requireDetectNotFresh(t, fields)
	})
	t.Run("partial sent at answer_deadline", func(t *testing.T) {
		s, _, _, _ := detectLabelFixture(t)
		release := make(chan struct{})
		walking, walked := make(chan struct{}), make(chan struct{})
		var enter, leave, freed sync.Once
		free := func() { freed.Do(func() { close(release) }) }
		t.Cleanup(free)
		stubDetectImpact(t, impact(func() {
			enter.Do(func() { close(walking) })
			<-release
			leave.Do(func() { close(walked) })
		}, false))
		res, fields := callDetectLabel(t, s, detectFreshArgs(map[string]any{
			"answer_deadline": time.Now().Add(1500 * time.Millisecond).Format(time.RFC3339Nano)}))
		// The partial is sent while the run it left behind is still in the
		// stub. That unrouted run has no view to hand off, so nothing counts
		// it: join its walk here, or cleanup puts the stub back while the run
		// reads it.
		select {
		case <-walking:
		case <-time.After(10 * time.Second):
			t.Fatal("the run left behind never reached the impact walk")
		}
		free()
		<-walked
		require.Equal(t, true, resultJSON(t, res)["files_pending"], resultText(res))
		requireDetectNotFresh(t, fields)
	})
}
