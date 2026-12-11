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

// diffImpactBudgetedRisk scores one group of a per-file risk loop against a
// shared impact context. Once that context has run out while the caller still
// waits, the group is not walked and scores RiskUnknown; truncated reports
// either that or a walk that stopped at its bound.
func diffImpactBudgetedRisk(impactCtx, ctx context.Context, reader graph.Reader, ids []string, communities *analysis.CommunityResult, processes *analysis.ProcessResult) (risk string, truncated bool) {
	if softExpired(impactCtx, ctx) {
		return diffRiskUnknown, true
	}
	impact := detectImpactFn(impactCtx, reader, ids, communities, processes)
	return string(impact.Risk), impact.Truncated
}

// diffRiskUnknown is the risk of a change whose blast radius was not read.
const diffRiskUnknown = "UNKNOWN"
