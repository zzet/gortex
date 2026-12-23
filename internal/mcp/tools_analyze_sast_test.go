//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/query"
)

var registerDomainTestRuleOnce sync.Once

func ensureDomainExcludeTestsRule() string {
	const name = "user:test-sast-bundle-excl-false"
	registerDomainTestRuleOnce.Do(func() {
		astquery.RegisterDetector(&astquery.Detector{
			Name:         name,
			Description:  "Test-only domain rule with ExcludeTests=false to verify exclude_tests plumbing",
			Severity:     "info",
			Category:     "domain",
			ExcludeTests: false,
			Languages: map[string]string{
				"go": `((call_expression function: (selector_expression operand: (identifier) @pkg field: (field_identifier) @fn)) @match (#eq? @pkg "fmt") (#eq? @fn "Println"))`,
			},
		})
	})
	return name
}

func setupCleanAnalyzeSASTServer(t *testing.T) (*Server, *graph.Graph, string) {
	t.Helper()
	dir := t.TempDir()
	g := graph.New()
	cfg := config.Default()
	idx := indexer.New(g, parser.NewRegistry(), cfg.Index, zap.NewNop())
	t.Cleanup(idx.Close)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	return srv, g, dir
}

func addSASTFixtureFile(t *testing.T, g *graph.Graph, dir, name, lang, src string) string {
	t.Helper()
	abs := filepath.Join(dir, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
	require.NoError(t, os.WriteFile(abs, []byte(src), 0o644))
	g.AddNode(&graph.Node{
		ID:        abs,
		Kind:      graph.KindFile,
		Name:      abs,
		FilePath:  abs,
		Language:  lang,
		StartLine: 1,
		EndLine:   500,
	})
	seedTestFileMeta(t, g, "", abs, src)
	return abs
}

func callAnalyzeKind(t *testing.T, srv *Server, kind string, extra map[string]any) map[string]any {
	t.Helper()
	args := map[string]any{"kind": kind}
	for k, v := range extra {
		args[k] = v
	}
	req := mcplib.CallToolRequest{}
	req.Params.Name = "analyze"
	req.Params.Arguments = args
	res, err := srv.handleAnalyze(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "analyze kind=%s returned tool error: %+v", kind, res.Content)
	text := res.Content[0].(mcplib.TextContent).Text
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &out), "invalid json: %s", text)
	return out
}

// TestAnalyzeSAST_BundleParityAndParseBudget verifies that handleAnalyzeSAST
// executes detectors through astquery.RunBundle with 1 parse per eligible file
// while preserving rows, summary, CWE buckets, limit/truncation, kinds_only
// projection skipping, pre-filters, post-cap language/severity filters, errors,
// exclude_tests semantics, and hygiene/review kinds.
//
// Deliberately non-parallel because it asserts global parser.ParseCount deltas.
func TestAnalyzeSAST_BundleParityAndParseBudget(t *testing.T) {
	sastGoSrc := `package sample

import (
	"crypto/tls"
	"os"
	"os/exec"
	"path/filepath"
)

func Vulnerable(base, user string) {
	_ = exec.Command("sh", "-c", user)
	_ = &tls.Config{InsecureSkipVerify: true}
	_ = os.Chmod(base, 0777)
	_ = filepath.Join(base, user)
}
`
	cleanGoSrc := `package sample

func Safe(a, b int) int {
	return a + b
}
`

	t.Run("sast_rows_summary_cwes_limit_and_parse_budget", func(t *testing.T) {
		srv, g, dir := setupCleanAnalyzeSASTServer(t)
		vulnAbs := addSASTFixtureFile(t, g, dir, "app.go", "go", sastGoSrc)
		addSASTFixtureFile(t, g, dir, "clean.go", "go", cleanGoSrc)
		addSASTFixtureFile(t, g, dir, "app_test.go", "go", sastGoSrc)
		g.AddNode(&graph.Node{
			ID:        vulnAbs + "::Vulnerable",
			Kind:      graph.KindFunction,
			Name:      "Vulnerable",
			FilePath:  vulnAbs,
			Language:  "go",
			StartLine: 10,
			EndLine:   15,
		})

		before := parser.ParseCount()
		out := callAnalyzeKind(t, srv, "sast", nil)
		after := parser.ParseCount()
		require.Equal(t, uint64(2), after-before,
			"2 eligible Go files (plus 1 excluded test file) across all Go SAST rules must parse exactly twice")

		assert.Equal(t, "sast", out["category"])
		assert.Equal(t, false, out["truncated"])
		total := int(out["total"].(float64))
		require.Equal(t, 4, total, "expected 4 SAST findings in app.go: %+v", out)

		matches := out["matches"].([]any)
		require.Len(t, matches, 4)

		// Verify priority order: errors first (alphabetical detector), then warning, then info.
		gotDetectors := make([]string, len(matches))
		for i, raw := range matches {
			row := raw.(map[string]any)
			gotDetectors[i] = row["detector"].(string)
			assert.Equal(t, "sast", row["category"])
			assert.Equal(t, "go", row["language"])
			assert.Equal(t, vulnAbs+"::Vulnerable", row["symbol"],
				"non-kinds_only SAST rows must receive bounded enclosing-symbol enrichment")
		}
		assert.Equal(t, []string{
			"go-exec-command-via-shell",
			"go-tls-insecure-skip-verify",
			"go-os-chmod-world-writable",
			"go-filepath-join-user-input",
		}, gotDetectors)

		summary := out["summary"].([]any)
		require.Len(t, summary, 4)

		cwes := out["cwes"].([]any)
		gotCWEs := make([]string, len(cwes))
		for i, raw := range cwes {
			b := raw.(map[string]any)
			gotCWEs[i] = b["cwe"].(string)
			assert.Equal(t, float64(1), b["count"])
		}
		assert.ElementsMatch(t, []string{"CWE-78", "CWE-295", "CWE-732", "CWE-22"}, gotCWEs)

		// Limit truncation preserves total, summary, and CWEs while slicing matches.
		limited := callAnalyzeKind(t, srv, "sast", map[string]any{"limit": 2})
		assert.Equal(t, float64(4), limited["total"])
		assert.Equal(t, true, limited["truncated"])
		assert.Equal(t, float64(2), limited["limit"])
		limitedMatches := limited["matches"].([]any)
		require.Len(t, limitedMatches, 2)
		assert.Equal(t, "go-exec-command-via-shell", limitedMatches[0].(map[string]any)["detector"])
		assert.Equal(t, "go-tls-insecure-skip-verify", limitedMatches[1].(map[string]any)["detector"])
		assert.Len(t, limited["summary"].([]any), 4)
		assert.Len(t, limited["cwes"].([]any), 4)
	})

	t.Run("kinds_only_skips_enclosing_projections", func(t *testing.T) {
		srv, g, dir := setupCleanAnalyzeSASTServer(t)
		addSASTFixtureFile(t, g, dir, "app.go", "go", sastGoSrc)
		addSASTFixtureFile(t, g, dir, "rev.go", "go", `package sample

import "errors"

func Bad(v any) error {
	s := v.(string)
	_ = s
	err := errors.New("boom")
	if err == nil {
		return err
	}
	return nil
}
`)

		probe := &astTargetBoundedStore{Store: g}
		probe.read = func(_ context.Context, _ string, _ graph.LocalizationNodeScope, _ int) (graph.BoundedNodeProjection, error) {
			t.Fatal("kinds_only must not invoke FindFileNodesBounded")
			return graph.BoundedNodeProjection{}, nil
		}
		srv.graph = probe

		before := parser.ParseCount()
		sastOut := callAnalyzeKind(t, srv, "sast", map[string]any{"kinds_only": true})
		after := parser.ParseCount()
		require.Equal(t, uint64(2), after-before, "2 Go files must parse once each for SAST")
		_, hasMatches := sastOut["matches"]
		assert.False(t, hasMatches, "kinds_only response must omit matches")
		assert.Equal(t, float64(4), sastOut["total"])
		assert.Len(t, sastOut["summary"].([]any), 4)
		assert.Len(t, sastOut["cwes"].([]any), 4)
		assert.Empty(t, probe.calls)

		before = parser.ParseCount()
		revOut := callAnalyzeKind(t, srv, "review", map[string]any{"kinds_only": true})
		after = parser.ParseCount()
		require.Equal(t, uint64(2), after-before, "2 Go files must parse once each for review")
		_, hasRevMatches := revOut["matches"]
		assert.False(t, hasRevMatches)
		assert.GreaterOrEqual(t, int(revOut["total"].(float64)), 2)
		assert.Empty(t, probe.calls)
	})

	t.Run("pre_filters_detector_cwe_tag", func(t *testing.T) {
		srv, g, dir := setupCleanAnalyzeSASTServer(t)
		addSASTFixtureFile(t, g, dir, "app.go", "go", sastGoSrc)

		// detector pre-filter
		before := parser.ParseCount()
		byDet := callAnalyzeKind(t, srv, "sast", map[string]any{"detector": "go-exec-command-via-shell"})
		after := parser.ParseCount()
		assert.Equal(t, uint64(1), after-before)
		assert.Equal(t, float64(1), byDet["total"])
		assert.Equal(t, "go-exec-command-via-shell", byDet["matches"].([]any)[0].(map[string]any)["detector"])

		// unknown detector rejected early with tool error
		req := mcplib.CallToolRequest{}
		req.Params.Name = "analyze"
		req.Params.Arguments = map[string]any{"kind": "sast", "detector": "not-a-real-sast-rule"}
		errRes, err := srv.handleAnalyze(context.Background(), req)
		require.NoError(t, err)
		assert.True(t, errRes.IsError)
		assert.Contains(t, errRes.Content[0].(mcplib.TextContent).Text, "unknown detector")

		// cwe pre-filter
		byCWE := callAnalyzeKind(t, srv, "sast", map[string]any{"cwe": "CWE-78"})
		assert.Equal(t, float64(1), byCWE["total"])
		assert.Equal(t, "go-exec-command-via-shell", byCWE["matches"].([]any)[0].(map[string]any)["detector"])

		// tag pre-filter
		byTag := callAnalyzeKind(t, srv, "sast", map[string]any{"tag": "tls"})
		assert.Equal(t, float64(1), byTag["total"])
		assert.Equal(t, "go-tls-insecure-skip-verify", byTag["matches"].([]any)[0].(map[string]any)["detector"])
	})

	t.Run("post_cap_language_severity_filters_and_errors", func(t *testing.T) {
		srv, g, dir := setupCleanAnalyzeSASTServer(t)
		addSASTFixtureFile(t, g, dir, "app.go", "go", sastGoSrc)
		addSASTFixtureFile(t, g, dir, "script.py", "python", "def run(x):\n    return eval(x)\n")

		// Register a missing Go file node in the graph without creating it on disk.
		missingGo := filepath.Join(dir, "missing.go")
		g.AddNode(&graph.Node{
			ID:        missingGo,
			Kind:      graph.KindFile,
			Name:      missingGo,
			FilePath:  missingGo,
			Language:  "go",
			StartLine: 1,
			EndLine:   10,
		})

		// Filtering to language="python" keeps only Python rows, while still
		// surfacing missing.go's read error (confirming language filter runs post-execution).
		pyOut := callAnalyzeKind(t, srv, "sast", map[string]any{"language": "python"})
		assert.Equal(t, float64(1), pyOut["total"])
		pyMatches := pyOut["matches"].([]any)
		require.Len(t, pyMatches, 1)
		assert.Equal(t, "py-eval-use", pyMatches[0].(map[string]any)["detector"])
		assert.Equal(t, "python", pyMatches[0].(map[string]any)["language"])
		errs, ok := pyOut["errors"].([]any)
		require.True(t, ok, "missing Go file error must still surface when language=python filters matches")
		require.NotEmpty(t, errs)
		assert.Contains(t, errs[0].(string), "missing.go")

		// Post-cap severity filter keeps only warning rows.
		warnOut := callAnalyzeKind(t, srv, "sast", map[string]any{"severity": "warning"})
		assert.Equal(t, float64(1), warnOut["total"])
		warnMatches := warnOut["matches"].([]any)
		require.Len(t, warnMatches, 1)
		assert.Equal(t, "go-os-chmod-world-writable", warnMatches[0].(map[string]any)["detector"])
		assert.Equal(t, "warning", warnMatches[0].(map[string]any)["severity"])
	})

	t.Run("exclude_tests_false_vs_default_true", func(t *testing.T) {
		ruleName := ensureDomainExcludeTestsRule()
		srv, g, dir := setupCleanAnalyzeSASTServer(t)
		addSASTFixtureFile(t, g, dir, "sample_test.go", "go", `package sample

import "fmt"

func TestPrint() {
	fmt.Println("in-test")
}
`)

		// Default (exclude_tests omitted -> true): test file is skipped with 0 parses.
		before := parser.ParseCount()
		defaultOut := callAnalyzeKind(t, srv, "domain", map[string]any{"detector": ruleName})
		after := parser.ParseCount()
		assert.Equal(t, uint64(0), after-before, "default exclude_tests=true must not parse _test.go")
		assert.Equal(t, float64(0), defaultOut["total"])

		// Explicit exclude_tests=false: rule with ExcludeTests=false runs and parses once.
		before = parser.ParseCount()
		inclOut := callAnalyzeKind(t, srv, "domain", map[string]any{
			"detector":      ruleName,
			"exclude_tests": false,
		})
		after = parser.ParseCount()
		assert.Equal(t, uint64(1), after-before, "exclude_tests=false must parse _test.go once")
		assert.Equal(t, float64(1), inclOut["total"])
	})

	t.Run("hygiene_and_review_kinds_parse_once_with_grounding", func(t *testing.T) {
		srv, g, dir := setupCleanAnalyzeSASTServer(t)
		svcAbs := addSASTFixtureFile(t, g, dir, "svc.go", "go", `package sample

import (
	"errors"
	"fmt"
)

type dbIface interface { Query(int) }

func Refuted(db dbIface, ids []int) {
	for _, id := range ids {
		db.Query(id)
	}
}

func Genuine(db dbIface, ids []int, v any) error {
	fmt.Println("debug")
	s := v.(string)
	_ = s
	for _, id := range ids {
		db.Query(id)
	}
	err := errors.New("boom")
	if err == nil {
		return err
	}
	return nil
}
`)
		addFnNode(srv, svcAbs, "Refuted", 10, 14, nil)
		addFnNode(srv, svcAbs, "Genuine", 16, 28, map[string]any{"loop_depth": 2})

		before := parser.ParseCount()
		hygOut := callAnalyzeKind(t, srv, "hygiene", nil)
		after := parser.ParseCount()
		require.Equal(t, uint64(1), after-before, "hygiene bundle must parse svc.go once")
		assert.Equal(t, "hygiene", hygOut["category"])
		assert.Equal(t, float64(1), hygOut["total"])
		assert.Equal(t, "hygiene-go-fmt-println", hygOut["matches"].([]any)[0].(map[string]any)["detector"])

		before = parser.ParseCount()
		revOut := callAnalyzeKind(t, srv, "review", nil)
		after = parser.ParseCount()
		require.Equal(t, uint64(1), after-before, "review bundle (4 Go rules) must parse svc.go once")
		assert.Equal(t, "review", revOut["category"])
		revMatches := revOut["matches"].([]any)
		// Refuted N+1 is dropped by grounding; Genuine keeps inverted-err-check,
		// unchecked-type-assertion, and loop-query-call.
		gotReviewDetectors := make([]string, len(revMatches))
		for i, raw := range revMatches {
			row := raw.(map[string]any)
			gotReviewDetectors[i] = row["detector"].(string)
			assert.Equal(t, svcAbs+"::Genuine", row["symbol"],
				"review grounding must drop Refuted and keep only Genuine findings")
		}
		assert.ElementsMatch(t, []string{
			"go-inverted-err-check",
			"go-unchecked-type-assertion",
			"go-loop-query-call",
		}, gotReviewDetectors)
	})
}
