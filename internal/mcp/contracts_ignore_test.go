//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// Two provider-only repos expose the same routes, so every route is an orphan
// in both. Only alpha ignores GET, which must hide alpha's GET orphan alone:
// a repo's list never reaches another repo's contracts.
func TestContractsIgnore_HidesOwnRepoOrphansOnly(t *testing.T) {
	root := t.TempDir()
	alpha := setupRepoWithHTTPProvider(t, root, "alpha-svc")
	beta := setupRepoWithHTTPProvider(t, root, "beta-svc")
	require.NoError(t, os.WriteFile(filepath.Join(alpha, ".gortex.yaml"),
		[]byte("contracts:\n  ignore:\n    - \"http::GET::/api/*\"\n"), 0o644))

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{
		{Path: alpha, Name: "alpha-svc"},
		{Path: beta, Name: "beta-svc"},
	}}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	g := graph.New()
	mi := indexer.NewMultiIndexer(g, testRegistry(), search.NewNull(), cm, zap.NewNop())
	registerMCPFixtureRepos(t, mi, cm)
	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})

	call := func(action string, out any) {
		t.Helper()
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"action": action}
		res, err := srv.handleContracts(context.Background(), req)
		require.NoError(t, err)
		require.False(t, res.IsError)
		require.NoError(t, json.Unmarshal([]byte(extractTextFromContent(t, res.Content)), out))
	}

	var check struct {
		OrphanProviders []struct {
			ID         string `json:"id"`
			RepoPrefix string `json:"repo_prefix"`
		} `json:"orphan_providers"`
		Summary map[string]int `json:"summary"`
	}
	call("check", &check)
	orphans := map[string]bool{}
	for _, o := range check.OrphanProviders {
		orphans[o.RepoPrefix+" "+o.ID] = true
	}
	assert.False(t, orphans["alpha-svc http::GET::/api/users"], "alpha ignores its GET orphan")
	assert.True(t, orphans["alpha-svc http::POST::/api/users"], "the glob does not cover POST")
	assert.True(t, orphans["beta-svc http::GET::/api/users"], "alpha's list must not hide beta's orphan")
	assert.Equal(t, 1, check.Summary["ignored"])

	var validate struct {
		Issues []struct {
			ContractID string `json:"contract_id"`
			Kind       string `json:"kind"`
			Provider   string `json:"provider"`
		} `json:"issues"`
		Summary map[string]int `json:"summary"`
	}
	call("validate", &validate)
	issues := map[string]bool{}
	for _, is := range validate.Issues {
		issues[is.Provider+" "+is.Kind+" "+is.ContractID] = true
	}
	assert.False(t, issues["alpha-svc orphan_provider http::GET::/api/users"])
	assert.True(t, issues["beta-svc orphan_provider http::GET::/api/users"])
	assert.Equal(t, 1, validate.Summary["ignored"])
	assert.Equal(t, len(validate.Issues), validate.Summary["total"])

	// Compact check, which the Stop hook reads from the orphan block on: the
	// count sits above that block, and the ignored orphan is not listed.
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"action": "check", "compact": true}
	res, err := srv.handleContracts(context.Background(), req)
	require.NoError(t, err)
	compact := extractTextFromContent(t, res.Content)
	countAt := strings.Index(compact, "ignored orphans: 1 ")
	require.GreaterOrEqual(t, countAt, 0, compact)
	assert.Less(t, countAt, strings.Index(compact, "orphan providers:"))
	assert.NotContains(t, compact, "[alpha-svc] http::GET::/api/users")

	req.Params.Arguments = map[string]any{"action": "validate", "compact": true}
	res, err = srv.handleContracts(context.Background(), req)
	require.NoError(t, err)
	assert.Contains(t, extractTextFromContent(t, res.Content), "ignored orphans: 1 ")

	// An edit applies after a config reload, with no re-index.
	require.NoError(t, os.WriteFile(filepath.Join(alpha, ".gortex.yaml"), []byte("contracts: {}\n"), 0o644))
	require.NoError(t, cm.Reload())
	call("check", &check)
	assert.Equal(t, 0, check.Summary["ignored"])
}

// Without a config manager there is no list to read: nothing is hidden and
// the check still runs.
func TestContractsIgnore_NoConfigManagerHidesNothing(t *testing.T) {
	s := newInspectionsTestServer(t)
	require.Nil(t, s.configManager)
	reg := contracts.NewRegistry()
	reg.Add(contracts.Contract{
		ID: "http::GET::/orphan", Type: contracts.ContractType("http"),
		Role: contracts.RoleProvider, FilePath: "p/handler.go", SymbolID: "p/handler.go::Orphan",
	})
	s.contractRegistry = reg

	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"action": "check"}
	res, err := s.handleContracts(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError)
	var check struct {
		OrphanProviders []any          `json:"orphan_providers"`
		Summary         map[string]int `json:"summary"`
	}
	require.NoError(t, json.Unmarshal([]byte(extractTextFromContent(t, res.Content)), &check))
	assert.Len(t, check.OrphanProviders, 1)
	assert.Equal(t, 0, check.Summary["ignored"])
}
