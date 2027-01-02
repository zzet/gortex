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
	onFreshnessWait(s, func() {
		mutate()
		watcher.mu.Lock()
		defer watcher.mu.Unlock()
		state.RelationsAt = time.Now()
		watcher.paths[edited] = state
	})
	_, fields = callDetectLabel(t, s, detectFreshArgs(nil))
	require.Equal(t, true, fields["fresh"], "%v", fields)
	require.GreaterOrEqual(t, fields["waited_ms"], float64(freshnessPollMS), "the label must carry the wait")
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

// A derived-tier request waits for the derived tier under the same
// deadline, not relations alone: relations are already published here,
// derived publishes during the wait, and the proof must be granted
// rather than withheld by an instant derived check.
func TestDetectDerivedScopeWaitsForDerivedTier(t *testing.T) {
	s, watcher, edited, _ := detectLabelFixture(t)
	state := indexer.MutationTierState{Generation: 1, AckAt: time.Now(), FileGraphAt: time.Now(), RelationsAt: time.Now()}
	watcher.mu.Lock()
	watcher.paths = map[string]indexer.MutationTierState{edited: state}
	watcher.mu.Unlock()
	onFreshnessWait(s, func() {
		watcher.mu.Lock()
		defer watcher.mu.Unlock()
		state.DerivedAt = time.Now()
		watcher.paths[edited] = state
	})
	_, fields := callDetectLabel(t, s, map[string]any{
		"require_fresh": true, "freshness_scope": "derived",
		"wait_deadline": time.Now().Add(20 * time.Second).Format(time.RFC3339Nano),
	})
	require.Equal(t, true, fields["fresh"], "%v", fields)
	require.Equal(t, "fresh", fields["graph_freshness"], "%v", fields)
	require.Equal(t, "derived", fields["freshness_scope"], "%v", fields)
	require.GreaterOrEqual(t, fields["waited_ms"], float64(freshnessPollMS), "%v", fields)
}

// A specific edit can be covered even though the workspace or a later edit
// still blocks the strict relation read. Exercise the facade and view rider.
func TestDetectRefusalKeepsPublishedEditAndWorkspaceBlocker(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	s, watcher, edited, _ := detectLabelFixture(t)
	r := s.beginMutationCommit(t.Context(), "edit_file", "", "", "repo/edit.go", edited)
	r.markCommitted("blob", 4)
	r.recordGraph(mutationReindexOutcome{Reindexed: true})
	finish := s.multiIndexer.BeginRecoveryRelations()
	defer finish()
	call := func() *mcp.CallToolResult {
		t.Helper()
		return callFacadeThroughMiddleware(t, s, t.Context(), "change", map[string]any{
			"operation": "detect", "output": map[string]any{"format": "json"},
			"options": map[string]any{"after_receipt": r.id, "require_fresh": true,
				"wait_deadline": time.Now().Add(150 * time.Millisecond).Format(time.RFC3339Nano)},
		})
	}
	for _, n := range []int{0, 1} {
		if n == 0 {
			s.PublishReadiness("parallel_parse", false, nil)
		} else {
			s.PublishReadiness("ready", true, nil)
			watcher.mu.Lock()
			watcher.paths = map[string]indexer.MutationTierState{edited: {Generation: 2, AckAt: time.Now(), FileGraphAt: time.Now()}}
			watcher.mu.Unlock()
		}
		res := call()
		require.True(t, res.IsError, resultText(res))
		require.Contains(t, resultText(res), "require_fresh: relations: pending")
		require.Contains(t, resultText(res), "disk_status: committed")
		require.Contains(t, resultText(res), "read.file")
		fields := res.Meta.AdditionalFields["freshness"].(map[string]any)
		require.Equal(t, false, fields["complete"])
		require.Equal(t, false, fields["fresh"])
		require.Equal(t, "pending", fields["graph_freshness"])
		require.Equal(t, "relations", fields["freshness_scope"])
		require.Equal(t, true, fields["workspace_relations_pending"])
		require.Equal(t, n, fields["pending_file_count"])
		require.Contains(t, fields, "waited_ms")
		require.Equal(t, r.id, fields["after_receipt"])
		require.Equal(t, "committed", fields["disk_status"])
		require.Equal(t, "fresh", fields["publication_status"])
		require.Contains(t, fields, "publication_wait_ms")
		if n == 0 {
			require.Equal(t, "workspace_relations_pending", fields["reason"])
			require.Equal(t, "parallel_parse", fields["warmup_phase"])
			require.Equal(t, warmupPhaseProgress["parallel_parse"], fields["warmup_percent"])
		} else {
			require.NotContains(t, fields, "warmup_phase", "recovery can outlast warmup")
			require.Equal(t, []string{"repo/edit.go"}, fields["pending_files"])
		}
	}
}

// The derived wait is bounded by the same deadline: when derived never
// publishes the request refuses on the derived tier at the deadline
// instead of answering with a relations-only proof withheld.
func TestDetectDerivedScopeRefusesAtDeadline(t *testing.T) {
	s, watcher, edited, _ := detectLabelFixture(t)
	state := indexer.MutationTierState{Generation: 1, AckAt: time.Now(), FileGraphAt: time.Now(), RelationsAt: time.Now()}
	watcher.mu.Lock()
	watcher.paths = map[string]indexer.MutationTierState{edited: state}
	watcher.mu.Unlock()
	req := mcp.CallToolRequest{}
	req.Params.Name = "detect_changes"
	req.Params.Arguments = map[string]any{"format": "json", "repo": "repo",
		"require_fresh": true, "freshness_scope": "derived",
		"wait_deadline": time.Now().Add(250 * time.Millisecond).Format(time.RFC3339Nano)}
	res, err := s.wrapToolHandler(s.handleDetectChanges)(t.Context(), req)
	require.NoError(t, err)
	require.True(t, res.IsError, resultText(res))
	require.Contains(t, resultText(res), "derived: pending")
	fields := res.Meta.AdditionalFields["freshness"].(map[string]any)
	require.Equal(t, "derived", fields["freshness_scope"])
	require.Equal(t, "graph_pending", fields["fresh_reason"])
	require.NotContains(t, fields, "disk_status")
	require.NotContains(t, fields, "publication_status")
}
