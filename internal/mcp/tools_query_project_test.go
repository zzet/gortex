//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// TestQueryProject_CrossesWorkspaceWithoutMutatingState verifies
// query_project reaches another repo from a workspace-bound session and
// leaves the active project untouched.
func TestQueryProject_CrossesWorkspaceWithoutMutatingState(t *testing.T) {
	srv, repoA, _ := newIsolationServer(t)
	ctx := sessionCtx("s-alpha", repoA) // a session bound to workspace alpha
	before := srv.activeProject

	req := mcplib.CallToolRequest{}
	req.Params.Name = "query_project"
	req.Params.Arguments = map[string]any{"project": "repo-b", "query": "BetaThing"}
	res, err := srv.handleQueryProject(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError, "query_project must reach repo-b from an alpha-bound session")

	var resp map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &resp))
	results, _ := resp["results"].([]any)
	require.NotEmpty(t, results, "expected the BetaThing symbol from repo-b")

	foundBeta := false
	for _, r := range results {
		id, _ := r.(map[string]any)["id"].(string)
		if strings.Contains(id, "BetaThing") {
			foundBeta = true
		}
		require.NotContainsf(t, id, "AlphaThing", "query_project for repo-b leaked a result from repo-a: %s", id)
	}
	require.True(t, foundBeta, "query_project must return the target project's symbol")

	require.Equal(t, before, srv.activeProject, "query_project must not mutate the active project")
}

// TestQueryProject_LimitAppliesAfterRepoFilter verifies the search is scoped
// to the target's repos so the limit applies after the repo filter. A crowded
// project that outranks the target must not hide the target's matches.
func TestQueryProject_LimitAppliesAfterRepoFilter(t *testing.T) {
	// 60 matching symbols in repo "aaa-many" sort ahead of the single
	// match in "zzz-target", so an unscoped limit*5 fetch fills entirely
	// from the crowded repo and filters down to nothing.
	many := filepath.Join(t.TempDir(), "aaa-many")
	require.NoError(t, os.MkdirAll(many, 0o755))
	var src strings.Builder
	src.WriteString("package many\n\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&src, "func Thing%03d() {}\n", i)
	}
	require.NoError(t, os.WriteFile(filepath.Join(many, "many.go"), []byte(src.String()), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(many, ".gortex.yaml"), []byte("workspace: many\n"), 0o644))
	target := wsRepo(t, "zzz-target", "target", "ThingTarget")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: many, Name: "aaa-many"},
			{Path: target, Name: "zzz-target"},
		},
	}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())

	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	g := graph.New()
	reg := testRegistry()
	bm := search.NewNull()
	mi := indexer.NewMultiIndexer(g, reg, bm, cm, zap.NewNop())
	registerMCPFixtureRepos(t, mi, cm)

	eng := query.NewEngine(g)
	eng.SetSearch(bm)
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer:  mi,
		ConfigManager: cm,
	})

	req := mcplib.CallToolRequest{}
	req.Params.Name = "query_project"
	req.Params.Arguments = map[string]any{"project": "zzz-target", "query": "Thing", "limit": 5}
	res, err := srv.handleQueryProject(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError)

	var resp map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &resp))
	results, _ := resp["results"].([]any)
	require.Len(t, results, 1, "expected the target repo's match despite the crowded project")
	id, _ := results[0].(map[string]any)["id"].(string)
	require.Contains(t, id, "ThingTarget")
}

func TestQueryProject_UnknownTargetErrors(t *testing.T) {
	srv, _, _ := newIsolationServer(t)
	req := mcplib.CallToolRequest{}
	req.Params.Name = "query_project"
	req.Params.Arguments = map[string]any{"project": "no-such-project", "query": "x"}
	res, err := srv.handleQueryProject(context.Background(), req)
	require.NoError(t, err)
	require.True(t, res.IsError, "an unknown project or repo must error")
}
