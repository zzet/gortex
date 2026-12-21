package mcp

import (
	"fmt"
	"os"
	"path/filepath"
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

// wsRepoFull writes a minimal Go repo whose .gortex.yaml declares
// both a workspace and an optional project slug.  When project is "",
// the project: line is omitted (the repo falls back to its prefix as
// project slug).
func wsRepoFull(t *testing.T, name, workspace, project, symbol string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	yaml := fmt.Sprintf("workspace: %s\n", workspace)
	if project != "" {
		yaml += fmt.Sprintf("project: %s\n", project)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gortex.yaml"), []byte(yaml), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"),
		[]byte("package main\n\nfunc "+symbol+"() {}\n"), 0o644))
	return dir
}

// sharedWSOptions holds the server + repo roots for a two-repo single-workspace
// fixture where both repos share the same project slug "backend".
type sharedWSOptions struct {
	srv          *Server
	repoA, repoB string // absolute paths (= session CWD anchors)
}

// newSharedWorkspaceServer creates two repos in workspace "shared-ws",
// project "backend".  It returns a *Server whose scopeIntentDefaults
// is controlled by the flagOn argument.
func newSharedWorkspaceServer(t *testing.T, flagOn bool) sharedWSOptions {
	t.Helper()

	repoA := wsRepoFull(t, "repo-a", "shared-ws", "backend", "RepoAThing")
	repoB := wsRepoFull(t, "repo-b", "shared-ws", "backend", "RepoBThing")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: repoA, Name: "repo-a", Project: "backend"},
			{Path: repoB, Name: "repo-b", Project: "backend"},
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

	flagVal := flagOn
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer:        mi,
		ConfigManager:       cm,
		ScopeIntentDefaults: &flagVal,
	})
	return sharedWSOptions{srv: srv, repoA: repoA, repoB: repoB}
}

func newSplitProjectWorkspaceServer(t *testing.T, flagOn bool) sharedWSOptions {
	t.Helper()

	repoA := wsRepoFull(t, "repo-a", "shared-ws", "frontend", "RepoAThing")
	repoB := wsRepoFull(t, "repo-b", "shared-ws", "backend", "RepoBThing")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: repoA, Name: "repo-a", Project: "frontend"},
			{Path: repoB, Name: "repo-b", Project: "backend"},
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

	flagVal := flagOn
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer:        mi,
		ConfigManager:       cm,
		ScopeIntentDefaults: &flagVal,
	})
	return sharedWSOptions{srv: srv, repoA: repoA, repoB: repoB}
}

// makeReq builds a minimal CallToolRequest carrying the given
// argument map, with the tool name set.
func makeReq(toolName string, args map[string]any) mcplib.CallToolRequest {
	req := mcplib.CallToolRequest{}
	req.Params.Name = toolName
	if args == nil {
		args = map[string]any{}
	}
	req.Params.Arguments = args
	return req
}
