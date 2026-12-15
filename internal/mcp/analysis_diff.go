package mcp

import (
	"context"
	"sort"
	"time"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
)

// analysisMembershipsForNodes reuses current full views, but never hydrates them.
// Returned partial views are local to this request and must not be installed.
func (s *Server) analysisMembershipsForNodes(ctx context.Context, nodeIDs []string) (*analysis.CommunityResult, *analysis.ProcessResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	s.analysisMu.RLock()
	var communities *analysis.CommunityResult
	var processes *analysis.ProcessResult
	if s.analysisSnapshotCurrentLocked() {
		communities, processes = s.communities, s.processes
	}
	s.analysisMu.RUnlock()
	if communities != nil && processes != nil {
		return communities, processes, nil
	}
	query, header, ok := s.activeAnalysisQuery()
	if !ok {
		return communities, processes, nil
	}
	needCommunities, needProcesses := communities == nil, processes == nil
	if needCommunities {
		communities = &analysis.CommunityResult{NodeToComm: make(map[string]string)}
	}
	if needProcesses {
		processes = &analysis.ProcessResult{NodeToProcs: make(map[string][]string)}
	}
	ids := dedupeStrings(nodeIDs)
	for start := 0; start < len(ids); start += analysisGenerationQueryMax {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		end := min(start+analysisGenerationQueryMax, len(ids))
		rows, err := query.AnalysisMembershipsContext(ctx, header.GenerationID, ids[start:end])
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			s.logAnalysisMaterializationError("memberships", err)
			// Optional enrichments retain the old unavailable-on-read-error path.
			if needCommunities {
				communities = nil
			}
			if needProcesses {
				processes = nil
			}
			return communities, processes, nil
		}
		for _, row := range rows {
			if needCommunities && row.CommunityID != "" {
				communities.NodeToComm[row.NodeID] = row.CommunityID
			}
			if needProcesses && row.ProcessID != "" {
				processes.NodeToProcs[row.NodeID] = append(processes.NodeToProcs[row.NodeID], row.ProcessID)
			}
		}
	}
	// Every batch was read: rows that arrived before a cancel or a deadline
	// are complete, so they are returned and the caller decides whether its
	// own caller is still waiting for them.
	// Do not return rows from a generation invalidated during the query.
	_, current, ok := s.activeAnalysisQuery()
	if !ok || current.GenerationID != header.GenerationID {
		return nil, nil, nil
	}
	return communities, processes, nil
}

const (
	// defaultDiffImpactBudget caps total impact-walk time for one diff-based
	// review or detect call so per-file walks cannot multiply past one budget.
	defaultDiffImpactBudget = 3 * time.Second
	// diffImpactSerializeReserve leaves headroom before a caller's request
	// deadline so callers, memberships, and response serialization finish
	// before the outer MCP tool deadline expires.
	diffImpactSerializeReserve = 500 * time.Millisecond
	// riskUnknown labels files or changesets whose impact walk did not run
	// because the shared impact budget was already exhausted — never downgrade
	// them to LOW.
	riskUnknown = "UNKNOWN"
)

// diffImpactBudgetCap returns the per-call cap for shared impact walks,
// falling back to defaultDiffImpactBudget in production.
func (s *Server) diffImpactBudgetCap() time.Duration {
	if s != nil && s.diffImpactBudget > 0 {
		return s.diffImpactBudget
	}
	return defaultDiffImpactBudget
}

// diffImpactPhaseBudget derives one shared impact-walk budget from the request
// deadline minus a serialization reserve, capped at maxBudget. When ctx has no
// deadline, maxBudget is returned unchanged.
func diffImpactPhaseBudget(ctx context.Context, maxBudget time.Duration) time.Duration {
	if maxBudget <= 0 {
		return 0
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return maxBudget
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0
	}
	reserve := min(diffImpactSerializeReserve, remaining/4)
	budget := remaining - reserve
	if budget <= 0 {
		return 0
	}
	return min(budget, maxBudget)
}

// withDiffImpactBudget derives one deadline-bounded context shared across all
// impact walks in a single tool call, capped at maxBudget.
func withDiffImpactBudget(ctx context.Context, maxBudget time.Duration) (context.Context, context.CancelFunc) {
	budget := diffImpactPhaseBudget(ctx, maxBudget)
	if budget <= 0 {
		walkCtx, cancel := context.WithCancel(ctx)
		cancel()
		return walkCtx, cancel
	}
	return context.WithTimeout(ctx, budget)
}

// diffImpactWithinBudget runs one impact walk under an already-derived shared
// call budget. Returns (nil, false) without starting a walk once the budget
// has expired. When a walk runs, it always returns the ImpactResult so callers
// keep its lower-bound Risk and counts, reporting complete=false when the
// budget expires mid-walk or the walk hits an internal truncation cap.
func diffImpactWithinBudget(walkCtx context.Context, reader graph.Reader, ids []string, communities *analysis.CommunityResult, processes *analysis.ProcessResult) (*analysis.ImpactResult, bool) {
	if walkCtx.Err() != nil {
		return nil, false
	}
	imp := analysis.AnalyzeImpactContext(walkCtx, reader, ids, communities, processes)
	if walkCtx.Err() != nil || imp.Truncated {
		return imp, false
	}
	return imp, true
}

// Enrichment states of a diff impact answer: the community and process
// labels its affected symbols carry.
const (
	enrichmentComplete    = "complete"
	enrichmentPartial     = "partial"
	enrichmentUnavailable = "unavailable"
)

// diffEnrichment is how much of the membership enrichment an answer carries.
// cut is set when the membership phase ran out of budget (or the request's
// deadline passed) before it finished, which makes the answer partial; labels
// that are missing because no analysis exists, or because the store could not
// read them, do not.
type diffEnrichment struct {
	state string
	cut   bool
}

// analyzeDiffImpactBudget walks the impact of symbolIDs and enriches it with
// community and process memberships, each phase bounded by budget (nil: a
// budget derived from ctx). A phase that runs out returns what it has: impact
// as a truncated lower bound, memberships as no enrichment. Only a caller's
// cancel turns into an error; a result that finished is returned even when
// the deadline passed after it did.
func (s *Server) analyzeDiffImpactBudget(ctx context.Context, budget *detectBudget, symbolIDs []string) (*analysis.ImpactResult, diffEnrichment, error) {
	if budget == nil {
		budget = newDetectBudget(ctx)
	}
	impactCtx, cancelImpact := budget.phaseContext(ctx, detectImpactCap, detectImpactShare)
	started := time.Now()
	result := detectImpactFn(impactCtx, s.readerFor(ctx), symbolIDs, nil, nil)
	if softExpired(impactCtx, ctx) {
		budget.hit(detectPhaseImpact)
	}
	cancelImpact()
	budget.record(detectPhaseImpact, started)
	if callerCancelled(ctx) {
		return nil, diffEnrichment{}, ctx.Err()
	}

	ids := append([]string(nil), symbolIDs...)
	for depth := 1; depth <= 3; depth++ {
		for _, entry := range result.ByDepth[depth] {
			ids = append(ids, entry.ID)
		}
	}
	membershipCtx, cancelMemberships := budget.phaseContext(ctx, 0, detectMembershipShare)
	started = time.Now()
	communities, processes, err := s.analysisMembershipsForNodes(membershipCtx, ids)
	membershipsExpired := softExpired(membershipCtx, ctx)
	cancelMemberships()
	budget.record(detectPhaseMemberships, started)
	var enrichment diffEnrichment
	if err != nil {
		if callerCancelled(ctx) {
			return nil, diffEnrichment{}, err
		}
		communities, processes = nil, nil
		enrichment.cut = true
		if membershipsExpired {
			budget.hit(detectPhaseMemberships)
		}
	}
	commSet, procSet := make(map[string]bool), make(map[string]bool)
	for _, id := range ids {
		if communities != nil {
			if cid, ok := communities.NodeToComm[id]; ok {
				commSet[cid] = true
			}
		}
		if processes != nil {
			for _, pid := range processes.NodeToProcs[id] {
				procSet[pid] = true
			}
		}
	}
	for id := range commSet {
		result.AffectedCommunities = append(result.AffectedCommunities, id)
	}
	for id := range procSet {
		result.AffectedProcesses = append(result.AffectedProcesses, id)
	}
	sort.Strings(result.AffectedCommunities)
	sort.Strings(result.AffectedProcesses)
	switch {
	case communities != nil && processes != nil:
		enrichment.state = enrichmentComplete
	case communities != nil || processes != nil:
		enrichment.state = enrichmentPartial
	default:
		enrichment.state = enrichmentUnavailable
	}
	if callerCancelled(ctx) {
		return nil, enrichment, ctx.Err()
	}
	return result, enrichment, nil
}
