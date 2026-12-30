package review

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// sampleDiff is a tiny unified diff with two added lines the relocation phase can
// anchor verbatim snippets against.
const sampleDiff = `diff --git a/app/svc.go b/app/svc.go
index 1111111..2222222 100644
--- a/app/svc.go
+++ b/app/svc.go
@@ -1,3 +1,6 @@
 package app

+func Risky(p *Account) int {
+	return p.Balance // nil-deref: p may be nil
+}
`

// stubGen returns a canned reply regardless of the prompt. It records the last
// prompt it was given so the test can assert grounding without a live model.
type stubGen struct {
	reply      string
	err        error
	lastPrompt string
}

func (s *stubGen) gen(_ context.Context, prompt string, _ int) (string, error) {
	s.lastPrompt = prompt
	if s.err != nil {
		return "", s.err
	}
	return s.reply, nil
}

func testResolver(t *testing.T) *RuleResolver {
	t.Helper()
	// repoRoot empty + customPath empty → only the global + embedded layers; the
	// embedded `**` catch-all guarantees RuleFor always resolves.
	r, err := NewRuleResolver("", "")
	require.NoError(t, err)
	return r
}

// TestRunRelocatesAndBlocks proves the happy path: a stubbed LLM returns a
// critical finding whose snippet matches an added line; the relocation phase
// anchors it to that exact new-side line, the deterministic rulepack finding is
// merged in, and the worst-of verdict over the merged set is BLOCK.
func TestRunRelocatesAndBlocks(t *testing.T) {
	gen := &stubGen{reply: `[
	  {"file":"app/svc.go","snippet":"return p.Balance","message":"possible nil dereference of p","severity":"critical","category":"correctness"}
	]`}

	// A deterministic rulepack match the caller hands in (already line-exact).
	matches := []astquery.Match{
		{Detector: "go-loop-query-call", File: "app/svc.go", Line: 4, EndLine: 4,
			Severity: "warning", Text: "query inside loop", SymbolID: "app/svc.go::Risky"},
	}

	report, err := Run(context.Background(), nil, gen.gen, Options{
		RepoRoot:        "/tmp/repo",
		Diff:            sampleDiff,
		RulepackMatches: matches,
		Rules:           testResolver(t),
		UseLLM:          true,
	})
	require.NoError(t, err)
	require.NotNil(t, report)

	// The LLM finding relocated to an exact line (RELOCATE worked).
	var llm *Finding
	for i := range report.Findings {
		if report.Findings[i].Source == "llm" {
			llm = &report.Findings[i]
			break
		}
	}
	require.NotNil(t, llm, "the LLM finding must survive relocation")
	require.Greater(t, llm.Line, 0, "an LLM finding must be line-anchored")
	require.Equal(t, llm.Line, llm.StartLine)
	require.NotEqual(t, AnchorUnresolved, llm.Anchor, "the finding must carry a resolved anchor tier")
	require.Equal(t, "app/svc.go", llm.File)

	// The deterministic rulepack finding is merged in.
	hasRulepack := false
	for _, f := range report.Findings {
		if f.Source == "rulepack" {
			hasRulepack = true
		}
	}
	require.True(t, hasRulepack, "the deterministic rule finding must be merged into the report")

	// Worst-of verdict: the critical finding blocks.
	require.Equal(t, VerdictBlock, report.Verdict)
	require.Equal(t, 1, report.Stats.Rulepack)
	require.Equal(t, 1, report.Stats.LLM)
	require.Equal(t, 0, report.Stats.Dropped)
}

// TestRunDisabledLLMKeepsDeterministic proves Run is total when the LLM is off:
// it still returns the deterministic rule findings plus a verdict, no error, no
// LLM call.
func TestRunDisabledLLMKeepsDeterministic(t *testing.T) {
	matches := []astquery.Match{
		{Detector: "go-inverted-err-check", File: "app/svc.go", Line: 3, EndLine: 3,
			Severity: "error", Text: "inverted error check", SymbolID: "app/svc.go::Risky"},
	}

	report, err := Run(context.Background(), nil, nil /* gen */, Options{
		RepoRoot:        "/tmp/repo",
		Diff:            sampleDiff,
		RulepackMatches: matches,
		Rules:           testResolver(t),
		UseLLM:          false,
	})
	require.NoError(t, err)
	require.NotNil(t, report)

	require.Len(t, report.Findings, 1, "only the deterministic rule finding")
	require.Equal(t, "rulepack", report.Findings[0].Source)
	require.Equal(t, VerdictBlock, report.Verdict, "an error-severity rule finding blocks")
	require.Equal(t, 0, report.Stats.LLM)
	require.False(t, report.Stats.LLMRequested)
}

// TestRunGarbageLLMDegrades proves a failing / garbage LLM never errors and never
// drops the deterministic findings: a gen that errors and a gen that returns
// non-JSON both yield a report with the rule findings + a verdict.
func TestRunGarbageLLMDegrades(t *testing.T) {
	matches := []astquery.Match{
		{Detector: "go-self-comparison", File: "app/svc.go", Line: 3,
			Severity: "warning", Text: "self comparison", SymbolID: "app/svc.go::Risky"},
	}

	cases := []*stubGen{
		{err: errors.New("model offline")},
		{reply: "I think the code looks fine, no JSON here."},
		{reply: "[]"}, // valid empty array
	}

	for _, gen := range cases {
		report, err := Run(context.Background(), nil, gen.gen, Options{
			RepoRoot:        "/tmp/repo",
			Diff:            sampleDiff,
			RulepackMatches: matches,
			Rules:           testResolver(t),
			UseLLM:          true,
		})
		require.NoError(t, err)
		require.NotNil(t, report)
		require.Len(t, report.Findings, 1, "the deterministic finding survives a bad LLM")
		require.Equal(t, "rulepack", report.Findings[0].Source)
		require.Equal(t, VerdictReview, report.Verdict, "a warning-severity finding → REVIEW")
		require.Equal(t, 0, report.Stats.LLM)
	}
}

// TestRunUnresolvedLLMDropped proves an LLM finding whose snippet matches nothing
// in the change is dropped (not anchored to a bogus line) and counted.
func TestRunUnresolvedLLMDropped(t *testing.T) {
	gen := &stubGen{reply: `[
	  {"file":"app/svc.go","snippet":"this text appears nowhere in the diff","message":"ghost","severity":"error","category":"x"}
	]`}

	report, err := Run(context.Background(), nil, gen.gen, Options{
		RepoRoot:        "/tmp/repo",
		Diff:            sampleDiff,
		RulepackMatches: nil,
		Rules:           testResolver(t),
		UseLLM:          true,
	})
	require.NoError(t, err)
	require.Empty(t, report.Findings, "an un-anchorable LLM finding is dropped")
	require.Equal(t, 1, report.Stats.Dropped)
	require.Equal(t, VerdictApprove, report.Verdict, "no findings → APPROVE")
}

// TestBuildReviewPromptPure asserts the prompt builder is a pure function whose
// output carries the resolved per-file rule and the pack context — the grounding
// the MAIN phase relies on.
func TestBuildReviewPromptPure(t *testing.T) {
	rules := map[string]config.ReviewRule{
		"app/svc.go": {Name: "auth-strict", Path: "app/**", Severity: "error", Rulepack: "security"},
	}
	pack := &ReviewPack{
		Changed: []PackEntry{{ID: "app/svc.go::Risky", File: "app/svc.go", Line: 3, Tier: TierChanged,
			Diff: "+func Risky(p *Account) int {\n"}},
		Budget: 0,
	}
	det := []Finding{{Rule: "test", Severity: SevWarning, File: "app/svc.go", Line: 4, Message: "existing rulepack hit"}}

	in := promptInput{Rules: rules, Pack: pack, Deterministic: det}
	p1 := buildReviewPrompt(in)
	p2 := buildReviewPrompt(in)
	require.Equal(t, p1, p2, "buildReviewPrompt must be deterministic (pure)")

	require.Contains(t, p1, "auth-strict", "the resolved rule name must be in the prompt")
	require.Contains(t, p1, "security", "the resolved rulepack must be in the prompt")
	require.Contains(t, p1, "app/svc.go", "the changed file must be grounded in the prompt")
	require.Contains(t, p1, "func Risky", "the pack diff context must be in the prompt")
	require.Contains(t, p1, "existing rulepack hit", "established deterministic findings must be in the prompt")
	require.True(t, strings.Contains(p1, "JSON"), "the prompt must instruct a JSON reply")
}

// TestCandidateSeverityFloor proves a rule's severity floor raises a weaker model
// verdict when a candidate is converted to a finding.
func TestCandidateSeverityFloor(t *testing.T) {
	c := reviewCandidate{File: "app/svc.go", Message: "x", Severity: "info"}
	f := candidateToFinding(c, config.ReviewRule{Name: "r", Severity: "error"})
	require.Equal(t, SevError, f.Severity, "the rule severity floor must raise the finding severity")
	require.Equal(t, "llm", f.Source)
}

// TestRankFileRiskUsesImpact proves per-file risk is taken from the impact map
// and the report is ranked worst-first.
func TestRankFileRiskUsesImpact(t *testing.T) {
	diff := &analysis.DiffResult{
		ChangedSymbols: []analysis.ChangedSymbol{
			{ID: "app/a.go::A", FilePath: "app/a.go", Line: 1},
			{ID: "app/b.go::B", FilePath: "app/b.go", Line: 1},
		},
		ChangedFiles: []string{"app/a.go", "app/b.go"},
	}
	impact := map[string]*analysis.ImpactResult{
		"app/a.go::A": {Risk: analysis.RiskCritical},
		"app/b.go::B": {Risk: analysis.RiskLow},
	}
	rows := rankFileRisk(diff, impact, nil, "", true)
	require.Len(t, rows, 2)
	require.Equal(t, "app/a.go", rows[0].File, "the critical-risk file ranks first")
	require.Equal(t, string(analysis.RiskCritical), rows[0].Risk)
	require.Equal(t, string(analysis.RiskLow), rows[1].Risk)
}

// TestRankFileRiskNormalizesRepoPrefix pins the multi-repo shape: changed
// symbols carry graph-prefixed file paths while the diff's changed files are
// repo-relative. The rollup must merge both onto one row per file (keyed
// relative), carrying the symbol's impact tier — not emit a prefixed
// impact-tier row plus a LOW diff-only duplicate.
func TestRankFileRiskNormalizesRepoPrefix(t *testing.T) {
	diff := &analysis.DiffResult{
		ChangedSymbols: []analysis.ChangedSymbol{
			{ID: "myrepo/app/a.go::A", FilePath: "myrepo/app/a.go", Line: 1},
		},
		ChangedFiles: []string{"app/a.go", "app/b.go"},
	}
	impact := map[string]*analysis.ImpactResult{
		"myrepo/app/a.go::A": {Risk: analysis.RiskCritical},
	}
	rows := rankFileRisk(diff, impact, nil, "myrepo", true)
	require.Len(t, rows, 2, "one row per file, prefixed and relative forms merged")
	require.Equal(t, "app/a.go", rows[0].File)
	require.Equal(t, string(analysis.RiskCritical), rows[0].Risk)
	require.Equal(t, "app/b.go", rows[1].File)
}

func TestRankFileRiskExcludesBindingsFromDriversAndCoverage(t *testing.T) {
	const file = "repo/app/run.go"
	owner := analysis.ChangedSymbol{ID: "Run", Kind: string(graph.KindFunction), FilePath: file}
	diff := &analysis.DiffResult{ChangedSymbols: []analysis.ChangedSymbol{owner}}
	impact := map[string]*analysis.ImpactResult{
		owner.ID: {Risk: analysis.RiskHigh, TotalAffected: 5, TestFiles: []string{"app/run_test.go"}},
		"local":  {Risk: analysis.RiskCritical, TotalAffected: 42},
	}
	baseline := rankFileRisk(diff, impact, nil, "repo", true)
	diff.ChangedSymbols = append(diff.ChangedSymbols,
		analysis.ChangedSymbol{ID: "local", Kind: string(graph.KindLocal), FilePath: file},
		analysis.ChangedSymbol{ID: "param", Kind: string(graph.KindParam), FilePath: file},
		owner,
		analysis.ChangedSymbol{ID: "other", Kind: string(graph.KindLocal), FilePath: "repo/app/other.go"},
	)
	rows := rankFileRisk(diff, impact, nil, "repo", true)
	require.Len(t, rows, 2)
	require.Equal(t, baseline[0], rows[0])
	require.Equal(t, "HIGH", rows[0].Risk)
	require.Equal(t, owner.ID, rows[0].RiskDriver.ID)
	require.Equal(t, 1, rows[0].Symbols)
	require.Zero(t, rows[0].Uncovered)
	require.Equal(t, "app/other.go", rows[1].File)
	require.Zero(t, rows[1].Symbols)
	require.Zero(t, rows[1].Uncovered)
	require.Nil(t, rows[1].RiskDriver)
	require.Equal(t, VerdictReview, computeVerdict(nil, rows))
}

// TestRankFileRiskCoverageEvidence pins the per-file coverage rollup: the
// widest blast radius among the file's changed symbols, the changed-symbol
// count, and how many of them lack a covering test.
func TestRankFileRiskCoverageEvidence(t *testing.T) {
	diff := &analysis.DiffResult{
		ChangedSymbols: []analysis.ChangedSymbol{
			{ID: "app/a.go::A", FilePath: "app/a.go", Line: 1},
			{ID: "app/a.go::B", FilePath: "app/a.go", Line: 20},
		},
		ChangedFiles: []string{"app/a.go"},
	}
	impact := map[string]*analysis.ImpactResult{
		"app/a.go::A": {Risk: analysis.RiskCritical, TotalAffected: 42, TestFiles: []string{"app/a_test.go"}},
		"app/a.go::B": {Risk: analysis.RiskLow, TotalAffected: 3},
	}
	rows := rankFileRisk(diff, impact, nil, "", true)
	require.Len(t, rows, 1)
	require.Equal(t, 42, rows[0].Affected, "the widest symbol's blast radius wins")
	require.Equal(t, 2, rows[0].Symbols)
	require.Equal(t, 1, rows[0].Uncovered, "B has no covering test")
}

// The widest symbol can have a lower tier than a narrower, near-hop change.
func TestRankFileRiskExplainsPromotionWithoutChangingTheVerdict(t *testing.T) {
	const file = "app/volume.rs"
	symbol := func(id, kind string, line int) analysis.ChangedSymbol {
		return analysis.ChangedSymbol{ID: id, Kind: kind, FilePath: "repo/" + file, Line: line}
	}
	diff := &analysis.DiffResult{ChangedSymbols: []analysis.ChangedSymbol{
		symbol("widest", "function", 1),
		symbol("driver", "variable", 12),
		symbol("orphan", "method", 30),
		symbol("unknown", "", 42),
	}, ChangedFiles: []string{file}}
	impact := map[string]*analysis.ImpactResult{
		"widest": {Risk: analysis.RiskHigh, TotalAffected: 42, ByDepth: map[int][]analysis.ImpactEntry{1: make([]analysis.ImpactEntry, 4), 2: make([]analysis.ImpactEntry, 21)}, TestFiles: []string{"tests/test_volume.rs"}},
		"driver": {Risk: analysis.RiskCritical, TotalAffected: 28, ByDepth: map[int][]analysis.ImpactEntry{1: make([]analysis.ImpactEntry, 10), 2: make([]analysis.ImpactEntry, 13)}, LowerBound: true},
	}
	rows := rankFileRisk(diff, impact, nil, "repo", true)
	require.Len(t, rows, 1)
	row := rows[0]
	require.Equal(t, file, row.File)
	require.Equal(t, string(analysis.RiskCritical), row.Risk)
	require.Equal(t, 42, row.Affected)
	require.Equal(t, &FileRiskDriver{ID: "driver", Kind: "variable", Line: 12, Direct: 10, SecondHop: 13, Affected: 28, LowerBound: true}, row.RiskDriver)
	require.Equal(t, map[string]int{"variable": 1, "method": 1, "unknown": 1}, row.UncoveredByKind)
	require.Equal(t, 3, row.Uncovered)
	require.Equal(t, VerdictBlock, computeVerdict(nil, rows))

	unknown := rankFileRisk(diff, impact, nil, "repo", false)
	require.Equal(t, row.RiskDriver, unknown[0].RiskDriver, "risk evidence doesn't imply coverage knowledge")
	require.Zero(t, unknown[0].Uncovered)
	require.Nil(t, unknown[0].UncoveredByKind)
	require.Equal(t, VerdictBlock, computeVerdict(nil, unknown))
}

func TestRankFileRiskInferenceDoesNotChooseDriver(t *testing.T) {
	const file = "app/model.go"
	diff := &analysis.DiffResult{ChangedSymbols: []analysis.ChangedSymbol{
		{ID: "a", FilePath: file}, {ID: "b", FilePath: file},
	}}
	entries := make([]analysis.ImpactEntry, 5)
	inferred := analysis.ImpactEntry{ID: "tentative", InferredParameterType: true}
	impact := map[string]*analysis.ImpactResult{
		"a": {Risk: analysis.RiskHigh, TotalAffected: 7, InferredCount: 2, UnverifiedParameterType: true,
			ByDepth: map[int][]analysis.ImpactEntry{1: append(entries, inferred), 2: {{ID: "deeper", InferredParameterType: true}}}},
		"b": {Risk: analysis.RiskHigh, TotalAffected: 6,
			ByDepth: map[int][]analysis.ImpactEntry{1: entries, 3: {{ID: "ordinary"}}}},
	}
	rows := rankFileRisk(diff, impact, nil, "", false)
	require.Len(t, rows, 1)
	require.Equal(t, 7, rows[0].Affected)
	require.Equal(t, 2, rows[0].InferredCount)
	require.True(t, rows[0].UnverifiedParameterType)
	require.Equal(t, "b", rows[0].RiskDriver.ID, "only the wider scored reach breaks the tie")
}

func TestRankFileRiskDriverBreaksTiesDeterministically(t *testing.T) {
	const file = "app/svc.go"
	z := analysis.ChangedSymbol{ID: "z", FilePath: file}
	a := analysis.ChangedSymbol{ID: "a", FilePath: file}
	metrics := &analysis.ImpactResult{Risk: analysis.RiskHigh, TotalAffected: 13}
	impact := map[string]*analysis.ImpactResult{"z": metrics, "a": metrics}
	for _, ordered := range [][]analysis.ChangedSymbol{{z, a}, {a, z}} {
		rows := rankFileRisk(&analysis.DiffResult{ChangedSymbols: ordered}, impact, nil, "", false)
		require.Equal(t, "a", rows[0].RiskDriver.ID)
	}
}

// TestRankFileRiskCoverageUnknown pins the epistemic guard: when the graph
// indexes no test symbols (coverageKnown false), no row may claim untested
// symbols — blindness is not a finding. The risk tier itself stays.
func TestRankFileRiskCoverageUnknown(t *testing.T) {
	diff := &analysis.DiffResult{
		ChangedSymbols: []analysis.ChangedSymbol{
			{ID: "app/a.go::A", FilePath: "app/a.go", Line: 1},
		},
		ChangedFiles: []string{"app/a.go"},
	}
	impact := map[string]*analysis.ImpactResult{
		"app/a.go::A": {Risk: analysis.RiskCritical, TotalAffected: 42},
	}
	rows := rankFileRisk(diff, impact, nil, "", false)
	require.Len(t, rows, 1)
	require.Equal(t, string(analysis.RiskCritical), rows[0].Risk, "the blast-radius tier stays")
	require.Equal(t, 42, rows[0].Affected, "blast radius is a graph fact, not a coverage claim")
	require.Zero(t, rows[0].Symbols, "no coverage claims when the index carries no tests")
	require.Zero(t, rows[0].Uncovered)
}

// TestRankFileRiskExemptsTestFilesFromCoverageDebt pins the exemption: a test
// file's own symbols have no covering test by construction, so counting them
// as uncovered was an unsatisfiable demand that pinned every branch touching
// tests at BLOCK with nothing to fix. The blast-radius tier survives; only the
// coverage debt is dropped, which caps the file's verdict contribution.
func TestRankFileRiskExemptsTestFilesFromCoverageDebt(t *testing.T) {
	diff := &analysis.DiffResult{
		ChangedSymbols: []analysis.ChangedSymbol{
			{ID: "tests/test_svc.py::test_a", FilePath: "tests/test_svc.py", Line: 1},
			{ID: "pkg/svc_test.go::TestB", FilePath: "pkg/svc_test.go", Line: 1},
			{ID: "pkg/svc.go::C", FilePath: "pkg/svc.go", Line: 1},
		},
		ChangedFiles: []string{"tests/test_svc.py", "pkg/svc_test.go", "pkg/svc.go"},
	}
	impact := map[string]*analysis.ImpactResult{
		"tests/test_svc.py::test_a": {Risk: analysis.RiskCritical, TotalAffected: 80},
		"pkg/svc_test.go::TestB":    {Risk: analysis.RiskCritical, TotalAffected: 40},
		"pkg/svc.go::C":             {Risk: analysis.RiskCritical, TotalAffected: 12},
	}
	rows := rankFileRisk(diff, impact, nil, "", true)

	byFile := map[string]FileRisk{}
	for _, r := range rows {
		byFile[r.File] = r
	}
	for _, f := range []string{"tests/test_svc.py", "pkg/svc_test.go"} {
		require.Equal(t, 1, byFile[f].Symbols, "%s: the changed symbol is still counted", f)
		require.Zero(t, byFile[f].Uncovered, "%s: a test file owes no covering test", f)
		require.Equal(t, string(analysis.RiskCritical), byFile[f].Risk,
			"%s: the blast-radius tier is a graph fact and stays", f)
	}
	require.Equal(t, 1, byFile["pkg/svc.go"].Uncovered, "production code still owes a covering test")

	// The whole point: without the exemption the test files alone would block.
	require.Equal(t, VerdictReview,
		computeVerdict(nil, []FileRisk{byFile["tests/test_svc.py"], byFile["pkg/svc_test.go"]}),
		"a changeset of test files alone must not BLOCK on unsatisfiable coverage debt")
	require.Equal(t, VerdictBlock, computeVerdict(nil, []FileRisk{byFile["pkg/svc.go"]}),
		"genuinely untested critical-risk production code still blocks")
}

// TestSummarizeCoveragePhrasing pins the four risk-driven headlines: untested
// risk, fully covered risk, unattestable coverage, and coverage that simply
// was not evaluated.
func TestSummarizeCoveragePhrasing(t *testing.T) {
	critical := string(analysis.RiskCritical)

	untested := summarize(VerdictBlock, nil, []FileRisk{{File: "a.go", Risk: critical, Symbols: 2, Uncovered: 1}}, true)
	require.Contains(t, untested, "1 without covering tests")

	covered := summarize(VerdictReview, nil, []FileRisk{{File: "a.go", Risk: critical, Symbols: 2}}, true)
	require.Contains(t, covered, "all test-covered")

	unknown := summarize(VerdictBlock, nil, []FileRisk{{File: "a.go", Risk: critical}}, false)
	require.Contains(t, unknown, "test coverage unknown")

	// The index DOES carry test symbols; the changeset just mapped to no
	// graph symbols to evaluate. Blaming the index here is the fabrication
	// issue #350 reported, so the headline must not.
	notEvaluated := summarize(VerdictBlock, nil, []FileRisk{{File: "a.go", Risk: critical}}, true)
	require.Contains(t, notEvaluated, "coverage not evaluated")
	require.NotContains(t, notEvaluated, "carries no test symbols")
}

// TestComputeVerdictCoverageCap pins the coverage temper: a critical-risk
// file whose changed symbols are all test-covered contributes at most
// REVIEW; the same file with an untested changed symbol blocks.
func TestComputeVerdictCoverageCap(t *testing.T) {
	covered := []FileRisk{{File: "a.go", Risk: string(analysis.RiskCritical), Symbols: 2, Uncovered: 0}}
	require.Equal(t, VerdictReview, computeVerdict(nil, covered),
		"blast radius alone must not block a fully test-covered change")

	untested := []FileRisk{{File: "a.go", Risk: string(analysis.RiskCritical), Symbols: 2, Uncovered: 1}}
	require.Equal(t, VerdictBlock, computeVerdict(nil, untested))

	// No coverage evidence (no impact data) keeps the conservative ladder.
	unknown := []FileRisk{{File: "a.go", Risk: string(analysis.RiskCritical)}}
	require.Equal(t, VerdictBlock, computeVerdict(nil, unknown))
}

func TestRun_CheckEscalationAndExplicitLLMRan(t *testing.T) {
	t.Run("incomplete_rulepack_escalates_approve_to_review", func(t *testing.T) {
		report, err := Run(context.Background(), nil, nil, Options{
			Diff:         sampleDiff,
			DiffProvided: true,
			Checks: &ReviewChecks{
				Rulepack: CheckStatus{Status: CheckPartial, FilesSkipped: 1, Reason: "1 file scanned as hunk fragment"},
				Impact:   CheckStatus{Status: CheckRan, FilesChecked: 1},
			},
		})
		require.NoError(t, err)
		require.Equal(t, VerdictReview, report.Verdict)
		require.Contains(t, report.Summary, "REVIEW: no findings across 1 changed file(s), but deterministic checks were incomplete (1 file scanned as hunk fragment)")
		require.Nil(t, report.Pack, "lazy BuildReviewPack must skip pack when !UseLLM && !IncludePack")
	})

	t.Run("not_applicable_rulepack_with_skipped_impact_escalates_unless_llm_valid", func(t *testing.T) {
		checks := &ReviewChecks{
			Rulepack: CheckStatus{Status: CheckNotApplicable, Reason: "no review rules for .ts"},
			Impact:   CheckStatus{Status: CheckSkipped, FilesSkipped: 1, Reason: "1 file not in graph"},
		}
		// Without LLM: escalates to REVIEW.
		rNoLLM, err := Run(context.Background(), nil, nil, Options{
			Diff:         sampleDiff,
			DiffProvided: true,
			Checks:       checks,
		})
		require.NoError(t, err)
		require.Equal(t, VerdictReview, rNoLLM.Verdict)

		// LLM failure / prose / wrong-schema JSON / all-dropped candidates / DepthQuick
		// all set llmRan=false, so escalation STILL triggers.
		for _, tc := range []struct {
			name string
			gen  *stubGen
			cfg  config.ReviewConfig
		}{
			{"llm_error", &stubGen{err: errors.New("offline")}, config.ReviewConfig{}},
			{"llm_prose", &stubGen{reply: "looks good"}, config.ReviewConfig{}},
			{"llm_wrong_schema", &stubGen{reply: `[{"foo":"bar"}]`}, config.ReviewConfig{}},
			{"llm_all_dropped", &stubGen{reply: `[{"file":"app/svc.go","snippet":"nonexistent","message":"ghost","severity":"warning"}]`}, config.ReviewConfig{}},
			{"depth_quick_skips_llm", &stubGen{reply: "[]"}, config.ReviewConfig{QuickMaxLines: 100}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rep, err := Run(context.Background(), nil, tc.gen.gen, Options{
					Diff:         sampleDiff,
					DiffProvided: true,
					UseLLM:       true,
					Config:       tc.cfg,
					Checks:       checks,
				})
				require.NoError(t, err)
				require.Equal(t, VerdictReview, rep.Verdict, "%s must not suppress escalation", tc.name)
				if tc.name == "depth_quick_skips_llm" {
					require.Nil(t, rep.Pack, "DepthQuick must skip BuildReviewPack")
				}
			})
		}

		// Valid empty array `[]` from LLM means LLM genuinely reviewed -> llmRan=true -> stays APPROVE.
		validGen := &stubGen{reply: "[]"}
		rep, err := Run(context.Background(), nil, validGen.gen, Options{
			Diff:         sampleDiff,
			DiffProvided: true,
			UseLLM:       true,
			Checks:       checks,
		})
		require.NoError(t, err)
		require.Equal(t, VerdictApprove, rep.Verdict)
		require.NotNil(t, rep.Pack, "active LLM must build ReviewPack")
		require.Contains(t, rep.Summary, "(impact analysis skipped: 1 file not in graph)")
	})

	t.Run("include_pack_builds_pack_without_llm", func(t *testing.T) {
		rep, err := Run(context.Background(), nil, nil, Options{
			Diff:         sampleDiff,
			DiffProvided: true,
			IncludePack:  true,
		})
		require.NoError(t, err)
		require.NotNil(t, rep.Pack)
	})

	t.Run("diff_provided_empty_never_shells_out_to_git", func(t *testing.T) {
		rep, err := Run(context.Background(), nil, nil, Options{
			RepoRoot:     t.TempDir(), // not a git repo; git diff would fail
			Diff:         "",
			DiffProvided: true,
			Checks: &ReviewChecks{
				Rulepack: CheckStatus{Status: CheckNotApplicable, Reason: "empty diff"},
				Impact:   CheckStatus{Status: CheckNotApplicable, Reason: "empty diff"},
			},
		})
		require.NoError(t, err)
		require.Equal(t, VerdictApprove, rep.Verdict)
		require.Empty(t, rep.FileRisk)
	})
}

func TestSummarizeWithChecks_AllCombinations(t *testing.T) {
	highRisk := []FileRisk{{File: "a.go", Risk: string(analysis.RiskHigh), Symbols: 1, Uncovered: 1}}

	// Risk-escalated + incomplete rulepack appends rulepack note.
	s1 := summarizeWithChecks(VerdictReview, VerdictReview, nil, highRisk, true, &ReviewChecks{
		Rulepack: CheckStatus{Status: CheckPartial, Reason: "syntax error"},
		Impact:   CheckStatus{Status: CheckRan},
	}, false)
	require.Contains(t, s1, "blast-radius risk")
	require.Contains(t, s1, "; deterministic rulepack was incomplete (syntax error)")

	// Check-escalated with 0 fileRisk rows.
	s2 := summarizeWithChecks(VerdictReview, VerdictApprove, nil, nil, false, &ReviewChecks{
		Rulepack: CheckStatus{Status: CheckSkipped, Reason: "oversized file"},
		Impact:   CheckStatus{Status: CheckNotApplicable},
	}, true)
	require.Equal(t, "REVIEW: no findings across 0 changed file(s), but deterministic checks were incomplete (oversized file)", s2)

	// Approve with partial vs skipped impact distinguishes wording.
	s3 := summarizeWithChecks(VerdictApprove, VerdictApprove, nil, []FileRisk{{File: "a.go", Risk: "low"}}, false, &ReviewChecks{
		Rulepack: CheckStatus{Status: CheckRan},
		Impact:   CheckStatus{Status: CheckPartial, Reason: "1 of 2 files unindexed"},
	}, false)
	require.Equal(t, "APPROVE: no findings across 1 changed file(s) (impact analysis partial: 1 of 2 files unindexed)", s3)

	s4 := summarizeWithChecks(VerdictApprove, VerdictApprove, nil, []FileRisk{{File: "a.go", Risk: "low"}}, false, &ReviewChecks{
		Rulepack: CheckStatus{Status: CheckRan},
		Impact:   CheckStatus{Status: CheckSkipped, Reason: "off-disk diff"},
	}, false)
	require.Equal(t, "APPROVE: no findings across 1 changed file(s) (impact analysis skipped: off-disk diff)", s4)
}

func TestReviewDowngradesBlockWhenCoverageIncomplete(t *testing.T) {
	t.Run("unresolved same-name caller downgrades CRITICAL untested BLOCK to REVIEW", func(t *testing.T) {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "flat/v1mod.py", Kind: graph.KindFile, Name: "flat/v1mod.py", FilePath: "flat/v1mod.py", Language: "python"})
		g.AddNode(&graph.Node{ID: "flat/v1mod.py::V1.ping", Kind: graph.KindMethod, Name: "ping", FilePath: "flat/v1mod.py", Language: "python"})
		g.AddEdge(&graph.Edge{From: "flat/v1mod.py", To: "flat/v1mod.py::V1.ping", Kind: graph.EdgeDefines, FilePath: "flat/v1mod.py", Line: 1})
		// An unresolved call to `.ping` makes ClassifyZeroEdge report coverage_incomplete.
		g.AddNode(&graph.Node{ID: "flat/tests/test_v1.py::test_all", Kind: graph.KindFunction, Name: "test_all", FilePath: "flat/tests/test_v1.py", Language: "python"})
		g.AddEdge(&graph.Edge{From: "flat/tests/test_v1.py::test_all", To: "unresolved::*.ping", Kind: graph.EdgeCalls, FilePath: "flat/tests/test_v1.py", Line: 5})

		diff := &analysis.DiffResult{
			ChangedSymbols: []analysis.ChangedSymbol{
				{ID: "flat/v1mod.py::V1.ping", FilePath: "flat/v1mod.py", Kind: "method", Line: 4},
			},
			ChangedFiles: []string{"flat/v1mod.py"},
		}
		impact := map[string]*analysis.ImpactResult{
			"flat/v1mod.py::V1.ping": {Risk: analysis.RiskCritical, TotalAffected: 25},
		}

		rep, err := Run(context.Background(), g, nil, Options{
			DiffProvided:  true,
			DiffResult:    diff,
			Impact:        impact,
			CoverageKnown: true,
		})
		require.NoError(t, err)
		require.Equal(t, VerdictReview, rep.Verdict, "CRITICAL file with coverage_incomplete must downgrade from BLOCK to REVIEW")
		require.True(t, rep.FileRisk[0].CoverageIncomplete)
		require.Contains(t, rep.Summary, "coverage incomplete")
		require.Contains(t, rep.Summary, "downgraded from BLOCK")

		// Real error-severity rule findings must still BLOCK even when coverage is incomplete.
		repWithFinding, err := Run(context.Background(), g, nil, Options{
			DiffProvided:  true,
			DiffResult:    diff,
			Impact:        impact,
			CoverageKnown: true,
			RulepackMatches: []astquery.Match{
				{Detector: "py-real-finding", File: "flat/v1mod.py", Line: 4, EndLine: 4, Severity: "error", Text: "real finding", SymbolID: "flat/v1mod.py::V1.ping"},
			},
		})
		require.NoError(t, err)
		require.Equal(t, VerdictBlock, repWithFinding.Verdict, "error rule finding must still BLOCK when coverage is incomplete")
	})

	t.Run("genuinely uncovered CRITICAL symbol still blocks", func(t *testing.T) {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "flat/v1mod.py", Kind: graph.KindFile, Name: "flat/v1mod.py", FilePath: "flat/v1mod.py", Language: "python"})
		g.AddNode(&graph.Node{ID: "flat/v1mod.py::V1.dead_fn", Kind: graph.KindMethod, Name: "dead_fn", FilePath: "flat/v1mod.py", Language: "python"})
		g.AddEdge(&graph.Edge{From: "flat/v1mod.py", To: "flat/v1mod.py::V1.dead_fn", Kind: graph.EdgeDefines, FilePath: "flat/v1mod.py", Line: 1})

		diff := &analysis.DiffResult{
			ChangedSymbols: []analysis.ChangedSymbol{
				{ID: "flat/v1mod.py::V1.dead_fn", FilePath: "flat/v1mod.py", Kind: "method", Line: 4},
			},
			ChangedFiles: []string{"flat/v1mod.py"},
		}
		impact := map[string]*analysis.ImpactResult{
			"flat/v1mod.py::V1.dead_fn": {Risk: analysis.RiskCritical, TotalAffected: 25},
		}

		rep, err := Run(context.Background(), g, nil, Options{
			DiffProvided:  true,
			DiffResult:    diff,
			Impact:        impact,
			CoverageKnown: true,
		})
		require.NoError(t, err)
		require.Equal(t, VerdictBlock, rep.Verdict, "CRITICAL file with likely_unused uncovered symbol must still BLOCK")
	})

	t.Run("mixed file with one incomplete and one genuinely uncovered CRITICAL symbol still blocks", func(t *testing.T) {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "flat/v1mod.py", Kind: graph.KindFile, Name: "flat/v1mod.py", FilePath: "flat/v1mod.py", Language: "python"})
		g.AddNode(&graph.Node{ID: "flat/v1mod.py::V1.ping", Kind: graph.KindMethod, Name: "ping", FilePath: "flat/v1mod.py", Language: "python"})
		g.AddNode(&graph.Node{ID: "flat/v1mod.py::V1.dead_fn", Kind: graph.KindMethod, Name: "dead_fn", FilePath: "flat/v1mod.py", Language: "python"})
		g.AddEdge(&graph.Edge{From: "flat/v1mod.py", To: "flat/v1mod.py::V1.ping", Kind: graph.EdgeDefines, FilePath: "flat/v1mod.py", Line: 1})
		g.AddEdge(&graph.Edge{From: "flat/v1mod.py", To: "flat/v1mod.py::V1.dead_fn", Kind: graph.EdgeDefines, FilePath: "flat/v1mod.py", Line: 8})
		g.AddNode(&graph.Node{ID: "flat/tests/test_v1.py::test_all", Kind: graph.KindFunction, Name: "test_all", FilePath: "flat/tests/test_v1.py", Language: "python"})
		g.AddEdge(&graph.Edge{From: "flat/tests/test_v1.py::test_all", To: "unresolved::*.ping", Kind: graph.EdgeCalls, FilePath: "flat/tests/test_v1.py", Line: 5})

		diff := &analysis.DiffResult{
			ChangedSymbols: []analysis.ChangedSymbol{
				{ID: "flat/v1mod.py::V1.ping", FilePath: "flat/v1mod.py", Kind: "method", Line: 4},
				{ID: "flat/v1mod.py::V1.dead_fn", FilePath: "flat/v1mod.py", Kind: "method", Line: 8},
			},
			ChangedFiles: []string{"flat/v1mod.py"},
		}
		impact := map[string]*analysis.ImpactResult{
			"flat/v1mod.py::V1.ping":    {Risk: analysis.RiskCritical, TotalAffected: 25},
			"flat/v1mod.py::V1.dead_fn": {Risk: analysis.RiskCritical, TotalAffected: 25},
		}

		rep, err := Run(context.Background(), g, nil, Options{
			DiffProvided:  true,
			DiffResult:    diff,
			Impact:        impact,
			CoverageKnown: true,
		})
		require.NoError(t, err)
		require.Equal(t, VerdictBlock, rep.Verdict)
		require.False(t, rep.FileRisk[0].CoverageIncomplete)
	})

	t.Run("MEDIUM risk coverage_incomplete reports REVIEW without claiming downgrade from BLOCK", func(t *testing.T) {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "flat/v1mod.py", Kind: graph.KindFile, Name: "flat/v1mod.py", FilePath: "flat/v1mod.py", Language: "python"})
		g.AddNode(&graph.Node{ID: "flat/v1mod.py::V1.ping", Kind: graph.KindMethod, Name: "ping", FilePath: "flat/v1mod.py", Language: "python"})
		g.AddEdge(&graph.Edge{From: "flat/v1mod.py", To: "flat/v1mod.py::V1.ping", Kind: graph.EdgeDefines, FilePath: "flat/v1mod.py", Line: 1})
		g.AddNode(&graph.Node{ID: "flat/tests/test_v1.py::test_all", Kind: graph.KindFunction, Name: "test_all", FilePath: "flat/tests/test_v1.py", Language: "python"})
		g.AddEdge(&graph.Edge{From: "flat/tests/test_v1.py::test_all", To: "unresolved::*.ping", Kind: graph.EdgeCalls, FilePath: "flat/tests/test_v1.py", Line: 5})

		diff := &analysis.DiffResult{
			ChangedSymbols: []analysis.ChangedSymbol{
				{ID: "flat/v1mod.py::V1.ping", FilePath: "flat/v1mod.py", Kind: "method", Line: 4},
			},
			ChangedFiles: []string{"flat/v1mod.py"},
		}
		impact := map[string]*analysis.ImpactResult{
			"flat/v1mod.py::V1.ping": {Risk: analysis.RiskMedium, TotalAffected: 4},
		}

		rep, err := Run(context.Background(), g, nil, Options{
			DiffProvided:  true,
			DiffResult:    diff,
			Impact:        impact,
			CoverageKnown: true,
		})
		require.NoError(t, err)
		require.Equal(t, VerdictReview, rep.Verdict)
		require.True(t, rep.FileRisk[0].CoverageIncomplete)
		require.Contains(t, rep.Summary, "coverage incomplete")
		require.NotContains(t, rep.Summary, "downgraded from BLOCK")
	})
}

// TestFlowShowsModelThePackView: every prompt is made from the view a pack is
// rendered from, also the one that asks for the line of a finding.
func TestFlowShowsModelThePackView(t *testing.T) {
	const diff = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1,2 @@\n package a\n+var made = \"%s\"\n"
	view := ChangeViewFromDiff("", fmt.Sprintf(diff, "made-up-value"))
	view.PackView = func() *ChangeView {
		return view.Redacted(fmt.Sprintf(diff, "withheld"), func(_, content string) string { return content })
	}
	var prompts []string
	gen := func(_ context.Context, prompt string, _ int) (string, error) {
		prompts = append(prompts, prompt)
		if len(prompts) > 1 {
			return "2", nil
		}
		return `[{"file":"a.go","snippet":"nothing like it","message":"m","severity":"warning","category":"style"}]`, nil
	}
	report, err := Run(context.Background(), nil, gen, Options{
		DiffResult: diffFromView(view), ChangeView: view, DiffProvided: true, Diff: diff, Rules: testResolver(t), UseLLM: true,
	})
	require.NoError(t, err)
	require.Len(t, prompts, 2)
	require.Contains(t, prompts[1], `2: var made = "withheld"`)
	require.NotContains(t, strings.Join(prompts, "\n"), "made-up-value")
	require.Equal(t, 2, report.Findings[0].Line)
}
