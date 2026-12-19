//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/review"
)

func TestReviewFileRiskEvidenceSurvivesBothWireProjections(t *testing.T) {
	risks := []review.FileRisk{
		{File: "app/volume.rs", Risk: "CRITICAL", Affected: 42, InferredCount: 2, UnverifiedParameterType: true, Symbols: 3, Uncovered: 2,
			RiskDriver:      &review.FileRiskDriver{ID: "volume::source", Kind: "variable", Direct: 10, SecondHop: 12, Affected: 28},
			UncoveredByKind: map[string]int{"variable": 1, "method": 1}},
		{File: "README.md", Risk: "LOW"},
	}
	legacy := reviewPayload(&review.ReviewReport{FileRisk: risks})["file_risk"]
	pack := reviewPackPayload(reviewEnvelope{FileRisk: risks})["file_risk"]
	require.Equal(t, legacy, pack)
	plain := legacy.([]map[string]any)[1]
	require.Equal(t, 0, plain["findings"], "legacy zero-valued counters stay present")
	require.NotContains(t, plain, "risk_driver")
	wire, err := json.Marshal(legacy)
	require.NoError(t, err)
	var decoded []review.FileRisk
	require.NoError(t, json.Unmarshal(wire, &decoded))
	require.Equal(t, risks, decoded)
}

func TestReviewGCXFileRiskEvidence(t *testing.T) {
	const file = "app/volume control.rs"
	risks := []review.FileRisk{
		{File: file, Risk: "CRITICAL", Affected: 42, InferredCount: 2, UnverifiedParameterType: true, Symbols: 3, Uncovered: 2,
			RiskDriver: &review.FileRiskDriver{
				ID: file + "::source", Kind: "variable", Line: 12, Direct: 10, SecondHop: 13,
				Affected: 28, InferredCount: 1, TestFileCount: 1, LowerBound: true, Truncated: true, UnverifiedParameterType: true,
			},
			UncoveredByKind: map[string]int{"variable": 1, "method": 1}},
		{File: "app/high.rs", Risk: "HIGH",
			RiskDriver: &review.FileRiskDriver{ID: "app/high.rs::target", Direct: 5, Affected: 5}},
		{File: "app/findings.rs", Risk: "HIGH", Findings: 5},
		{File: "README.md", Risk: "LOW", Symbols: 1, Uncovered: 1},
	}
	for _, tc := range []struct {
		tool     string
		sections []string
		encode   func([]review.FileRisk, int) ([]byte, error)
	}{
		{"review", []string{"review.summary", "review.comments", "review.file_risk"}, func(risks []review.FileRisk, budget int) ([]byte, error) {
			return encodeReview(reviewPayload(&review.ReviewReport{FileRisk: risks}), budget)
		}},
		{"review_pack", []string{"review_pack.summary", "review_pack.changed_symbols", "review_pack.file_risk", "review_pack.findings", "review_pack.guards"}, func(risks []review.FileRisk, budget int) ([]byte, error) {
			return encodeReviewPack(reviewPackPayload(reviewEnvelope{FileRisk: risks}), budget)
		}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			payload, err := tc.encode(risks, 0)
			require.NoError(t, err)
			sections := gcxSections(t, string(payload))
			require.Len(t, sections, len(tc.sections)+2)
			for i, tool := range tc.sections {
				require.Equal(t, tool, sections[i].Header.Tool)
				if tool == tc.tool+".file_risk" {
					require.Len(t, sections[i].Rows, len(risks))
					require.Equal(t, "42", sections[i].Rows[0]["affected"], "file reach can come from another symbol")
					require.Equal(t, "2", sections[i].Rows[0]["inferred_count"])
					require.Equal(t, "true", sections[i].Rows[0]["unverified_parameter_type"])
					require.Equal(t, "1", sections[i].Rows[3]["uncovered"], "low-tier legacy counts remain visible")
				}
			}
			drivers := sections[len(tc.sections)]
			require.Equal(t, tc.tool+".risk_driver", drivers.Header.Tool)
			require.Equal(t, []map[string]string{
				{"file": file, "id": file + "::source", "kind": "variable", "line": "12", "direct": "10", "second_hop": "13", "affected": "28", "inferred_count": "1", "test_file_count": "1", "lower_bound": "true", "truncated": "true", "unverified_parameter_type": "true"},
				{"file": "app/high.rs", "id": "app/high.rs::target", "kind": "", "line": "0", "direct": "5", "second_hop": "0", "affected": "5", "inferred_count": "0", "test_file_count": "0", "lower_bound": "false", "truncated": "false", "unverified_parameter_type": "false"},
			}, drivers.Rows)
			uncovered := sections[len(tc.sections)+1]
			require.Equal(t, tc.tool+".uncovered_by_kind", uncovered.Header.Tool)
			require.Equal(t, []map[string]string{
				{"file": file, "kind": "method", "count": "1"},
				{"file": file, "kind": "variable", "count": "1"},
			}, uncovered.Rows)

			kindSection := bytes.Index(payload, []byte("GCX1 tool="+tc.tool+".uncovered_by_kind "))
			require.Positive(t, kindSection)
			driverOnly, err := tc.encode(risks, kindSection)
			require.NoError(t, err)
			require.Equal(t, payload[:kindSection], driverOnly, "keep evidence sections that fit the budget")

			withoutEvidence := append([]review.FileRisk(nil), risks...)
			for i := range withoutEvidence {
				withoutEvidence[i].RiskDriver = nil
				withoutEvidence[i].UncoveredByKind = nil
			}
			baseline, err := tc.encode(withoutEvidence, 0)
			require.NoError(t, err)
			tight, err := tc.encode(risks, len(baseline))
			require.NoError(t, err)
			require.Equal(t, baseline, tight, "optional evidence must yield before the existing tables")

			payload, err = tc.encode(risks[2:], 0)
			require.NoError(t, err)
			require.Len(t, gcxSections(t, string(payload)), len(tc.sections), "no empty evidence sections")
		})
	}
}

// coverageProbeServer builds a bare Server around g — enough for the
// coverage-attestation probe, which reads nothing but the graph.
func coverageProbeServer(g graph.Store) *Server {
	return &Server{graph: g}
}

func testSymbol(id, file string, meta map[string]any) *graph.Node {
	return &graph.Node{
		ID: id, Name: id, Kind: graph.KindFunction, FilePath: file, Meta: meta,
	}
}

// TestCoverageKnownFromTestStamp is the regression for issue #350: a vitest
// probe co-located with the code it exercises carries no path fragment the
// old probe looked for beyond the filename, and an annotation-driven test
// carries none at all. The indexer stamps both is_test, so the attestation
// must follow the stamp rather than a hardcoded fragment list.
func TestCoverageKnownFromTestStamp(t *testing.T) {
	g := graph.New()
	g.AddNode(testSymbol("src/production.ts::resolveEntityOrderBy", "src/production.ts", nil))
	g.AddNode(testSymbol(
		"src/production.test.ts::expectResolveEntityOrderByBehaviors",
		"src/production.test.ts",
		map[string]any{"is_test": true, "test_runner": "vitest"},
	))
	s := coverageProbeServer(g)

	require.True(t, s.coverageKnownForDiff(context.Background(), "", []string{"src/production.ts", "src/production.test.ts"}),
		"a stamped vitest probe attests coverage for the changed TypeScript")
}

// TestCoverageKnownAnnotationDrivenTest pins the case the fragment probe
// could never see: a Rust #[test] in a production-path file. It has no test
// filename and no test directory — only the indexer's stamp.
func TestCoverageKnownAnnotationDrivenTest(t *testing.T) {
	g := graph.New()
	g.AddNode(testSymbol("src/lib.rs::parse", "src/lib.rs", nil))
	g.AddNode(testSymbol("src/lib.rs::parses_empty", "src/lib.rs", map[string]any{"is_test": true}))

	require.True(t, coverageProbeServer(g).coverageKnownForDiff(context.Background(), "", []string{"src/lib.rs"}))
}

// TestCoverageUnknownWhenIndexExcludesTests pins the behaviour the
// attestation exists for: an index whose config drops the language's test
// files must NOT read as "untested", it must read as unknown.
func TestCoverageUnknownWhenIndexExcludesTests(t *testing.T) {
	g := graph.New()
	g.AddNode(testSymbol("pkg/foo.go::Bar", "pkg/foo.go", nil))

	require.False(t, coverageProbeServer(g).coverageKnownForDiff(context.Background(), "", []string{"pkg/foo.go"}))
}

// TestCoverageKnownIsPerLanguage pins that attesting one language does not
// attest another: a repo that indexes Go tests but excludes its TypeScript
// tests can still only speak for the Go half of a polyglot diff.
func TestCoverageKnownIsPerLanguage(t *testing.T) {
	g := graph.New()
	g.AddNode(testSymbol("pkg/foo.go::Bar", "pkg/foo.go", nil))
	g.AddNode(testSymbol("pkg/foo_test.go::TestBar", "pkg/foo_test.go", nil))
	g.AddNode(testSymbol("src/app.ts::render", "src/app.ts", nil))
	s := coverageProbeServer(g)

	require.True(t, s.coverageKnownForDiff(context.Background(), "", []string{"pkg/foo.go"}))
	require.False(t, s.coverageKnownForDiff(context.Background(), "", []string{"pkg/foo.go", "src/app.ts"}),
		"Go tests say nothing about whether TypeScript tests are indexed")
}

// TestCoverageKnownWindowsSeparators pins the Windows shape from the issue
// report: graph nodes carry backslash-separated paths while git emits
// forward slashes, and both spellings must classify the same.
func TestCoverageKnownWindowsSeparators(t *testing.T) {
	g := graph.New()
	g.AddNode(testSymbol(`src\production.ts::resolve`, `src\production.ts`, nil))
	g.AddNode(testSymbol(`src\__tests__\production.ts::probe`, `src\__tests__\production.ts`, nil))

	require.True(t, coverageProbeServer(g).coverageKnownForDiff(context.Background(), "", []string{"src/production.ts"}))
}

// TestTestIndexProbeResetsOnReindex pins the staleness fix: the probe is
// cached per repo prefix, and a probe that ran before the test-edge pass
// stamped its symbols used to pin "no tests" for the daemon's lifetime.
func TestTestIndexProbeResetsOnReindex(t *testing.T) {
	g := graph.New()
	g.AddNode(testSymbol("pkg/foo.go::Bar", "pkg/foo.go", nil))
	s := coverageProbeServer(g)

	require.False(t, s.coverageKnownForDiff(context.Background(), "", []string{"pkg/foo.go"}), "mid-warmup: no test symbols yet")

	g.AddNode(testSymbol("pkg/foo_test.go::TestBar", "pkg/foo_test.go", nil))
	require.False(t, s.coverageKnownForDiff(context.Background(), "", []string{"pkg/foo.go"}), "still serving the cached answer")

	s.resetTestIndexProbe()
	require.True(t, s.coverageKnownForDiff(context.Background(), "", []string{"pkg/foo.go"}),
		"the reset must let the next review see the test symbols the reindex landed")
}

// TestCoverageKnownIgnoresNonCodeChanges pins that a docs-only changeset
// carries no language with a test convention to attest.
func TestCoverageKnownIgnoresNonCodeChanges(t *testing.T) {
	g := graph.New()
	g.AddNode(testSymbol("pkg/foo_test.go::TestBar", "pkg/foo_test.go", nil))

	require.False(t, coverageProbeServer(g).coverageKnownForDiff(context.Background(), "", []string{"README.md", "docs/guide.md"}))
}
