//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"flag"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

var updateChangeGolden = flag.Bool("update-change-golden", false, "rewrite the change-handler payload golden")

// Resolved before the fixture changes directory.
var changeGoldenPath, _ = filepath.Abs(filepath.Join("testdata", "change_golden.json"))

const (
	analysisAlpha = "internal/alpha/a.go::Alpha"
	analysisBeta  = "internal/alpha/b.go::Beta"
	analysisGamma = "internal/beta/c.go::Gamma"
)

// newChangeAnalysisServer serves a compare range that changes Alpha, Beta and
// Gamma in three files. Alpha calls Gamma across a guarded boundary, and is
// itself called by production code and by a test.
func newChangeAnalysisServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("GORTEX_RISK_GATE", "")
	t.Setenv("GORTEX_RISK_GATE_MIN_CALLERS", "1")
	t.Setenv("GORTEX_RISK_ACK_TTL", "1h")
	dir, a, b, c := siblingDiffGitRepo(t)
	t.Chdir(dir)
	store, err := store_sqlite.Open(t.TempDir() + "/analysis.sqlite")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	fn := func(id, name, file string, start, end int, signature string) *graph.Node {
		return &graph.Node{ID: id, Name: name, Kind: graph.KindFunction, FilePath: file, StartLine: start, EndLine: end,
			Language: "go", Meta: map[string]any{"signature": signature}}
	}
	store.AddBatch([]*graph.Node{
		fn(analysisAlpha, "Alpha", a, 3, 7, "func Alpha() int"),
		fn(analysisBeta, "Beta", b, 3, 7, "func Beta() int"),
		fn(analysisGamma, "Gamma", c, 3, 7, "func Gamma() int"),
		fn("caller.go::Caller", "Caller", "caller.go", 1, 3, "func Caller()"),
		fn("caller_test.go::TestAlpha", "TestAlpha", "caller_test.go", 1, 3, "func TestAlpha(t *testing.T)"),
	}, []*graph.Edge{
		{From: "caller.go::Caller", To: analysisAlpha, Kind: graph.EdgeCalls, FilePath: "caller.go", Line: 2},
		{From: "caller_test.go::TestAlpha", To: analysisAlpha, Kind: graph.EdgeCalls, FilePath: "caller_test.go", Line: 2},
		{From: "caller_test.go::TestAlpha", To: analysisAlpha, Kind: graph.EdgeTests, FilePath: "caller_test.go", Line: 2},
		{From: analysisAlpha, To: analysisGamma, Kind: graph.EdgeCalls, FilePath: a, Line: 4},
	})
	server, metrics := populateAnalysisForTest(store)
	require.NoError(t, metrics.cacheSaveErr)
	require.True(t, server.releaseTransientAnalysisIfIdle())
	server.session = newSessionState()
	server.engine = query.NewEngine(store)
	server.memories = newMemoryManager("", "", nil)
	// review_pack diffs the checkout the indexer names.
	server.indexer = indexer.New(store, testRegistry(), config.Default().Index, zap.NewNop())
	server.indexer.SetRootPath(dir)
	server.guardRules = []config.GuardRule{
		// Satisfied only by a rule that sees all three files at once.
		{Name: "alpha-beta", Kind: "co-change", Source: "internal/alpha", Target: "internal/beta", Severity: "error"},
		{Name: "docs", Kind: "co-change", Source: "internal/alpha", Target: "docs", Severity: "error", Message: "document alpha changes"},
		{Name: "no-beta", Kind: "boundary", Source: "internal/alpha", Target: "internal/beta", Severity: "warn"},
	}
	server.architecture = config.ArchitectureConfig{Layers: map[string]config.LayerRule{
		"alpha": {Paths: []string{"internal/alpha/**"}, Deny: []string{"beta"}},
		"beta":  {Paths: []string{"internal/beta/**"}},
	}}
	return server
}

type changeHandler func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error)

func callChangeHandler(t *testing.T, handler changeHandler, args map[string]any) string {
	t.Helper()
	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = args
	res, err := handler(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, toolText(res))
	return toolText(res)
}

// TestChangeHandlerPayloadGolden pins the published payloads of the handlers
// that share change analysis, so a refactoring behind them shows up here.
func TestChangeHandlerPayloadGolden(t *testing.T) {
	s := newChangeAnalysisServer(t)
	ids := strings.Join([]string{analysisAlpha, analysisBeta, analysisGamma}, ",")
	normalize := changePayloadNormalizer(t, s)
	got := map[string]any{}
	record := func(name string, handler changeHandler, args map[string]any) {
		args["format"] = "json"
		var payload any
		require.NoError(t, json.Unmarshal([]byte(callChangeHandler(t, handler, args)), &payload), name)
		got[name] = normalize(payload)
	}
	diffContract := func(extra ...string) map[string]any {
		args := map[string]any{"source": "diff", "scope": "compare", "base": "base-ref"}
		for _, name := range extra {
			args[name] = true
		}
		return args
	}

	record("detect", s.handleDetectChanges, map[string]any{"scope": "compare", "base_ref": "base-ref"})
	record("detect_empty", s.handleDetectChanges, map[string]any{"scope": "unstaged"})
	record("contract_diff", s.handleChangeContract, diffContract())
	record("contract_diff_empty", s.handleChangeContract, map[string]any{"source": "diff"})
	record("contract_symbols", s.handleChangeContract, map[string]any{"source": "symbols", "symbols": ids, "lens": "api"})
	record("contract_ranges", s.handleChangeContract, map[string]any{"ranges": `[{"file":"internal/alpha/a.go","start_line":3,"end_line":5}]`})
	record("contract_risk_gate", s.handleChangeContract, diffContract("risk_gate"))
	record("guards", s.handleCheckGuards, map[string]any{"ids": ids})
	record("guards_clean", s.handleCheckGuards, map[string]any{"ids": analysisGamma})
	record("impact", s.handleEnhancedChangeImpact, map[string]any{"ids": ids})
	record("tests", s.handleGetTestTargets, map[string]any{"ids": ids})
	record("verify", s.handleVerifyChange, map[string]any{
		"changes": `[{"symbol_id":"` + analysisAlpha + `","new_signature":"func Alpha(n int) int"},{"symbol_id":"internal/alpha/a.go::Missing","new_signature":"func Missing()"}]`,
	})
	record("review_pack", s.handleReviewPack, map[string]any{"scope": "compare", "base_ref": "base-ref"})
	record("pr_review_context", s.handlePRReviewContext, map[string]any{"ids": ids, "audit_config": false})
	ackRiskSymbols(t, s, analysisAlpha, analysisGamma)
	record("contract_risk_acked", s.handleChangeContract, diffContract("risk_gate"))

	raw, err := json.MarshalIndent(got, "", "  ")
	require.NoError(t, err)
	raw = append(raw, '\n')
	if *updateChangeGolden {
		require.NoError(t, os.WriteFile(changeGoldenPath, raw, 0o644))
		return
	}
	want, err := os.ReadFile(changeGoldenPath)
	require.NoError(t, err, "run with -update-change-golden to create it")
	require.Equal(t, string(want), string(raw))
}

// changePayloadNormalizer removes what differs between two correct runs: the
// phase timings, the fixture directory and the last digits of a score.
func changePayloadNormalizer(t *testing.T, s *Server) func(any) any {
	t.Helper()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	resolved, err := filepath.EvalSymlinks(cwd)
	require.NoError(t, err)
	var roots []string
	for _, root := range []string{s.indexer.RootPath(), cwd, resolved} {
		roots = append(roots, root, "$ROOT", filepath.ToSlash(root), "$ROOT")
	}
	// Only some platforms' paths need shell quotes.
	replacer, unquoter := strings.NewReplacer(roots...), strings.NewReplacer(`'$ROOT'`, "$ROOT")
	var normalize func(any) any
	normalize = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			delete(v, "timings_ms")
			delete(v, "barrier_wait_ms")
			for key, value := range v {
				v[key] = normalize(value)
			}
		case []any:
			for i, value := range v {
				v[i] = normalize(value)
			}
		case string:
			return unquoter.Replace(replacer.Replace(v))
		case float64:
			return math.Round(v*1e6) / 1e6
		}
		return v
	}
	return normalize
}
