package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

func testTargetsText(t *testing.T, s *Server, args map[string]any) string {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	res, err := s.handleGetTestTargets(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.IsError)
	tc, ok := res.Content[0].(mcp.TextContent)
	require.True(t, ok)
	return tc.Text
}

// newNestedModuleTestTargetsServer indexes one repo under the prefix "demo"
// whose Go module sits in go/, below the repo root. Graph paths then carry a
// prefix that is no directory on disk, and the repo root holds no go.mod.
func newNestedModuleTestTargetsServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "checkout")
	pkgDir := filepath.Join(dir, "go", "internal", "service")
	require.NoError(t, os.MkdirAll(pkgDir, 0o755))
	for path, body := range map[string]string{
		filepath.Join(dir, "go", "go.mod"):         "module example.com/demo\n\ngo 1.26\n",
		filepath.Join(pkgDir, "service.go"):        "package service\n\nfunc Run() int { return 1 }\n",
		filepath.Join(pkgDir, "service_test.go"):   "package service\n\nimport \"testing\"\n\nfunc TestService(t *testing.T) {\n\tif Run() != 1 {\n\t\tt.Fatal(\"unexpected\")\n\t}\n}\n\nfunc TestServiceAgain(t *testing.T) {\n\t_ = Run()\n}\n",
		filepath.Join(pkgDir, "unrelated_test.go"): "package service\n\nimport \"testing\"\n\nfunc TestUnrelated(t *testing.T) {}\n",
	} {
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{{Path: dir, Name: "demo"}},
	}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	for _, entry := range cm.Global().ReposSnapshot() {
		_, err := mi.TrackRepoCtx(context.Background(), entry)
		require.NoError(t, err)
	}

	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})
	return srv, dir
}
