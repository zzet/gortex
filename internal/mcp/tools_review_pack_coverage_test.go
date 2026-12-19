//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	toon "github.com/toon-format/toon-go"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

func TestReviewPackBindingRowsAndCoverage(t *testing.T) {
	srv, g, _ := indexSingleRepoServer(t, manyEditedFunctionsRepo(t, 1), config.Default().Index)
	const file = "pkg/quote00.go"
	const owner = file + "::Quote00"
	bindings := g.NodesInFilesByKind([]string{file}, []graph.NodeKind{graph.KindParam, graph.KindLocal})
	require.Len(t, bindings, 2)
	want := map[string]string{owner: "LOW"}
	for _, n := range bindings {
		want[n.ID] = "UNKNOWN"
	}
	// The second test covers only an implementation binding. It must not
	// become a target for this change or inflate the owner's blast radius.
	for _, tc := range []struct{ test, target string }{
		{"pkg/quote_test.go", owner},
		{"pkg/binding_test.go", bindings[0].ID},
	} {
		testID := tc.test + "::Test"
		g.AddNode(&graph.Node{ID: testID, Name: "Test", Kind: graph.KindFunction, Language: "go", FilePath: tc.test})
		g.AddEdge(&graph.Edge{From: testID, To: tc.target, Kind: graph.EdgeTests})
	}

	for _, format := range []string{"json", "toon", "gcx"} {
		t.Run(format, func(t *testing.T) {
			res := callReviewPack(t, srv, map[string]any{"base": "base-ref", "format": format})
			require.False(t, res.IsError, toolText(res))
			got := make(map[string]string)
			if format == "gcx" {
				for _, section := range gcxSections(t, toolText(res)) {
					if section.Header.Tool == "review_pack.changed_symbols" {
						for _, row := range section.Rows {
							got[row["id"]] = row["risk"]
						}
					}
				}
			} else {
				body := []byte(toolText(res))
				if format == "toon" {
					decoded, err := toon.Decode(body, toon.WithStrictMode(true))
					require.NoError(t, err)
					body, err = json.Marshal(decoded)
					require.NoError(t, err)
				}
				var out reviewEnvelope
				require.NoError(t, json.Unmarshal(body, &out))
				for _, cs := range out.ChangedSymbols {
					got[cs.ID] = cs.Risk
				}
				require.Len(t, out.FileRisk, 1)
				require.Equal(t, 1, out.FileRisk[0].Symbols)
				require.Zero(t, out.FileRisk[0].Uncovered)
				require.Equal(t, 1, out.FileRisk[0].Affected)
				require.Equal(t, []string{"pkg/quote_test.go"}, out.TestTargets)
				require.Equal(t, 1, out.Receipt.AffectedCount)
				require.Zero(t, out.Receipt.UncoveredCount)
			}
			require.Equal(t, want, got)
		})
	}
}

func TestReviewReceiptUsesChangedBindingNames(t *testing.T) {
	srv, layer := reviewQuestionsFixture(t)
	owner := analysis.ChangedSymbol{ID: rqHubID, Name: "Hub", Kind: string(graph.KindFunction), FilePath: "p/hub.go"}
	diff := &analysis.DiffResult{ChangedFiles: []string{owner.FilePath}, ChangedSymbols: []analysis.ChangedSymbol{owner}}
	base := srv.reviewReceipt(t.Context(), []string{owner.ID}, diff, nil, nil, false)
	require.Equal(t, "merge-ready", base.NextSafeAction)

	// A removed binding has no node in the selected graph. The name
	// survives only in the raw inventory, not in this opaque ID.
	local := analysis.ChangedSymbol{ID: "removed", Name: "count", Kind: string(graph.KindLocal), FilePath: owner.FilePath}
	diff.ChangedSymbols = append(diff.ChangedSymbols, local)
	ids := []string{owner.ID, local.ID}
	neutral := srv.reviewReceipt(t.Context(), ids, diff, nil, nil, false)
	require.Equal(t, base, neutral)

	diff.ChangedSymbols[1].Name = "token"
	sensitive := srv.reviewReceipt(t.Context(), ids, diff, nil, nil, false)
	require.True(t, sensitive.SecurityFlagged)
	require.Equal(t, analysis.RiskHigh, sensitive.RiskTier)
	require.Equal(t, "review-security", sensitive.NextSafeAction)
	require.Equal(t, base.AffectedCount, sensitive.AffectedCount)
	require.Equal(t, base.UncoveredCount, sensitive.UncoveredCount)
	uncovered := srv.reviewReceipt(overlayCtx(t, srv, layer), ids, diff, nil, nil, false)
	require.True(t, uncovered.SecurityFlagged)
	require.Equal(t, "add-tests", uncovered.NextSafeAction)

	diff.ChangedSymbols[1].Name = "count"
	diff.ChangedFiles = append(diff.ChangedFiles, "auth/policy.go")
	path := srv.reviewReceipt(t.Context(), ids, diff, nil, nil, false)
	require.True(t, path.SecurityFlagged)
	require.Equal(t, "review-security", path.NextSafeAction)
	require.Equal(t, base.AffectedCount, path.AffectedCount)
}

// vitestCoveredRepo builds the repo shape from issue #350 — a TypeScript
// function exercised by a vitest probe, changed on top of a tagged base so
// review_pack has a changeset with graph-mapped symbols.
//
// The suite lives in a tests/ directory rather than beside the code: the
// indexer classifies it by that directory marker and emits its `tests` edge,
// so the changed symbol is provably covered, while the filename carries none
// of the fragments the old coverage probe scanned for. That is the gap the
// issue's envelope fell into — test targets listed, coverage denied.
func vitestCoveredRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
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
	write := func(rel, src string) {
		t.Helper()
		abs := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(t, os.WriteFile(abs, []byte(src), 0o644))
	}

	run("init", "-b", "main")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	run("config", "diff.mnemonicPrefix", "false")
	run("config", "diff.noprefix", "false")

	// Repo-relative and therefore '/'-spelled on every platform — the graph
	// keys its file nodes that way and so does the diff these paths join.
	const prod = "src/production.ts"
	const test = "tests/production.ts"
	write(prod, `export function resolveEntityOrderBy(sort: string): string[] {
  return [sort];
}
`)
	write(test, `import { describe, expect, it } from "vitest";
import { resolveEntityOrderBy } from "../src/production";

function expectResolveEntityOrderByBehaviors() {
  expect(resolveEntityOrderBy("name")).toEqual(["name"]);
  expect(resolveEntityOrderBy("id")).toEqual(["id"]);
}

describe("resolveEntityOrderBy", () => {
  it("covers the sort field", expectResolveEntityOrderByBehaviors);
});
`)
	run("add", ".")
	run("commit", "-m", "base")
	run("tag", "base-ref")

	write(prod, `export function resolveEntityOrderBy(sort: string): string[] {
  const field = sort.trim();
  return [field];
}
`)
	run("add", ".")
	run("commit", "-m", "change")
	return dir
}

// TestReviewPackNeverClaimsNoTestSymbolsWithTestTargets is the end-to-end
// regression for issue #350. The reported envelope listed the test files
// covering the change AND a summary asserting the index carried no test
// symbols — two statements about the same graph that cannot both be true.
// Whatever the repo-wide coverage probe concludes, the summary and the
// test-target list must agree.
func TestReviewPackNeverClaimsNoTestSymbolsWithTestTargets(t *testing.T) {
	srv := indexedSiblingServer(t, vitestCoveredRepo(t))

	res := callReviewPack(t, srv, map[string]any{"base": "base-ref"})
	require.False(t, res.IsError, "review_pack errored: %v", res)

	var out struct {
		Summary     string   `json:"summary"`
		TestTargets []string `json:"test_targets"`
		FileRisk    []struct {
			File      string `json:"file"`
			Symbols   int    `json:"symbols"`
			Uncovered int    `json:"uncovered"`
		} `json:"file_risk"`
	}
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))

	require.NotEmpty(t, out.TestTargets, "the vitest probe covers the changed symbol")
	require.NotContains(t, out.Summary, "no test symbols",
		"the summary contradicts test_targets in the same envelope: %s", out.Summary)
}

// TestReviewPackCoverageEvidenceIsRecorded pins the other half: with the
// index attesting coverage, the per-file rows carry the evidence behind the
// risk tier instead of reporting zero symbols evaluated.
func TestReviewPackCoverageEvidenceIsRecorded(t *testing.T) {
	srv := indexedSiblingServer(t, vitestCoveredRepo(t))

	res := callReviewPack(t, srv, map[string]any{"base": "base-ref"})
	require.False(t, res.IsError, "review_pack errored: %v", res)

	var out struct {
		FileRisk []struct {
			File      string `json:"file"`
			Symbols   int    `json:"symbols"`
			Uncovered int    `json:"uncovered"`
		} `json:"file_risk"`
	}
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))

	evaluated := 0
	for _, fr := range out.FileRisk {
		evaluated += fr.Symbols
	}
	require.Positive(t, evaluated,
		"coverage was attestable, so the changed symbols must be evaluated: %+v", out.FileRisk)
}
