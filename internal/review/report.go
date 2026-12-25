package review

import (
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphpath"
	"github.com/zzet/gortex/internal/reach"
)

// CheckState reports whether a deterministic review check executed completely,
// partially, was skipped, or did not apply to the changeset.
type CheckState string

const (
	CheckRan           CheckState = "ran"
	CheckPartial       CheckState = "partial"
	CheckSkipped       CheckState = "skipped"
	CheckNotApplicable CheckState = "not_applicable"
)

// CheckStatus captures the execution state, file counts, and reason for one
// deterministic check lane.
type CheckStatus struct {
	Status       CheckState `json:"status"`
	FilesChecked int        `json:"files_checked,omitempty"`
	FilesSkipped int        `json:"files_skipped,omitempty"`
	Reason       string     `json:"reason,omitempty"`
}

// ReviewChecks records deterministic check execution outcomes for a review.
type ReviewChecks struct {
	Rulepack CheckStatus `json:"rulepack"`
	Impact   CheckStatus `json:"impact"`
}

// ReviewReport is the output of the hybrid review flow: a worst-of verdict over
// the merged deterministic + LLM findings, the per-file risk ranking, a one-line
// summary, and the run statistics. The findings are already line-anchored (the
// relocation phase ran) and deduplicated.
type ReviewReport struct {
	Verdict  Verdict     `json:"verdict"`
	Findings []Finding   `json:"findings"`
	FileRisk []FileRisk  `json:"file_risk"`
	Summary  string      `json:"summary"`
	Stats    ReviewStats `json:"stats"`
	// Depth is the adaptive review depth this changeset was classified into
	// (quick | standard | deep). It gates whether the LLM phase ran.
	Depth string `json:"depth"`
	// Cost is the per-review token + USD accounting. Set only when the
	// review ran through a usage-aware LLM seam (RunWithUsage); nil for
	// the deterministic-only or legacy Run path.
	Cost *CostBreakdown `json:"cost,omitempty"`
	// Checks records whether deterministic rulepack and graph-impact checks
	// ran completely, partially, were skipped, or were not applicable.
	Checks *ReviewChecks `json:"checks,omitempty"`
	// Pack carries the tiered review pack when planReview built it (either for
	// an active LLM phase or because Options.IncludePack was requested).
	Pack *ReviewPack `json:"-"`
}

// FileRisk ranks one changed file by its impact-derived risk tier and the number
// of findings anchored to it. The tier is a blast-radius fact; Affected,
// Symbols, and Uncovered carry the evidence behind it so "CRITICAL" is
// explainable: how many symbols the change can reach, and how much of the
// change has covering tests. A fully covered file (Symbols > 0, Uncovered 0)
// contributes at most REVIEW to the verdict — blast radius alone does not
// block a well-tested change.
type FileRisk struct {
	File     string `json:"file"`
	Risk     string `json:"risk"`
	Findings int    `json:"findings"`
	// Affected is the widest displayed impact among changed symbols. InferredCount
	// is its unscored portion. The caveat covers every change in the file.
	Affected                int  `json:"affected,omitempty"`
	InferredCount           int  `json:"inferred_count,omitempty"`
	UnverifiedParameterType bool `json:"unverified_parameter_type,omitempty"`
	// Symbols counts the changed symbols in this file with impact data;
	// Uncovered counts how many of them have no covering test. A test
	// file's own symbols are never counted as uncovered — they are the
	// coverage. CoverageIncomplete is true when every uncovered changed
	// symbol in the file carries a graph coverage_incomplete caveat (e.g.
	// unresolved callers or weak usage evidence), capping blast-radius
	// escalation at REVIEW rather than BLOCK.
	Symbols            int  `json:"symbols,omitempty"`
	Uncovered          int  `json:"uncovered,omitempty"`
	CoverageIncomplete bool `json:"coverage_incomplete,omitempty"`

	// RiskDriver explains the symbol that determines a HIGH or CRITICAL tier.
	// It need not be the symbol with the widest total reach (Affected above).
	RiskDriver *FileRiskDriver `json:"risk_driver,omitempty"`
	// UncoveredByKind partitions the unlinked changed symbols of a HIGH or
	// CRITICAL file. It uses the same population as Uncovered, which includes
	// non-callable graph nodes and is not a count of untested functions.
	UncoveredByKind map[string]int `json:"uncovered_by_kind,omitempty"`
}

// FileRiskDriver preserves the scored direct and second-hop counts for the
// driving symbol. Affected includes InferredCount for display.
type FileRiskDriver struct {
	ID                      string `json:"id"`
	Kind                    string `json:"kind,omitempty"`
	Line                    int    `json:"line,omitempty"`
	Direct                  int    `json:"direct"`
	SecondHop               int    `json:"second_hop"`
	Affected                int    `json:"affected"`
	InferredCount           int    `json:"inferred_count,omitempty"`
	TestFileCount           int    `json:"test_file_count"`
	LowerBound              bool   `json:"lower_bound,omitempty"`
	Truncated               bool   `json:"truncated,omitempty"`
	UnverifiedParameterType bool   `json:"unverified_parameter_type,omitempty"`
}

// ReviewStats records how the report was assembled: how many findings each
// source contributed and how many LLM candidates were dropped because no exact
// line could be grounded.
type ReviewStats struct {
	Rulepack     int            `json:"rulepack"`      // deterministic rule findings merged in
	LLM          int            `json:"llm"`           // LLM findings that anchored to a line
	Dropped      int            `json:"dropped"`       // LLM candidates dropped (unresolved anchor)
	Total        int            `json:"total"`         // findings in the report after dedup
	BySeverity   map[string]int `json:"by_severity"`   // severity histogram of the report
	Truncated    bool           `json:"truncated"`     // a budget bound dropped some candidates
	LLMRequested bool           `json:"llm_requested"` // the LLM phase was asked to run
	Gate         GateStats      `json:"gate"`          // confidence / severity / category / cap suppression summary
	Depth        string         `json:"depth"`         // adaptive review depth: quick | standard | deep
}

// computeVerdict is the worst-of verdict over the report's findings and per-file
// risk: any error/critical finding (or a critical-risk file) → BLOCK; any
// warning finding (or a high/medium-risk file) → REVIEW; otherwise APPROVE. It
// reuses the FromSeverity / FromRisk adapters so the ladder is never
// re-implemented here.
//
// Coverage tempers the risk side: a file whose changed symbols are all
// test-covered contributes at most REVIEW — blast radius says how far a
// regression could reach, covering tests say how likely it is to land
// unnoticed, and only the combination blocks.
func computeVerdict(findings []Finding, fileRisk []FileRisk) Verdict {
	worst := VerdictApprove
	for _, f := range findings {
		worst = worseVerdict(worst, FromSeverity(f.Severity))
	}
	for _, fr := range fileRisk {
		v := FromRisk(analysis.RiskLevel(fr.Risk))
		if fr.Symbols > 0 && (fr.Uncovered == 0 || fr.CoverageIncomplete) && verdictRank(v) > verdictRank(VerdictReview) {
			v = VerdictReview
		}
		worst = worseVerdict(worst, v)
	}
	return worst
}

// verdictRank orders the verdicts so "worst-of" is a max over the rank.
func verdictRank(v Verdict) int {
	switch v {
	case VerdictBlock:
		return 2
	case VerdictReview:
		return 1
	default:
		return 0
	}
}

// worseVerdict returns the more severe of two verdicts.
func worseVerdict(a, b Verdict) Verdict {
	if verdictRank(b) > verdictRank(a) {
		return b
	}
	return a
}

// rankFileRisk derives the per-file risk ranking from the impact analysis and the
// findings anchored to each changed file. A file's risk tier is the impact tier
// of the worst changed symbol it contains; with no impact data it falls back to a
// finding-count heuristic via the same assessRisk ladder. The result is sorted
// worst-first, then by file for determinism.
//
// repoPrefix normalizes the two path vocabularies onto one key: changed-symbol
// paths come from graph nodes, which multi-repo daemons key as "<prefix>/<rel>",
// while findings and the diff's changed files are repo-relative. Without
// stripping the prefix off the graph-keyed side every file would surface twice —
// once with its real impact tier and once as a LOW diff-only row. The strip is
// applied per domain, never to every input: see the normalizers below.
//
// coverageKnown gates the coverage evidence: when the graph indexes no test
// symbols at all, "no covering test" is blindness, not a finding — the rows
// then carry no untested counts and the verdict keeps the conservative
// ladder. Test files are exempt from the coverage debt for the same reason:
// a test function needs no test of its own, so counting one as missing is a
// demand that can never be met.
func rankFileRisk(diff *analysis.DiffResult, impact map[string]*analysis.ImpactResult, findings []Finding, repoPrefix string, coverageKnown bool) []FileRisk {
	return rankFileRiskWithGraph(nil, diff, impact, findings, repoPrefix, coverageKnown)
}

func rankFileRiskWithGraph(g graph.ZeroEdgeReader, diff *analysis.DiffResult, impact map[string]*analysis.ImpactResult, findings []Finding, repoPrefix string, coverageKnown bool) []FileRisk {
	// Two vocabularies reach this function and they overlap, so each input is
	// normalized by its own domain instead of through one shared strip.
	// ChangedSymbol.FilePath is a graph node key; findings and ChangedFiles are
	// already repo-relative. Stripping the prefix off a repo-relative path that
	// legitimately begins with the prefix name rewrites it onto a different
	// file — `repo-a/pkg/widget.go` becomes `pkg/widget.go` — and attributes the
	// risk to that unchanged shadow.
	fromGraphKey := func(file string) string {
		// Normalize to the '/' comparison form BEFORE removing the prefix.
		// A Windows graph key is "repo-a/repo-a\widget.go" (one '/' after the
		// repo prefix, native separators below it), so a '/'-joined prefix
		// only matches once the whole key is normalized: without it the row
		// keeps its prefix while the repo-relative side produces a second
		// row for the same file. cleanPath already returns the '/' spelling;
		// graphpath.Norm keeps that guarantee local to this strip.
		file = graphpath.Norm(cleanPath(file))
		if repoPrefix != "" {
			file = strings.TrimPrefix(file, repoPrefix+"/")
		}
		return file
	}
	// Both domains leave here in the documented repo-relative '/' spelling —
	// the one the rule globs, the risk rows and the forge comment API speak.
	fromRepoRel := func(file string) string { return graphpath.Norm(cleanPath(file)) }

	byFile := map[string]string{}
	findingCount := map[string]int{}
	type coverage struct {
		affected            int
		inferred            int
		unverified          bool
		symbols             int
		uncovered           int
		uncoveredIncomplete int
		driver              *FileRiskDriver
		uncoveredByKind     map[string]int
	}
	coverByFile := map[string]*coverage{}

	for _, f := range findings {
		if f.File != "" {
			findingCount[fromRepoRel(f.File)]++
		}
	}

	if diff != nil {
		seen := make(map[string]bool)
		for _, cs := range diff.ChangedSymbols {
			file := fromGraphKey(cs.FilePath)
			if file == "" {
				continue
			}
			if reach.IsImpactBinding(graph.NodeKind(cs.Kind)) {
				// Keep the file even when a binding is its only inventory row.
				if _, ok := byFile[file]; !ok {
					byFile[file] = ""
				}
				continue
			}
			if cs.ID != "" {
				if seen[cs.ID] {
					continue
				}
				seen[cs.ID] = true
			}
			risk := string(analysis.RiskLow)
			if impact != nil {
				ir := impact[cs.ID]
				if ir != nil && ir.Risk != "" {
					risk = string(ir.Risk)
				}
				// Blast-radius evidence (how far the worst changed symbol
				// reaches) is a graph fact and always recorded. Coverage
				// evidence is recorded only when the graph indexes tests
				// at all — an index that excludes test files must not
				// read as "untested".
				cov := coverByFile[file]
				if cov == nil {
					cov = &coverage{}
					coverByFile[file] = cov
				}
				if ir != nil {
					cov.unverified = cov.unverified || ir.UnverifiedParameterType
					if ir.TotalAffected > cov.affected || (ir.TotalAffected == cov.affected && ir.InferredCount < cov.inferred) {
						cov.affected, cov.inferred = ir.TotalAffected, ir.InferredCount
					}
				}
				if rank := riskRank(risk); ir != nil && rank >= riskRank(string(analysis.RiskHigh)) {
					driver := FileRiskDriver{
						ID: cs.ID, Kind: cs.Kind, Line: cs.Line,
						Direct: len(ir.ScoredAtDepth(1)), SecondHop: len(ir.ScoredAtDepth(2)),
						Affected: ir.TotalAffected, InferredCount: ir.InferredCount, TestFileCount: len(ir.TestFiles),
						LowerBound: ir.LowerBound, Truncated: ir.Truncated,
						UnverifiedParameterType: ir.UnverifiedParameterType,
					}
					priorRank := riskRank(byFile[file])
					if cov.driver == nil || rank > priorRank ||
						(rank == priorRank && strongerRiskDriver(driver, *cov.driver)) {
						cov.driver = &driver
					}
				}
				if coverageKnown {
					cov.symbols++
					// A test file's own symbols need no covering test of
					// their own, so "uncovered" is unsatisfiable for them:
					// every changeset touching tests pinned those files at
					// CRITICAL forever and blocked the branch with nothing
					// actionable to fix. The detectors already exclude test
					// files; the risk ranking now agrees. The row keeps its
					// blast-radius tier — only the coverage debt is dropped.
					if !analysis.IsTestFile(file) && (ir == nil || len(ir.TestFiles) == 0) {
						cov.uncovered++
						if g != nil && cs.ID != "" && graph.ClassifyZeroEdge(g, cs.ID) == graph.ZeroEdgeCoverageIncomplete {
							cov.uncoveredIncomplete++
						}
						if cov.uncoveredByKind == nil {
							cov.uncoveredByKind = make(map[string]int)
						}
						kind := cs.Kind
						if kind == "" {
							kind = "unknown"
						}
						cov.uncoveredByKind[kind]++
					}
				}
			}
			byFile[file] = worseRisk(byFile[file], risk)
		}
		for _, file := range diff.ChangedFiles {
			file = fromRepoRel(file)
			if file == "" {
				continue
			}
			if _, ok := byFile[file]; !ok {
				byFile[file] = ""
			}
		}
	}

	// Files that carry findings but no diff/impact entry still get a row.
	for file := range findingCount {
		if _, ok := byFile[file]; !ok {
			byFile[file] = ""
		}
	}

	rows := make([]FileRisk, 0, len(byFile))
	for file, risk := range byFile {
		if risk == "" {
			risk = string(riskFromFindingCount(findingCount[file]))
		}
		row := FileRisk{File: file, Risk: risk, Findings: findingCount[file]}
		if cov := coverByFile[file]; cov != nil {
			row.Affected = cov.affected
			row.InferredCount = cov.inferred
			row.UnverifiedParameterType = cov.unverified
			row.Symbols = cov.symbols
			row.Uncovered = cov.uncovered
			row.CoverageIncomplete = cov.uncovered > 0 && cov.uncoveredIncomplete == cov.uncovered
			row.RiskDriver = cov.driver
			if riskRank(risk) >= riskRank(string(analysis.RiskHigh)) {
				row.UncoveredByKind = cov.uncoveredByKind
			}
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		ri, rj := riskRank(rows[i].Risk), riskRank(rows[j].Risk)
		if ri != rj {
			return ri > rj
		}
		return rows[i].File < rows[j].File
	})
	return rows
}

// Between equally rated symbols, prefer the larger near-hop impact and use ID
// order as the final tie-breaker. This selects evidence without re-scoring it.
func strongerRiskDriver(a, b FileRiskDriver) bool {
	if a.Direct != b.Direct {
		return a.Direct > b.Direct
	}
	if a.SecondHop != b.SecondHop {
		return a.SecondHop > b.SecondHop
	}
	if x, y := a.Affected-a.InferredCount, b.Affected-b.InferredCount; x != y {
		return x > y
	}
	return a.ID < b.ID
}

// riskFromFindingCount maps the number of findings anchored to a file onto the
// impact-risk ladder so a file with no graph impact still ranks by how much the
// review flagged in it.
func riskFromFindingCount(n int) analysis.RiskLevel {
	switch {
	case n >= 5:
		return analysis.RiskHigh
	case n >= 2:
		return analysis.RiskMedium
	case n >= 1:
		return analysis.RiskLow
	default:
		return analysis.RiskLow
	}
}

func riskRank(r string) int {
	switch analysis.RiskLevel(r) {
	case analysis.RiskCritical:
		return 3
	case analysis.RiskHigh:
		return 2
	case analysis.RiskMedium:
		return 1
	default:
		return 0
	}
}

func worseRisk(a, b string) string {
	if riskRank(b) > riskRank(a) {
		return b
	}
	return a
}
