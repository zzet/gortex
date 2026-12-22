package mcp

import (
	"context"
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

// analyzeRepoSpec declares one repo for newAnalyzeServer: its config
// name, workspace + project slugs (project omitted from the .gortex.yaml
// when ""), and the main.go body.
type analyzeRepoSpec struct {
	name      string
	workspace string
	project   string
	body      string
}

// newAnalyzeServer indexes the given repos into one multi-repo graph and
// returns a *Server plus a name→absolute-path map (the path doubles as
// the session CWD anchor). It mirrors newSharedWorkspaceServer's wiring
// but lets each test shape the repos/bodies it needs — the shared
// fixtures only carry exported leaf functions, which the structural
// kinds (dead_code/hotspots/cycles) deliberately exclude.
func newAnalyzeServer(t *testing.T, flagOn bool, repos ...analyzeRepoSpec) (*Server, map[string]string) {
	t.Helper()

	paths := map[string]string{}
	entries := make([]config.RepoEntry, 0, len(repos))
	for _, r := range repos {
		dir := filepath.Join(t.TempDir(), r.name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		yaml := "workspace: " + r.workspace + "\n"
		if r.project != "" {
			yaml += "project: " + r.project + "\n"
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gortex.yaml"), []byte(yaml), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(r.body), 0o644))
		paths[r.name] = dir
		entries = append(entries, config.RepoEntry{Path: dir, Name: r.name, Project: r.project})
	}

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: entries}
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
	return srv, paths
}

// structuralBody returns a package-main body whose functions exercise the
// structural analyze kinds: <p>Hub gains fan-in (hotspot candidate),
// <p>One/<p>Two/<p>Three/<p>Dead are unreferenced + unexported (dead
// code), and <p>MutualX/<p>MutualY form a call cycle. p is a per-repo
// prefix so symbol names never collide across repos.
func structuralBody(p string) string {
	return fmt.Sprintf(`package main

func %[1]sHub() {}
func %[1]sOne() { %[1]sHub() }
func %[1]sTwo() { %[1]sHub() }
func %[1]sThree() { %[1]sHub() }
func %[1]sDead() {}
func %[1]sMutualX() { %[1]sMutualY() }
func %[1]sMutualY() { %[1]sMutualX() }
`, p)
}

// newStructuralWorkspaceServer builds a two-repo single-workspace
// ("shared-ws", project "backend") server whose repos carry the
// structural body — so dead_code / hotspots / cycles actually emit rows.
func newStructuralWorkspaceServer(t *testing.T, flagOn bool) (*Server, map[string]string) {
	t.Helper()
	return newAnalyzeServer(t, flagOn,
		analyzeRepoSpec{name: "repo-a", workspace: "shared-ws", project: "backend", body: structuralBody("a")},
		analyzeRepoSpec{name: "repo-b", workspace: "shared-ws", project: "backend", body: structuralBody("b")},
	)
}

// runAnalyze drives handleAnalyze and returns the (non-error) result
// text, the scope_applied meta value, and the raw result.
func runAnalyze(t *testing.T, srv *Server, ctx context.Context, args map[string]any) (string, string, *mcplib.CallToolResult) {
	t.Helper()
	res, err := srv.handleAnalyze(ctx, makeReq("analyze", args))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.IsError, "analyze %v errored: %s", args, toolResultText(res))
	require.NotNil(t, res.Meta, "every analyze response must be decorated with scope meta")
	applied, _ := res.Meta.AdditionalFields["scope_applied"].(string)
	return toolResultText(res), applied, res
}
