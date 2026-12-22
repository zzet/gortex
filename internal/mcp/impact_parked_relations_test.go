//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/reach"
)

// Between two holds of an edit's catch-up an impact walk can miss a dependent
// that no direct relation of the seed names. The answer must say it is
// pending, and require_fresh must wait for the relations or refuse.
func TestImpactToolsReportParkedRelations(t *testing.T) {
	dir := t.TempDir()
	writeUnindexed(t, dir, "base.go", "package p\nfunc Base() {}\n")
	writeUnindexed(t, dir, "mid.go", "package p\nfunc Mid() { Base() }\n")
	writeUnindexed(t, dir, "x.go", "package p\nfunc Foo(n ...int) { Mid() }\n")
	writeUnindexed(t, dir, "user.go", "package p\nfunc User() { Foo() }\n")
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	s := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	base := nodeID(t, s, "Base")

	type tool struct {
		name   string
		args   map[string]any
		answer func(map[string]any) map[string]any // the part that carries the label
	}
	whole := func(out map[string]any) map[string]any { return out }
	tools := []tool{
		{"explain_change_impact", map[string]any{"ids": base}, whole},
		{"analyze", map[string]any{"kind": "impact", "target": map[string]any{"symbol": base}},
			func(out map[string]any) map[string]any { return out["target"].(map[string]any) }},
	}
	call := func(tool tool, extra map[string]any) (map[string]any, string) {
		args := map[string]any{"format": "json"}
		for _, from := range []map[string]any{tool.args, extra} {
			for key, value := range from {
				args[key] = value
			}
		}
		res, text := invokeTool(t, s, context.Background(), tool.name, args)
		if res.IsError {
			return nil, text
		}
		return tool.answer(lifecycleResultPayload(t, res)), text
	}
	for _, tool := range tools {
		t.Run(tool.name, func(t *testing.T) {
			settled, text := call(tool, nil)
			require.NotNil(t, settled, text)
			require.Equal(t, true, settled["complete"], text)
			require.NotContains(t, settled, "pending")

			reach.ParkRepoTopology(g, "")
			defer reach.UnparkRepoTopology(g, "")
			started := time.Now()
			parked, text := call(tool, nil)
			require.Less(t, time.Since(started), 2*time.Second, "a plain read waited for the parked relations")
			require.NotNil(t, parked, text)
			require.Equal(t, false, parked["complete"], text)
			require.Equal(t, true, parked["pending"], text)
			require.Equal(t, true, parked["lower_bound"], text)
			if tool.name == "explain_change_impact" {
				require.Contains(t, text, "graph_freshness")
			}

			fresh := func(wait time.Duration) map[string]any {
				return map[string]any{"require_fresh": true, "wait_deadline": time.Now().Add(wait).UTC().Format(time.RFC3339Nano)}
			}
			refused, text := call(tool, fresh(200*time.Millisecond))
			require.Nil(t, refused, text)
			require.Contains(t, text, "relations of recent edits are still being resolved")

			timer := time.AfterFunc(150*time.Millisecond, func() { reach.UnparkRepoTopology(g, "") })
			defer timer.Stop()
			waited, text := call(tool, fresh(20*time.Second))
			require.NotNil(t, waited, text)
			require.Equal(t, true, waited["complete"], text)
		})
	}
}
