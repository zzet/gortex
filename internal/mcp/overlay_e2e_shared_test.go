package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// setupOverlayServer builds a fully-wired MCP server with an attached
// OverlayManager and an indexed temp repo of two interlinked Go
// files: target.go defines `Target()`, caller.go has a `Caller()`
// that calls `Target()`. The shape lets tests verify (a) overlays
// surface buffer-defined symbols, (b) cross-file edges from base
// (caller→target) survive overlay since base is never mutated, and
// (c) two concurrent sessions see their own overlay independently.
func setupOverlayServer(t *testing.T) (srv *Server, dir, targetFile, callerFile string) {
	t.Helper()
	dir = t.TempDir()
	targetFile = filepath.Join(dir, "target.go")
	callerFile = filepath.Join(dir, "caller.go")
	require.NoError(t, os.WriteFile(targetFile, []byte(`package main

func Target() {}
`), 0o644))
	require.NoError(t, os.WriteFile(callerFile, []byte(`package main

func Caller() {
	Target()
}
`), 0o644))
	// A committed, clean work tree. These tests only ever want an empty diff
	// from the fixture, and before MapGitDiff stopped swallowing failures they
	// got one by accident: git refused to diff a directory that was not a repo
	// at all, and the error was returned as "no changes".
	initCleanGitRepo(t, dir)

	g := graph.New()
	reg := testRegistry()
	cfg := config.Default()
	idx := indexer.New(g, reg, cfg.Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()

	eng := query.NewEngine(g)
	srv = NewServer(eng, g, idx, nil, zap.NewNop(), nil)
	// A batch can still settle its journal after its answer. Join it here, or it
	// lands in the journal directory of whatever test runs then.
	t.Cleanup(srv.DrainBackground)
	srv.SetOverlayManager(daemon.NewOverlayManager(time.Minute))
	srv.RunAnalysis()
	return srv, dir, targetFile, callerFile
}

// initCleanGitRepo turns dir into a git work tree whose HEAD holds everything
// already written there, so every diff scope reports a genuinely empty diff.
func initCleanGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	run("config", "diff.mnemonicPrefix", "false")
	run("config", "diff.noprefix", "false")
	run("add", ".")
	run("commit", "-m", "base")
}

func callToolByName(t *testing.T, srv *Server, ctx context.Context, name string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	tool := srv.MCPServer().GetTool(name)
	require.NotNilf(t, tool, "tool %q must be registered", name)
	req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{
		Name:      name,
		Arguments: args,
	}}
	res, err := tool.Handler(ctx, req)
	require.NoError(t, err)
	return res
}

func toolText(res *mcplib.CallToolResult) string {
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(mcplib.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}

// baseNodeIDs returns a sorted slice of every node ID in the base
// graph. Used to verify the shadow-graph design's load-bearing
// invariant: base is never mutated during overlay processing.
func baseNodeIDs(srv *Server) []string {
	nodes := srv.graph.AllNodes()
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.ID)
	}
	return ids
}
