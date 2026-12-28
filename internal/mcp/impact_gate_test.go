//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

// A save holds the topology gate for seconds. Change impact answers beside it
// with what it can read, and every such answer says that a save is running.
func TestChangeImpactAnswersWhileASaveRuns(t *testing.T) {
	// The process-wide idle-heap release would outlive the bubble.
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
	const (
		handle  = "repo/handler.go::Handle"
		caller  = "repo/caller.go::InvokeCaller"
		running = "a save is running and callers may be missing"
	)
	call := func(t *testing.T, f *contractConsumerFixture, args map[string]any) (*mcplib.CallToolResult, time.Duration) {
		t.Helper()
		started := time.Now()
		result, err := f.request(t.Context(), "explain_change_impact", args, f.srv.handleEnhancedChangeImpact)
		require.NoError(t, err)
		return result, time.Since(started)
	}
	answer := func(t *testing.T, f *contractConsumerFixture, args map[string]any) (map[string]any, time.Duration) {
		t.Helper()
		args["format"] = "json"
		result, took := call(t, f, args)
		text := resultText(result)
		require.False(t, result.IsError, text)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &payload), text)
		return payload, took
	}
	requirePending := func(t *testing.T, payload map[string]any) {
		t.Helper()
		require.Equal(t, false, payload["complete"], "%v", payload)
		require.Equal(t, true, payload["lower_bound"], "%v", payload)
		require.Equal(t, "pending", payload["graph_freshness"], "%v", payload)
		require.Equal(t, "publication_in_flight", payload["reason"], "%v", payload)
		require.Contains(t, payload["summary"], running)
	}
	run := func(name string, test func(t *testing.T, f *contractConsumerFixture)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(t, newContractConsumerFixture(t)) })
		})
	}

	run("callers are listed and marked", func(t *testing.T, f *contractConsumerFixture) {
		defer reach.BeginRepoTopologyMutation(f.store, "repo")(false, nil)
		payload, took := answer(t, f, map[string]any{"ids": handle})
		require.LessOrEqual(t, took, relationFreshnessWait)
		require.Equal(t, float64(1), payload["total_affected"], "%v", payload)
		requirePending(t, payload)
		for _, format := range []string{"gcx", "toon"} {
			result, _ := call(t, f, map[string]any{"ids": handle, "format": format})
			require.Contains(t, resultText(result), running, format)
		}
	})
	run("no callers is not a result yet", func(t *testing.T, f *contractConsumerFixture) {
		defer reach.BeginRepoTopologyMutation(f.store, "repo")(false, nil)
		payload, took := answer(t, f, map[string]any{"ids": caller})
		require.LessOrEqual(t, took, relationFreshnessWait)
		require.Equal(t, float64(0), payload["total_affected"], "%v", payload)
		requirePending(t, payload)
		require.Contains(t, payload["summary"], "ask again")
	})
	run("callers that come back shortly are found", func(t *testing.T, f *contractConsumerFixture) {
		defer reach.BeginRepoTopologyMutation(f.store, "repo")(false, nil)
		edge := *f.store.GetInEdges(handle)[0]
		require.True(t, f.store.RemoveEdge(edge.From, edge.To, edge.Kind))
		back := make(chan struct{})
		go func() {
			defer close(back)
			time.Sleep(relationFreshnessWait - reach.HeldRetryWait/2)
			f.store.AddEdge(&edge)
		}()
		payload, took := answer(t, f, map[string]any{"ids": handle})
		<-back
		require.LessOrEqual(t, took, relationFreshnessWait)
		require.Equal(t, float64(1), payload["total_affected"], "%v", payload)
		requirePending(t, payload)
	})
	run("a free gate changes nothing", func(t *testing.T, f *contractConsumerFixture) {
		payload, _ := answer(t, f, map[string]any{"ids": handle})
		require.Equal(t, true, payload["complete"], "%v", payload)
		require.NotContains(t, payload["summary"], running)
	})
	run("require_fresh is still refused", func(t *testing.T, f *contractConsumerFixture) {
		defer reach.BeginRepoTopologyMutation(f.store, "repo")(false, nil)
		result, _ := call(t, f, map[string]any{"ids": handle, "require_fresh": true})
		require.True(t, result.IsError, resultText(result))
		require.Contains(t, resultText(result), "require_fresh")
	})

	// A rename or a removal takes the symbol away in the middle of the save.
	for name, returns := range map[string]bool{"a symbol the save brings back": true, "a symbol the save removes": false} {
		run(name, func(t *testing.T, f *contractConsumerFixture) {
			node, edge := f.store.GetNode(handle), *f.store.GetInEdges(handle)[0]
			finish := reach.BeginRepoTopologyMutation(f.store, "repo")
			f.store.EvictFile("repo/handler.go")
			f.store.RemoveEdge(edge.From, edge.To, edge.Kind)
			require.Nil(t, f.store.GetNode(handle))
			go func() {
				time.Sleep(time.Second)
				if returns {
					f.store.AddBatch([]*graph.Node{node}, []*graph.Edge{&edge})
				}
				finish(true, nil)
			}()
			payload, took := answer(t, f, map[string]any{"ids": handle})
			require.GreaterOrEqual(t, took, time.Second, "the answer did not wait for the save: %v", payload)
			if returns {
				require.NotContains(t, payload, "unresolved_ids", "%v", payload)
				require.Equal(t, float64(1), payload["total_affected"], "%v", payload)
			} else {
				require.Equal(t, []any{handle}, payload["unresolved_ids"], "%v", payload)
			}
		})
	}
	run("a missing symbol is not called unknown while the save runs", func(t *testing.T, f *contractConsumerFixture) {
		defer reach.BeginRepoTopologyMutation(f.store, "repo")(false, nil)
		payload, took := answer(t, f, map[string]any{"ids": "repo/handler.go::Renamed"})
		require.LessOrEqual(t, took, 4*time.Second)
		require.NotContains(t, payload, "unresolved_ids", "%v", payload)
		requirePending(t, payload)
	})
}
