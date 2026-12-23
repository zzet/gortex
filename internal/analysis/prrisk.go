package analysis

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

// PRRiskInput is the forge-agnostic input to ScorePRRisk: the already-mapped
// set of changed symbol IDs plus the changed file paths, with optional
// pre-computed community/process context. The scorer never reaches a forge —
// callers map a diff to symbols first (e.g. via MapGitDiff) and hand the
// result in here.
type PRRiskInput struct {
	// Mapped names and kinds take precedence over a later graph lookup:
	// additions and deletions may not be present in the selected reader.
	ChangedSymbols []ChangedSymbol
	SymbolIDs      []string
	ChangedFiles   []string
	IncludeBlast   bool
	NodeToComm     map[string]string
	Communities    *CommunityResult
	Processes      *ProcessResult
}

// PRRiskFactor is one scored axis of the composite, carrying a short
// human-readable reason. The ordered slice of factors doubles as the
// review-priority list a reviewer should work top-down.
type PRRiskFactor struct {
	Axis   string  `json:"axis"`
	Score  float64 `json:"score"`
	Reason string  `json:"reason"`
}

// PRRiskResult is the output of ScorePRRisk: a 0-100 composite with a coarse
// RiskLevel, the per-axis factors (sorted highest-first), and the supporting
// observed counts, including unscored parameter-type inferences.
type PRRiskResult struct {
	Score                   float64        `json:"score"`
	Risk                    RiskLevel      `json:"risk"`
	Factors                 []PRRiskFactor `json:"factors"`
	TotalAffected           int            `json:"total_affected"`
	InferredCount           int            `json:"inferred_count,omitempty"`
	UncoveredSymbols        int            `json:"uncovered_symbols"`
	CommunitySpan           int            `json:"community_span"`
	SecurityHits            []string       `json:"security_hits"`
	Incomplete              bool           `json:"incomplete,omitempty"`
	UnverifiedParameterType bool           `json:"unverified_parameter_type,omitempty"`

	// Projections for the PR file and conflict tools, from the same structural
	// inputs as the score. They never enter a privacy-safe receipt.
	CommunityIDs []string `json:"-"`
	Blast        *PRBlast `json:"-"`
}

// PRBlast contains one-hop evidence for grouping a PR by caller and test file.
type PRBlast struct {
	CallersByFile map[string]map[string]bool
	TestIDs       []string
}

// prRisk axis weights. Centrality-like axes (blast-radius flow and the raw
// caller fan-in) carry the most weight; coverage and security are mid-weight
// review-priority signals; the community-span axis is the lightest, mirroring
// the composite-impact weighting convention.
const (
	prWeightFlow      = 2.5
	prWeightCallers   = 2.5
	prWeightCoverage  = 1.5
	prWeightSecurity  = 1.5
	prWeightCommunity = 1.0
)

// prRisk half-saturation points. Each raw count is mapped onto 0..100 with
// prSaturate, where the named constant is the value that yields 50.
const (
	prFlowK   = 12.0
	prCallerK = 8.0
	prCommK   = 3.0
)

// securityFloor is the minimum composite a PR with any security-keyword hit
// is held to — the HIGH threshold, so a security-sensitive change always
// reaches a reviewer regardless of its blast radius.
const securityFloor = 55.0

// securityKeywords is the curated set matched against changed file paths and
// changed symbol names. A hit on any of these is a strong "a human must look
// here" signal independent of blast radius — auth/crypto/secret-handling code
// is where a subtle change does the most damage.
var securityKeywords = []string{
	"auth",
	"login",
	"password",
	"passwd",
	"secret",
	"token",
	"credential",
	"crypto",
	"cipher",
	"encrypt",
	"decrypt",
	"hash",
	"jwt",
	"oauth",
	"session",
	"permission",
	"privilege",
	"sudo",
	"admin",
	"acl",
	"rbac",
	"signature",
	"tls",
	"certificate",
	"keystore",
	"vault",
}

// ScorePRRisk computes a PR-level composite risk score over a set of changed
// symbols. Five 0-100 axes are blended into a weighted normalized composite
// and bucketed into a RiskLevel via the same thresholds the composite-impact
// scorer uses. The ordered Factors slice doubles as a review-priority list.
func ScorePRRisk(g graph.Reader, in PRRiskInput) PRRiskResult {
	return ScorePRRiskContext(context.Background(), g, in)
}

// ScorePRRiskContext bounds all graph reads by the request and the same
// interactive deadline as AnalyzeImpact. Security uses the raw inventory even
// when no structural symbol can be assessed.
func ScorePRRiskContext(ctx context.Context, g graph.Reader, in PRRiskInput) PRRiskResult {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	changes := prChanges(ctx, g, in)
	ids := changes.ids
	result := PRRiskResult{SecurityHits: securityKeywordHits(changes.files, changes.names)}
	if in.IncludeBlast && len(ids) != 0 {
		result.Blast = &PRBlast{CallersByFile: make(map[string]map[string]bool)}
	}

	// Axis (a): blast-radius flow. Only structurally reached dependents
	// feed the total and d=1 counts used in the flow score,
	// floored by the structural assessRisk ladder so a heavily-depended-on
	// change can never read as low-flow.
	impact := &ImpactResult{}
	if len(ids) != 0 {
		impact = AnalyzeImpactContext(ctx, g, ids, in.Communities, in.Processes)
	}
	result.UnverifiedParameterType = impact.UnverifiedParameterType
	result.InferredCount = impact.InferredCount
	d1 := len(impact.ScoredAtDepth(1))
	scored := impact.ScoredTotal()
	flowRaw := float64(scored + d1)
	flowScore := prSaturate(flowRaw, prFlowK)
	if floor := riskFloorScore(impact.Risk); floor > flowScore {
		flowScore = floor
	}

	// Axis (b): community span. A change touching many communities is a
	// cross-cutting change with a wider review surface.
	nodeToComm := in.NodeToComm
	if nodeToComm == nil && in.Communities != nil {
		nodeToComm = in.Communities.NodeToComm
	}
	commSet := make(map[string]bool)
	for _, id := range ids {
		if cid, ok := nodeToComm[id]; ok && cid != "" {
			commSet[cid] = true
		}
	}
	communitySpan := len(commSet)
	communityScore := prSaturate(float64(communitySpan), prCommK)
	result.CommunityIDs = make([]string, 0, communitySpan)
	for id := range commSet {
		result.CommunityIDs = append(result.CommunityIDs, id)
	}
	sort.Strings(result.CommunityIDs)

	// Axis (c): coverage gap. The ratio of changed symbols with NO covering
	// test, found via the EdgeTests inverse walk (a test→symbol edge pointing
	// at the changed symbol). Only code-bearing symbols are counted so a
	// changed import/type-alias does not dilute the ratio.
	direct, directErr := impactDirectInputs(ctx, g, ids, &changes, result.Blast)
	directIncomplete := directErr != nil || direct.Truncated
	covered, uncovered := 0, 0
	for _, id := range ids {
		if !isCodeSymbol(changes.kinds[id]) {
			continue
		}
		if direct.covered[id] {
			covered++
		} else if !directIncomplete {
			// A partial prefix cannot establish absence of a covering test.
			uncovered++
		}
	}
	coverageScore := 0.0
	considered := covered + uncovered
	if considered > 0 {
		coverageScore = 100 * float64(uncovered) / float64(considered)
	}

	// Axis (d): security keyword. A hit on the curated set over file paths or
	// symbol names is a hard "human must review" axis; presence alone scores
	// high so the composite cannot dilute it away.
	hits := result.SecurityHits
	securityScore := 0.0
	if len(hits) > 0 {
		securityScore = 70.0 + prSaturate(float64(len(hits)-1), 2.0)*0.3
		if securityScore > 100 {
			securityScore = 100
		}
	}

	// Axis (e): caller fan-in. The single most-called changed symbol drives
	// this axis — a change to a hub is riskier than the blast-radius average.
	maxFanIn := 0
	for _, fi := range direct.Counts {
		maxFanIn = max(maxFanIn, fi)
	}
	callerScore := prSaturate(float64(maxFanIn), prCallerK)

	// Weighted normalized composite.
	composite := (flowScore*prWeightFlow +
		callerScore*prWeightCallers +
		coverageScore*prWeightCoverage +
		securityScore*prWeightSecurity +
		communityScore*prWeightCommunity) /
		(prWeightFlow + prWeightCallers + prWeightCoverage + prWeightSecurity + prWeightCommunity)

	// Security is a hard "a human must look here" axis: a hit on the curated
	// set floors the composite at HIGH so the weighted blend can never dilute
	// a security-sensitive change down to a low-priority review — the same
	// risk-floor convention the change-impact tool uses for contract boundaries.
	if len(hits) > 0 && composite < securityFloor {
		composite = securityFloor
	}

	flow := flowReason(scored, d1)
	if impact.UnverifiedParameterType {
		if scored == 0 {
			flow = "no scored dependents"
		}
		flow += "; unverified_parameter_type: "
		if impact.InferredCount > 0 {
			flow += strconv.Itoa(impact.InferredCount) + " inferred from parameter types (not scored; callers not followed)"
		} else {
			flow += "unattributed signature evidence"
		}
	}
	if graph.LowerBoundCaveat(impact.Boundaries) {
		flow += "; unresolved dispatch may add callers"
	}
	if impact.Truncated {
		flow += "; impact walk truncated"
	}
	if impact.Pending {
		flow += "; relations of recent edits are still being resolved"
	}
	if impact.LowerBound {
		flow = "lower bound; " + flow
	}
	factors := []PRRiskFactor{
		{Axis: "flow", Score: roundPR(flowScore), Reason: flow},
		{Axis: "callers", Score: roundPR(callerScore), Reason: callerReason(maxFanIn)},
		{Axis: "coverage", Score: roundPR(coverageScore), Reason: coverageReason(uncovered, considered)},
		{Axis: "security", Score: roundPR(securityScore), Reason: securityReason(hits)},
		{Axis: "community", Score: roundPR(communityScore), Reason: communityReason(communitySpan)},
	}
	result.Incomplete = len(ids) == 0 || changes.unresolved || impact.Truncated || impact.LowerBound || directIncomplete
	for i := range factors {
		f := &factors[i]
		switch {
		case f.Axis == "security":
			continue
		case len(ids) == 0:
			f.Reason = "not assessed: no structural symbols in the change"
		case f.Axis == "coverage" && directIncomplete:
			f.Reason = "coverage lookup incomplete"
		case f.Axis == "callers" && directIncomplete:
			f.Reason = "caller lookup incomplete; " + f.Reason
		case changes.unresolved:
			f.Reason = "some changed symbols could not be resolved; " + f.Reason
		}
	}
	// review_priorities — highest axis first; ties broken by axis name so the
	// ordering is deterministic.
	sort.SliceStable(factors, func(i, j int) bool {
		if factors[i].Score != factors[j].Score {
			return factors[i].Score > factors[j].Score
		}
		return factors[i].Axis < factors[j].Axis
	})

	result.Score = roundPR(composite)
	result.Risk = prRiskLevel(composite)
	result.Factors = factors
	result.TotalAffected = impact.TotalAffected
	result.UncoveredSymbols = uncovered
	result.CommunitySpan = communitySpan
	return result
}

// securityKeywordHits returns the distinct curated security keywords that
// appear (case-insensitive) in any changed file path or changed symbol name,
// in curated-set order so the output is stable.
func securityKeywordHits(files []string, names []string) []string {
	hay := make([]string, 0, len(files)+len(names))
	for _, f := range files {
		hay = append(hay, strings.ToLower(f))
	}
	for _, n := range names {
		hay = append(hay, strings.ToLower(n))
	}
	var out []string
	for _, kw := range securityKeywords {
		for _, h := range hay {
			if strings.Contains(h, kw) {
				out = append(out, kw)
				break
			}
		}
	}
	return out
}

type prInventory struct {
	ids        []string
	kinds      map[string]graph.NodeKind
	names      []string
	files      []string
	unresolved bool
}

// prChanges keeps every changed name and path for security, but only one
// copy of each non-binding ID for structural scoring. Resolve ID-only input
// in a single batch rather than rediscovering a node once per axis.
func prChanges(ctx context.Context, g graph.Reader, in PRRiskInput) prInventory {
	count := len(in.ChangedSymbols) + len(in.SymbolIDs)
	out := prInventory{
		ids: make([]string, 0, count), kinds: make(map[string]graph.NodeKind, count),
		names: make([]string, 0, count), files: in.ChangedFiles,
	}
	add := func(id, name, file string, kind graph.NodeKind) {
		if name != "" {
			out.names = append(out.names, name)
		}
		if len(in.ChangedFiles) == 0 && file != "" {
			out.files = append(out.files, file)
		}
		if id == "" {
			out.unresolved = true
			return
		}
		if old, seen := out.kinds[id]; !seen {
			out.ids = append(out.ids, id)
			out.kinds[id] = kind
		} else if old == "" {
			out.kinds[id] = kind
		}
	}
	var lookup []string
	for _, cs := range in.ChangedSymbols {
		add(cs.ID, cs.Name, cs.FilePath, graph.NodeKind(cs.Kind))
		if cs.ID != "" && (cs.Kind == "" || cs.Name == "") {
			lookup = append(lookup, cs.ID)
		}
		if cs.Untracked && !reach.IsImpactBinding(graph.NodeKind(cs.Kind)) {
			out.unresolved = true
		}
	}
	for _, id := range in.SymbolIDs {
		if _, seen := out.kinds[id]; id != "" && !seen {
			out.kinds[id] = ""
			out.ids = append(out.ids, id)
			lookup = append(lookup, id)
		}
	}
	if len(lookup) > 0 {
		nodes, err := graph.GetNodesByIDsContext(ctx, g, lookup)
		out.unresolved = out.unresolved || err != nil
		for _, id := range lookup {
			if n := nodes[id]; n != nil {
				add(id, n.Name, n.FilePath, n.Kind)
				if n.Name != "" {
					continue
				}
			} else if !reach.IsImpactBinding(out.kinds[id]) {
				out.unresolved = true
			}
			// Preserve the security scanner's fallback for unknown names.
			name := id
			if idx := strings.LastIndex(id, "::"); idx >= 0 && idx+2 < len(id) {
				name = id[idx+2:]
			}
			out.names = append(out.names, name)
		}
	}
	seeds := out.ids[:0]
	for _, id := range out.ids {
		if !reach.IsImpactBinding(out.kinds[id]) {
			seeds = append(seeds, id)
		}
	}
	out.ids = seeds
	return out
}

// isCodeSymbol reports whether a node kind is a code-bearing symbol worth
// holding to a coverage standard (function/method/type). Imports, fields, and
// other structural nodes are excluded from the coverage ratio.
func isCodeSymbol(k graph.NodeKind) bool {
	switch k {
	case graph.KindFunction, graph.KindMethod, graph.KindType:
		return true
	default:
		return false
	}
}

// prSaturate maps a non-negative raw value onto 0..100 with a half-saturation
// point of k: x==k yields 50, x==3k yields 75.
func prSaturate(x, k float64) float64 {
	if x <= 0 || k <= 0 {
		return 0
	}
	return 100 * x / (x + k)
}

// riskFloorScore turns a structural RiskLevel into a 0..100 floor so the flow
// axis can never read below what the assessRisk ladder already established.
func riskFloorScore(r RiskLevel) float64 {
	switch r {
	case RiskCritical:
		return 80
	case RiskHigh:
		return 60
	case RiskMedium:
		return 40
	default:
		return 0
	}
}

// prRiskLevel buckets the composite into a RiskLevel using the same
// thresholds as the composite-impact label (>=75 CRITICAL / >=55 HIGH /
// >=35 MEDIUM).
func prRiskLevel(score float64) RiskLevel {
	switch {
	case score >= 75:
		return RiskCritical
	case score >= 55:
		return RiskHigh
	case score >= 35:
		return RiskMedium
	default:
		return RiskLow
	}
}

func flowReason(total, d1 int) string {
	if total == 0 {
		return "no detected dependents"
	}
	return formatCount(d1, "direct dependent", "direct dependents") + ", " +
		formatCount(total, "symbol affected", "symbols affected")
}

func callerReason(maxFanIn int) string {
	if maxFanIn == 0 {
		return "no callers observed on structural symbols"
	}
	return "widest changed symbol has " + formatCount(maxFanIn, "caller", "callers")
}

func coverageReason(uncovered, considered int) string {
	if considered == 0 {
		return "no code symbols to cover"
	}
	if uncovered == 0 {
		return "all assessed code symbols have covering tests"
	}
	return formatCount(uncovered, "changed symbol", "changed symbols") + " with no covering test"
}

func securityReason(hits []string) string {
	if len(hits) == 0 {
		return "no security-sensitive paths or names"
	}
	return "changed path/name matches " + strings.Join(hits, ", ")
}

func communityReason(span int) string {
	return formatCount(span, "known community", "known communities") + " among changed symbols"
}

func formatCount(n int, singular, plural string) string {
	noun := plural
	if n == 1 {
		noun = singular
	}
	return strconv.Itoa(n) + " " + noun
}

// dedupStrings returns the input slice with empty and duplicate entries
// removed, preserving first-seen order.
func dedupStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// roundPR rounds a score to two decimals so the wire payload is stable.
func roundPR(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

// receiptVersion is the on-the-wire schema version of a ReviewReceipt. Bump it
// only on a breaking field change so a consumer can refuse an unknown shape.
const receiptVersion = 1

// receiptSpanSplit is the community-span count at or above which a change is
// considered cross-cutting enough that splitting the PR is the next safe
// action (when nothing more urgent applies).
const receiptSpanSplit = 3

// next_safe_action vocabulary. A small, fixed enum so the receipt carries a
// machine-actionable verdict with no free-form text that could leak context.
const (
	actionAddTests       = "add-tests"
	actionSplitPR        = "split-pr"
	actionReviewSecurity = "review-security"
	actionReviewImpact   = "review-impact"
	actionMergeReady     = "merge-ready"
)

// blocker_reason vocabulary. A fixed enum so the receipt never embeds a path,
// symbol ID, or any caller-supplied free text in the reason — safe to share.
const (
	blockerCIFailure      = "ci-failure"
	blockerCriticalRisk   = "critical-risk"
	blockerBreakingChange = "breaking-change"
)

// ReceiptFactor is the privacy-safe projection of a PRRiskFactor: only the
// axis name and its 0-100 score. The human-readable Reason is deliberately
// dropped — it can mention changed symbol names, which a shared receipt must
// not leak.
type ReceiptFactor struct {
	Axis  string  `json:"axis"`
	Score float64 `json:"score"`
}

// ReviewReceipt is a small, machine-readable projection of a PR-risk result: a
// structured blast-radius summary with a derived next-safe-action and a
// merge-blocker verdict. It carries only counts, tier labels, axis names, and
// a fixed-vocabulary action/reason — never a file path, symbol ID, or email —
// so (especially with scrub) it is safe to share across org boundaries.
type ReviewReceipt struct {
	ReceiptVersion          int             `json:"receipt_version"`
	RiskTier                RiskLevel       `json:"risk_tier"`
	NextSafeAction          string          `json:"next_safe_action"`
	MergeBlocker            bool            `json:"merge_blocker"`
	BlockerReason           string          `json:"blocker_reason"`
	AffectedCount           int             `json:"affected_count"`
	InferredCount           int             `json:"inferred_count,omitempty"`
	UncoveredCount          int             `json:"uncovered_count"`
	CommunitySpan           int             `json:"community_span"`
	SecurityFlagged         bool            `json:"security_flagged"`
	UnverifiedParameterType bool            `json:"unverified_parameter_type,omitempty"`
	TopFactors              []ReceiptFactor `json:"top_factors"`
}

// BuildReviewReceipt projects an already-computed PR-risk result into a small,
// privacy-safe receipt. ci is the normalized CI rollup (NONE / FAILURE /
// PENDING / SUCCESS); blocker reports an out-of-band hard blocker (e.g. a
// broken contract / breaking change the caller detected). merge_blocker is set
// when CI failed, the risk is the top tier, or the caller flagged a breaking
// change. When scrub is true the receipt is additionally sanitized so no
// path-like, "::"-bearing, or email-like value can leak — the counts, tier,
// action, and axis names are always retained.
func BuildReviewReceipt(result PRRiskResult, ci string, blocker bool, scrub bool) ReviewReceipt {
	blocked := false
	reason := ""
	switch {
	case strings.EqualFold(ci, "FAILURE"):
		blocked, reason = true, blockerCIFailure
	case result.Risk == RiskCritical:
		blocked, reason = true, blockerCriticalRisk
	case blocker:
		blocked, reason = true, blockerBreakingChange
	}

	top := make([]ReceiptFactor, 0, len(result.Factors))
	for _, f := range result.Factors {
		top = append(top, ReceiptFactor{Axis: f.Axis, Score: f.Score})
	}

	r := ReviewReceipt{
		ReceiptVersion:          receiptVersion,
		RiskTier:                result.Risk,
		NextSafeAction:          nextSafeAction(result),
		MergeBlocker:            blocked,
		BlockerReason:           reason,
		AffectedCount:           result.TotalAffected,
		InferredCount:           result.InferredCount,
		UncoveredCount:          result.UncoveredSymbols,
		CommunitySpan:           result.CommunitySpan,
		SecurityFlagged:         len(result.SecurityHits) > 0,
		UnverifiedParameterType: result.UnverifiedParameterType,
		TopFactors:              top,
	}

	if scrub {
		scrubReceipt(&r)
	}
	return r
}

// nextSafeAction derives the single most useful next step from a risk result.
// Precedence (most urgent first): uncovered changed symbols → add tests; a
// cross-cutting change → split the PR; a security-sensitive change → route to
// a security reviewer; an incomplete assessment → review impact manually.
func nextSafeAction(r PRRiskResult) string {
	switch {
	case r.UncoveredSymbols > 0:
		return actionAddTests
	case r.CommunitySpan >= receiptSpanSplit:
		return actionSplitPR
	case len(r.SecurityHits) > 0:
		return actionReviewSecurity
	case r.Incomplete:
		return actionReviewImpact
	default:
		return actionMergeReady
	}
}

// scrubReceipt strips any path-like, symbol-ID-like, or email-like value from
// the free-text fields of a receipt so it is safe to share cross-org. The
// numeric counts, the tier label, the merge verdict, the fixed-vocabulary
// action/reason, and the axis names are structurally privacy-safe and are
// retained verbatim; only fields that could ever carry caller context are
// sanitized, defensively, in case a future field is wired in.
func scrubReceipt(r *ReviewReceipt) {
	if leaksContext(r.NextSafeAction) {
		r.NextSafeAction = ""
	}
	if leaksContext(r.BlockerReason) {
		r.BlockerReason = ""
	}
	for i := range r.TopFactors {
		if leaksContext(r.TopFactors[i].Axis) {
			r.TopFactors[i].Axis = ""
		}
	}
}

// leaksContext reports whether a string carries a path-like, symbol-ID-like,
// or email-like value — the three context shapes a shared receipt must not
// expose. It is intentionally conservative: a slash, a "::" symbol-ID
// separator, or an "@" (email) all count as a leak.
func leaksContext(s string) bool {
	return strings.ContainsAny(s, "/\\@") || strings.Contains(s, "::")
}
