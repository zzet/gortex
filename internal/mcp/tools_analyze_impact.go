package mcp

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	mcp "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphpath"
	"github.com/zzet/gortex/internal/reach"
)

// ---------------------------------------------------------------------------
// analyze kind=impact
// ---------------------------------------------------------------------------
//
// Composite per-symbol change-impact score. Where health_score grades
// code *quality*, impact grades *blast radius* — how much breaks, and
// how hard it is to change safely. Five axes, each normalised to
// 0..100 (higher = more impactful), then combined into one weighted
// composite:
//
//   - centrality  — PageRank over the call graph. A symbol central
//                   nodes depend on carries architectural weight.
//   - reach       — transitive dependent count (precomputed reach
//                   index when available, else direct fan-in).
//   - complexity  — McCabe cyclomatic complexity. Branchy bodies are
//                   harder to change without regressions.
//   - co_change   — git-history logical coupling of the symbol's file.
//                   Strong coupling means a change ripples to files
//                   the import graph never connects.
//   - community   — how many distinct graph communities the symbol's
//                   direct neighbours span. Cross-community symbols
//                   are architectural seams.
//
// The composite is a single ranked number so an agent can ask "what
// are the highest-impact symbols" or "how risky is changing X" with
// one call instead of fusing hotspots + explain_change_impact +
// find_co_changing_symbols by hand.

// Per-axis composite weights. The formula is the user-visible
// contract — named constants so a change is deliberate. Centrality
// and reach dominate: they answer "how much depends on this".
const (
	impactWeightCentrality = 2.5
	impactWeightReach      = 2.5
	impactWeightComplexity = 1.5
	impactWeightCoChange   = 1.5
	impactWeightCommunity  = 1.0
)

// Axis saturation constants — the half-saturation point of each
// 100*x/(x+k) curve, picked so a typical "notable" value lands near
// the 60-75 band rather than pinning the axis at 100.
const (
	impactReachK        = 30.0
	impactComplexityK   = 8.0
	impactCoChangeK     = 2.0
	impactCommunityStep = 25.0 // neighbours spanning 4 communities = 100
)

// impactRow is the per-symbol breakdown returned by analyze impact.
type impactRow struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Kind  string  `json:"kind"`
	File  string  `json:"file"`
	Line  int     `json:"line"`
	Score float64 `json:"score"`
	Risk  string  `json:"risk"`

	// Axes — each a 0..100 impact value.
	Centrality float64 `json:"centrality"`
	Reach      float64 `json:"reach"`
	Complexity float64 `json:"complexity"`
	CoChange   float64 `json:"co_change"`
	Community  float64 `json:"community"`

	// Raw inputs behind the axes, for explainability.
	PageRank                float64 `json:"pagerank"`
	ReachCount              int     `json:"reach_count"`
	ReachLowerBound         bool    `json:"reach_lower_bound,omitempty"`
	InferredCount           int     `json:"inferred_count,omitempty"`
	UnverifiedParameterType bool    `json:"unverified_parameter_type,omitempty"`
	Cyclomatic              int     `json:"cyclomatic"`
	CoChangeFiles           int     `json:"co_change_files"`
	CommunitySpan           int     `json:"community_span"`
	FanIn                   int     `json:"fan_in"`

	// Depth and Target are populated only for a target-scoped call:
	// Target marks the symbol the caller asked about, Depth is the
	// row's distance from it (1..3 dependent tiers). The repo-wide
	// ranking has no target to measure from and omits both.
	Depth                 int    `json:"depth,omitempty"`
	Target                bool   `json:"target,omitempty"`
	ConfidenceLabel       string `json:"confidence_label,omitempty"`
	InferredParameterType bool   `json:"inferred_parameter_type,omitempty"`
}

type impactTargetMember struct {
	depth                 int
	confidenceLabel       string
	inferredParameterType bool
}

// impactTargetScope is the dependency closure behind a target-scoped
// impact call: the seeds the caller named plus every transitive
// dependent the graph knows about, keyed by BFS depth.
type impactTargetScope struct {
	Symbol        string   // resolved target.symbol, when a symbol was named
	File          string   // target.file, when a file was named
	Seeds         []string // depth-0 symbols — always scored
	Members       map[string]impactTargetMember
	ByDepth       map[int]int // depth -> dependent count
	Total         int         // dependents only, i.e. depth >= 1
	InferredCount int         // included in Total, never scored

	// Keep the closure's reasons even when the selected reader cannot
	// serve a published reach record for the ranking.
	Issues diffImpactIssues
}

// impactTargetPayload is the GCX payload for a target-scoped call. The
// closure metadata rides in the encoder header because a caller who
// only sees rows cannot tell a complete blast radius from a bounded
// one.
type impactTargetPayload struct {
	Target *impactTargetScope
	Rows   []impactRow
}

// zeroDependentsCaveat is the wording change impact already uses for an
// empty blast radius. An extraction or resolution gap looks exactly
// like a genuinely leaf symbol, so the two must not be reported
// identically without saying so.
const zeroDependentsCaveat = "zero observed dependents is not proof of zero impact; extraction or resolution gaps may exist"

// impactClosureTimeout bounds the closure walk. It matches the pre-edit
// safety gate's deadline so the same question costs the same whether it
// is asked through change(impact) or analyze(impact).
const impactClosureTimeout = 3 * time.Second

// label names the target for the compact and GCX headers.
func (t *impactTargetScope) label() string {
	switch {
	case t == nil:
		return ""
	case t.Symbol != "":
		return t.Symbol
	default:
		return t.File
	}
}

// summary is the response envelope that tells the caller which
// question was answered — which target, how wide its closure, and
// whether that width is exact or a floor.
func (t *impactTargetScope) summary() map[string]any {
	if t == nil {
		return nil
	}
	out := map[string]any{
		"seeds":          t.Seeds,
		"dependents":     t.Total,
		"inferred_count": t.InferredCount,
		"complete":       !t.Issues.incomplete(),
		"truncated":      t.Issues&diffImpactTruncated != 0,
		"dependents_by_depth": map[string]int{
			"1": t.ByDepth[1], "2": t.ByDepth[2], "3": t.ByDepth[3],
		},
	}
	if t.Symbol != "" {
		out["symbol"] = t.Symbol
	}
	if t.File != "" {
		out["file"] = t.File
	}
	t.Issues.applyLowerBound(out)
	if t.Total == 0 && !t.Issues.incomplete() {
		out["zero_dependents_caveat"] = zeroDependentsCaveat
	}
	return out
}

func (t *impactTargetScope) compactSummary() string {
	if t == nil {
		return ""
	}
	line := fmt.Sprintf("target %s  dependents=%d (d1=%d d2=%d d3=%d)",
		t.label(), t.Total, t.ByDepth[1], t.ByDepth[2], t.ByDepth[3])
	if t.InferredCount > 0 {
		line += fmt.Sprintf("  inferred_count=%d", t.InferredCount)
	}
	switch {
	case t.Issues != 0:
		line += "  " + t.Issues.detail()
	case t.Total == 0:
		line += "  " + zeroDependentsCaveat
	}
	return line
}

// resolveImpactTarget turns the caller's target selector into the
// dependency closure impact must rank. It returns (nil, nil) when no
// selector was passed — the repo-wide ranking keeps its old meaning.
//
// Every failure is a structured error rather than a fallback to that
// repo-wide ranking: a blast-radius question answered with a global
// hotspot list is indistinguishable from a correct answer, and the
// caller has no way to notice their target was dropped.
func (s *Server) resolveImpactTarget(ctx context.Context, symbol, file string) (*impactTargetScope, *mcp.CallToolResult) {
	if symbol == "" && file == "" {
		return nil, nil
	}
	if symbol != "" && file != "" {
		return nil, NewStructuredErrorResult(StructuredError{
			ErrorCode: ErrCodeInvalidArgument,
			Message:   "analyze impact accepts one target selector — symbol or file, not both",
			Data:      map[string]any{"field": "target", "selectors": []string{"symbol", "file"}},
		})
	}
	if s == nil || s.graph == nil {
		return nil, NewStructuredErrorResult(StructuredError{
			ErrorCode: ErrCodeSymbolNotFound,
			Message:   "impact has no graph to resolve the target against",
			Data:      map[string]any{"field": "target"},
		})
	}

	reader := s.readerFor(ctx)
	scope := &impactTargetScope{Members: make(map[string]impactTargetMember)}
	if symbol != "" {
		canonical, ambiguous := s.resolveFacadeSymbolShorthand(ctx, symbol)
		if len(ambiguous) > 0 {
			return nil, NewStructuredErrorResult(StructuredError{
				ErrorCode: ErrCodeInvalidArgument,
				Message:   fmt.Sprintf("impact target %q is ambiguous", symbol),
				Data:      s.withHiddenPlaceholders(ctx, map[string]any{"field": "target.symbol", "symbol": symbol, "candidates": ambiguous}, symbol, ambiguous),
			})
		}
		node := reader.GetNode(canonical)
		if node == nil || !s.nodeInSessionScope(ctx, node) {
			return nil, NewStructuredErrorResult(StructuredError{
				ErrorCode: ErrCodeSymbolNotFound,
				Message:   fmt.Sprintf("impact target %q is not an indexed symbol in this scope", symbol),
				Data:      map[string]any{"field": "target.symbol", "symbol": symbol},
			})
		}
		if reach.IsImpactBinding(node.Kind) {
			return nil, unsupportedBindingImpactResult([]string{node.ID})
		}
		scope.Symbol = node.ID
		scope.Seeds = []string{node.ID}
	} else {
		file = s.graphRelPath(ctx, file)
		scope.File = file
		for _, node := range reader.GetFileNodes(file) {
			if node == nil || !reach.ImpactSeedKind(node.Kind) || !s.nodeInSessionScope(ctx, node) {
				continue
			}
			scope.Seeds = append(scope.Seeds, node.ID)
		}
		sort.Strings(scope.Seeds)
		if len(scope.Seeds) == 0 {
			return nil, NewStructuredErrorResult(StructuredError{
				ErrorCode: ErrCodeFileNotIndexed,
				Message:   fmt.Sprintf("no indexed symbols in %q — impact has no target to score", file),
				Data:      map[string]any{"field": "target.file", "file": file},
			})
		}
	}
	for _, id := range scope.Seeds {
		scope.Members[id] = impactTargetMember{}
	}

	// The closure comes from the analyzer the pre-edit safety gate
	// already uses (change impact), so the two can never disagree about
	// what depends on the target.
	closureCtx, cancel := context.WithTimeout(ctx, impactClosureTimeout)
	defer cancel()
	communities, processes := s.tryImpactAnalysisSnapshots()
	if result := analysis.AnalyzeImpactContext(closureCtx, reader, scope.Seeds, communities, processes); result != nil {
		scope.Issues = impactResultIssues(result)
		scope.Total = result.TotalAffected
		scope.InferredCount = result.InferredCount
		scope.ByDepth = byDepthCounts(result.ByDepth)
		for depth, tier := range result.ByDepth {
			for _, entry := range tier {
				scope.Members[entry.ID] = impactTargetMember{
					depth: depth, confidenceLabel: entry.ConfidenceLabel,
					inferredParameterType: entry.InferredParameterType,
				}
			}
		}
	}
	return scope, nil
}

// handleAnalyzeImpactComposite ranks symbols by composite change
// impact.
//
// Target — target:{symbol} (or target:{file}) switches the call from
// the repo-wide ranking to that symbol's blast radius: the target
// itself at depth 0 plus its transitive dependents at depths 1..3,
// ranked by composite score, then unscored inferred signatures by
// depth and ID. The target row is always present and
// always first; the response carries the closure width and whether it
// is exact. An unresolvable target is a structured error, never a
// silent fallback to the repo-wide ranking.
//
// Filters (applied to the dependents, never to the target):
//   - ids         — comma-separated symbol IDs; score only these
//     (a fixed symbol set, no closure walk).
//   - path_prefix — keep only symbols whose file path starts here.
//   - kinds       — comma-separated (default function,method); "all"
//     keeps every non-binding kind.
//   - min_score / max_score — composite-score band filter.
//   - limit       — cap rows (default 100); total reports the
//     pre-truncation count.
func (s *Server) handleAnalyzeImpactComposite(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args := req.GetArguments()
	pathPrefix := s.normalizeGraphPathPrefix(ctx, strings.TrimSpace(stringArg(args, "path_prefix")))
	idFilter := splitIDSet(args["ids"])
	if len(idFilter) > 0 {
		norm := make(map[string]struct{}, len(idFilter))
		for id := range idFilter {
			norm[s.resolveSymbolID(ctx, id)] = struct{}{}
		}
		idFilter = norm
	}
	limit := intArg(args, "limit", 100)
	minScore := -1.0
	if v, ok := args["min_score"].(float64); ok {
		minScore = v
	}
	maxScore := -1.0
	if v, ok := args["max_score"].(float64); ok {
		maxScore = v
	}

	// The facade lowers target:{symbol} to id and target:{file} to path.
	target, targetErr := s.resolveImpactTarget(ctx,
		strings.TrimSpace(stringArg(args, "id")),
		strings.TrimSpace(stringArg(args, "path")))
	if targetErr != nil {
		return targetErr, nil
	}

	allowedKinds := map[graph.NodeKind]struct{}{
		graph.KindFunction: {},
		graph.KindMethod:   {},
	}
	if target != nil {
		// A blast radius is not a function-and-method question: a
		// dependent type, field, or constant breaks just as loudly.
		allowedKinds = parseAnalyzeKindsFilter("all")
	}
	if k := strings.TrimSpace(stringArg(args, "kinds")); k != "" {
		allowedKinds = parseAnalyzeKindsFilter(k)
	}

	// Legacy analyze historically starts the co-change mine lazily. The compact
	// read-only adapter fixes refresh_cochange=false, so it consumes only the
	// daemon-prewarmed cache and cannot cause durable EdgeCoChange writes.
	if requestBoolDefault(req, "refresh_cochange", true) {
		s.ensureCoChange()
	}

	pr := s.getPageRank()
	maxPR := 0.0
	if pr != nil {
		maxPR = pr.Max
	}
	nodeToComm := map[string]string{}
	if c := s.getCommunities(); c != nil && c.NodeToComm != nil {
		nodeToComm = c.NodeToComm
	}

	// Build the candidate id set up front so both the fan-in
	// aggregator and the per-edge community walk stay bounded by
	// the kinds / path / ids the caller actually asked for. Without
	// this, the analyzer paid for an unfiltered AllEdges()
	// materialisation per call -- ~500k edges over cgo on the gortex
	// workspace, the bulk of the wall-clock cost on a disk backend.
	reader := s.readerFor(ctx)
	all := reader.AllNodes()
	// A neighbour can be outside the ranking's ID, kind or session scope.
	// Capture its kind from the existing batch, before narrowing candidates.
	bindings := make(map[string]bool)
	for _, n := range all {
		if n != nil && reach.IsImpactBinding(n.Kind) {
			bindings[n.ID] = true
		}
	}
	scoped := s.scopeNodes(ctx, all)
	var unsupported []string
	var candidateIDs []string
	var inferred []*graph.Node
	candidateSet := make(map[string]struct{})
	for _, n := range scoped {
		if n == nil {
			continue
		}
		if bindings[n.ID] {
			if _, named := idFilter[n.ID]; named && target == nil {
				unsupported = append(unsupported, n.ID)
			}
			continue
		}
		var member impactTargetMember
		if target != nil {
			var inClosure bool
			if member, inClosure = target.Members[n.ID]; !inClosure {
				continue
			}
		}
		// The named target is always scored. The filters below narrow the
		// dependents around it; none of them may drop the symbol the
		// question is about.
		if target == nil || member.depth != 0 {
			if allowedKinds != nil {
				if _, ok := allowedKinds[n.Kind]; !ok {
					continue
				}
			}
			if !graphpath.HasPrefix(n.FilePath, pathPrefix) {
				continue
			}
			if len(idFilter) > 0 {
				if _, ok := idFilter[n.ID]; !ok {
					continue
				}
			}
		}
		// An inferred signature is a display row, not a scored candidate.
		// Never read its neighbors or satisfy a score filter with a fake zero.
		if member.inferredParameterType {
			if minScore < 0 && maxScore < 0 {
				inferred = append(inferred, n)
			}
			continue
		}
		candidateIDs = append(candidateIDs, n.ID)
		candidateSet[n.ID] = struct{}{}
	}

	if len(unsupported) > 0 {
		sort.Strings(unsupported)
		return unsupportedBindingImpactResult(unsupported), nil
	}

	repos := make([]string, 0, 1)
	for _, n := range scoped {
		if n == nil {
			continue
		}
		if n.RepoPrefix == "" {
			repos = nil // a node of no repository can be reached from any
			break
		}
		if !slices.Contains(repos, n.RepoPrefix) {
			repos = append(repos, n.RepoPrefix)
		}
	}
	// Only the selected, unfiltered base store can consume its published
	// records. Never bypass a contract mask, projection or routed view.
	base, _ := reader.(graph.Store)
	if OverlayViewFromContext(ctx) != nil || requestViewFromContext(ctx).routed() {
		base = nil
	}
	parked := reach.RelationsParked(reader, repos)
	fanIn, neighborComms, partial, err := impactRankingNeighbors(ctx, reader, candidateIDs, candidateSet, bindings, nodeToComm, target != nil)
	if err != nil {
		return mcp.NewToolResultError("reading impact neighbors: " + err.Error()), nil
	}
	// The neighbors come from reader itself, so this covers a masked or layered
	// view too, which has no published records to report it.
	relationsPending := target != nil && target.Issues&diffImpactPending != 0 || parked || reach.RelationsParked(reader, repos)
	rows := make([]impactRow, 0, len(candidateIDs)+len(inferred))
	for _, n := range scoped {
		if n == nil {
			continue
		}
		if _, ok := candidateSet[n.ID]; !ok {
			continue
		}

		prVal := pr.ScoreOf(n.ID)
		centrality := 0.0
		if maxPR > 0 {
			centrality = 100 * prVal / maxPR
		}

		// Reach: consume an already-published transitive set when available,
		// otherwise direct fan-in is the depth-1 proxy. This must be cache-only:
		// invoking lazy BFS once per candidate turns a ranking call into an
		// accidental eager all-symbol reach build.
		reachCount := fanIn[n.ID]
		reachLowerBound := partial
		var inferredCount int
		var unverified bool
		if base != nil {
			d1, d2, d3, hit, status := reach.LookupCached(base, n.ID)
			if hit {
				reachCount = max(reachCount, len(d1)+len(d2)+len(d3))
				inferredCount = status.InferredCount()
				unverified = inferredCount > 0 || status.AmbiguousOwner
			}
			// A failed cache read is not evidence of a small reach set.
			reachLowerBound = reachLowerBound || status.Truncated || status.Pending
			relationsPending = relationsPending || status.Pending
		}
		reachScore := saturate(float64(reachCount), impactReachK)

		cyc := cyclomaticOf(n)
		complexityScore := saturate(float64(cyc-1), impactComplexityK)

		var ccSum float64
		ccFiles := 0
		for _, sc := range s.coChangeScores(n.FilePath) {
			ccSum += sc
			ccFiles++
		}
		coChangeScore := saturate(ccSum, impactCoChangeK)

		span := len(neighborComms[n.ID])
		communityScore := math.Min(100, float64(span)*impactCommunityStep)

		composite := (centrality*impactWeightCentrality +
			reachScore*impactWeightReach +
			complexityScore*impactWeightComplexity +
			coChangeScore*impactWeightCoChange +
			communityScore*impactWeightCommunity) /
			(impactWeightCentrality + impactWeightReach + impactWeightComplexity +
				impactWeightCoChange + impactWeightCommunity)

		row := impactRow{
			ID:                      n.ID,
			Name:                    n.Name,
			Kind:                    string(n.Kind),
			File:                    n.FilePath,
			Line:                    n.StartLine,
			Score:                   roundTo(composite, 2),
			Risk:                    impactRisk(composite),
			Centrality:              roundTo(centrality, 2),
			Reach:                   roundTo(reachScore, 2),
			Complexity:              roundTo(complexityScore, 2),
			CoChange:                roundTo(coChangeScore, 2),
			Community:               roundTo(communityScore, 2),
			PageRank:                prVal,
			ReachCount:              reachCount,
			ReachLowerBound:         reachLowerBound,
			InferredCount:           inferredCount,
			UnverifiedParameterType: unverified,
			Cyclomatic:              cyc,
			CoChangeFiles:           ccFiles,
			CommunitySpan:           span,
			FanIn:                   fanIn[n.ID],
		}
		if target != nil {
			member := target.Members[n.ID]
			row.Depth = member.depth
			row.ConfidenceLabel = member.confidenceLabel
			row.Target = row.Depth == 0
			if row.Target {
				row.ReachLowerBound = row.ReachLowerBound || target.Issues.lowerBound()
				// A multi-seed closure cannot attribute its count to each seed.
				if len(target.Seeds) == 1 {
					row.InferredCount = target.InferredCount
					row.UnverifiedParameterType = target.Issues&diffImpactUnverifiedParameterType != 0
				}
			}
		}
		if row.ReachLowerBound && row.Risk == "LOW" {
			row.Risk = "MEDIUM"
		}
		if !row.Target {
			if minScore >= 0 && row.Score < minScore {
				continue
			}
			if maxScore >= 0 && row.Score > maxScore {
				continue
			}
		}
		rows = append(rows, row)
	}

	// Rank by composite descending — the highest-impact symbols, the
	// ones to change with the most care, surface first.
	sort.Slice(rows, func(i, j int) bool {
		// A target leads its own blast radius; its dependents follow by
		// composite score.
		if rows[i].Target != rows[j].Target {
			return rows[i].Target
		}
		if rows[i].Score != rows[j].Score {
			return rows[i].Score > rows[j].Score
		}
		if rows[i].File != rows[j].File {
			return rows[i].File < rows[j].File
		}
		return rows[i].ID < rows[j].ID
	})

	if len(inferred) > 0 {
		sort.Slice(inferred, func(i, j int) bool {
			a, b := inferred[i].ID, inferred[j].ID
			if da, db := target.Members[a].depth, target.Members[b].depth; da != db {
				return da < db
			}
			return a < b
		})
		for _, n := range inferred {
			member := target.Members[n.ID]
			rows = append(rows, impactRow{
				ID: n.ID, Name: n.Name, Kind: string(n.Kind), File: n.FilePath, Line: n.StartLine,
				Risk: "UNKNOWN", Depth: member.depth, ConfidenceLabel: member.confidenceLabel,
				InferredParameterType: true,
			})
		}
	}

	if relationsPending {
		reach.MarkParkedRead(ctx) // the ranking's cached reads carry no context
	}
	total := len(rows)
	truncated := false
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
		truncated = true
	}

	if s.isGCX(ctx, req) {
		if target != nil {
			return s.gcxResponseWithBudget(req)(encodeAnalyze("impact.target",
				impactTargetPayload{Target: target, Rows: rows}))
		}
		return s.gcxResponseWithBudget(req)(encodeAnalyze("impact", rows))
	}
	if isCompact(req) {
		var b strings.Builder
		if target != nil {
			fmt.Fprintln(&b, target.compactSummary())
		}
		for _, r := range rows {
			if target != nil {
				fmt.Fprintf(&b, "d%d ", r.Depth)
			}
			if r.InferredParameterType {
				fmt.Fprintf(&b, "%s  %s:%d  %s (parameter type; callers not followed)\n", r.ConfidenceLabel, r.File, r.Line, r.ID)
				continue
			}
			fmt.Fprintf(&b, "%-8s %6.2f  %s:%d  %s", r.Risk, r.Score, r.File, r.Line, r.ID)
			if r.UnverifiedParameterType {
				fmt.Fprintf(&b, "  unverified_parameter_type inferred_count=%d", r.InferredCount)
			}
			b.WriteByte('\n')
		}
		if len(rows) == 0 {
			b.WriteString("no symbols scored\n")
		}
		if relationsPending {
			b.WriteString("pending: relations of recent edits are still being resolved; reach counts are lower bounds\n")
		}
		return mcp.NewToolResultText(b.String()), nil
	}

	resp := map[string]any{
		"symbols":   rows,
		"total":     total,
		"truncated": truncated,
		"weights": map[string]float64{
			"centrality": impactWeightCentrality,
			"reach":      impactWeightReach,
			"complexity": impactWeightComplexity,
			"co_change":  impactWeightCoChange,
			"community":  impactWeightCommunity,
		},
	}
	if relationsPending {
		resp["pending"] = true
	}
	if target != nil {
		resp["scope"] = "target_closure"
		resp["target"] = target.summary()
	}
	if truncated {
		resp["limit"] = limit
	}
	return s.respondJSONOrTOON(ctx, req, resp)
}

// impactRankingNeighbors folds distinct callers into the existing community
// edge pass. Generic fan counts cannot distinguish a binding source. Do not
// launch a reach lookup or a kind query per ranked candidate.
func impactRankingNeighbors(ctx context.Context, reader graph.Reader, ids []string, candidates map[string]struct{}, bindings map[string]bool, communities map[string]string, targeted bool) (map[string]int, map[string]map[string]struct{}, bool, error) {
	fanIn := make(map[string]int)
	spans := make(map[string]map[string]struct{})
	addCommunity := func(id, neighbor string) {
		comm := communities[neighbor]
		if comm == "" {
			return
		}
		if spans[id] == nil {
			spans[id] = make(map[string]struct{})
		}
		spans[id][comm] = struct{}{}
	}
	seen := make(map[[2]string]struct{})
	visit := func(e *graph.Edge) {
		if e == nil || e.From == "" || e.From == e.To || bindings[e.From] || bindings[e.To] {
			return
		}
		if _, ok := candidates[e.To]; ok {
			pair := [2]string{e.From, e.To}
			if _, duplicate := seen[pair]; !duplicate {
				seen[pair] = struct{}{}
				fanIn[e.To]++
				addCommunity(e.To, e.From)
			}
		}
		if _, ok := candidates[e.From]; ok {
			addCommunity(e.From, e.To)
		}
	}
	partial := false
	if len(ids) == 0 {
		return fanIn, spans, false, ctx.Err()
	}
	if targeted {
		// A target closure needs only the two directions of its own
		// adjacency, not every call and reference in the repository.
		for _, outgoing := range []bool{false, true} {
			batch, err := graph.ReadImpactEdges(ctx, reader, ids, graph.ImpactEdgeQuery{
				Outgoing: outgoing, Limit: analysis.ImpactNeighborLimit, ScanLimit: analysis.ImpactNeighborLimit,
				Accept: func(k graph.EdgeKind) bool { return k == graph.EdgeCalls || k == graph.EdgeReferences },
			})
			if err != nil {
				return nil, nil, false, err
			}
			partial = partial || batch.Truncated
			for _, edges := range batch.Rows {
				for _, e := range edges {
					visit(e)
				}
			}
		}
	} else {
		for _, kind := range []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences} {
			for e := range reader.EdgesByKind(kind) {
				if err := ctx.Err(); err != nil {
					return nil, nil, false, err
				}
				visit(e)
			}
		}
	}
	return fanIn, spans, partial, ctx.Err()
}

// saturate maps a non-negative raw value onto 0..100 with a
// half-saturation point of k: x==k yields 50, x==3k yields 75.
func saturate(x, k float64) float64 {
	if x <= 0 || k <= 0 {
		return 0
	}
	return 100 * x / (x + k)
}

// impactRisk buckets a composite score into a coarse risk label.
func impactRisk(score float64) string {
	switch {
	case score >= 75:
		return "CRITICAL"
	case score >= 55:
		return "HIGH"
	case score >= 35:
		return "MEDIUM"
	default:
		return "LOW"
	}
}

// cyclomaticOf reads the McCabe complexity stamped on a function node
// by the language extractors. The extractors only stamp values above
// 1, so an absent key means the canonical "no branches" score of 1.
func cyclomaticOf(n *graph.Node) int {
	if n == nil || n.Meta == nil {
		return 1
	}
	switch v := n.Meta["complexity"].(type) {
	case int:
		if v > 0 {
			return v
		}
	case int64:
		if v > 0 {
			return int(v)
		}
	case float64:
		if v > 0 {
			return int(v)
		}
	}
	return 1
}

// splitIDSet parses a symbol-ID list into a set, accepting every encoding the
// public surface produces (see splitSymbolIDField). Unlike parseCSVSet it
// preserves case — symbol IDs are case-sensitive.
func splitIDSet(in any) map[string]struct{} {
	out := map[string]struct{}{}
	for _, id := range splitSymbolIDField(in) {
		out[id] = struct{}{}
	}
	return out
}
