package mcp

import (
	"context"
	"encoding/json"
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

// newWorktreeMCPServer builds a Server whose MultiIndexer has already
// indexed the supplied config repos. Used to exercise the runtime
// track_repository path for git-worktree instancing.
func newWorktreeMCPServer(t *testing.T, repos ...config.RepoEntry) (*Server, *indexer.MultiIndexer) {
	t.Helper()
	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: repos}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	preg := testRegistry()
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, preg, search.NewNull(), cm, zap.NewNop())
	registerMCPFixtureRepos(t, mi, cm)

	eng := query.NewEngine(g)
	singleton := indexer.New(g, preg, config.IndexConfig{}, zap.NewNop())
	srv := NewServer(eng, g, singleton, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})
	// A track_repository call changes the tracked set, which hands a rollup
	// rerun to the lifecycle's analysis lane. That worker outlives the call by
	// design and, after its quiet interval, reads process-wide state such as
	// pathkey.CaseInsensitivePaths. Closing the lifecycle joins it, so the
	// worker cannot run on into a later test that changes that state.
	t.Cleanup(func() { require.NoError(t, srv.lifecycle.Close()) })
	return srv, mi
}

func gitInitWorktreeRepo(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	gitInit(t, dir, "init", "-q", "-b", "main")
	gitInit(t, dir, "config", "user.email", "test@example.com")
	gitInit(t, dir, "config", "user.name", "Test")
	gitInit(t, dir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lib.go"),
		[]byte("package lib\n\nfunc Canonical() {}\n"), 0o644))
	gitInit(t, dir, "add", ".")
	gitInit(t, dir, "commit", "-q", "-m", "init")
}

func trackRepoPrefix(t *testing.T, srv *Server, args map[string]any) (string, string) {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = args
	res, err := srv.handleTrackRepository(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.IsError, "track_repository failed: %+v", res.Content)
	var payload struct {
		Prefix string `json:"prefix"`
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal([]byte(extractTextFromContent(t, res.Content)), &payload))
	return payload.Prefix, payload.Status
}
