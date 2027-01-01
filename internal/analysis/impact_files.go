package analysis

import (
	"context"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

// AnalyzeFileImpacts shares reads but not seed sets, so files that call
// each other still have the same verdicts as independent impact requests.
// A nil slice signals that the caller should process files individually.
// Within a batch, nil slots indicate files with no declarations.
func AnalyzeFileImpacts(ctx context.Context, reader graph.Reader, groups [][]string, communities *CommunityResult, processes *ProcessResult) []*ImpactResult {
	// Never bypass a custom lookup's coordination or visibility rules.
	if _, custom := reader.(impactReachReader); custom {
		if _, ok := reader.(interface{ ImpactReachStore() graph.Store }); !ok {
			return nil
		}
	}
	records, seeds := reach.LookupImpactGroups(ctx, reader, groups)
	if records == nil {
		return nil
	}
	parts := make([]*ImpactResult, len(groups))
	var total int
	for i, ids := range groups {
		if len(ids) == 0 {
			continue
		}
		part := &ImpactResult{ByDepth: make(map[int][]ImpactEntry), ReachMode: ReachModeLiveWalk}
		if _, store := reader.(graph.Store); store {
			part.ReachMode = ReachModeIndex
		}
		parts[i] = part
		r := &records[i]
		var count int
		r.Tiers, r.Status, count = boundImpactTiers(part, r.Tiers, r.Status)
		total += count
	}
	ids := make([]string, 0, total)
	for _, record := range records {
		for depth, tier := range record.Tiers {
			inferred := record.Status.Inferred[depth]
			for _, entry := range tier {
				ids = append(ids, entry.ID)
			}
			ids = append(ids, inferred...)
		}
	}
	slices.Sort(ids)
	nodes, err := getImpactNodesContext(ctx, reader, slices.Compact(ids))
	if err != nil && ctx.Err() != nil {
		return nil
	}
	for i, part := range parts {
		if part == nil {
			continue
		}
		if err != nil {
			part.markReadCut()
			continue
		}
		appendImpactTiers(ctx, reader, part, records[i].Tiers, records[i].Status, nodes)
	}
	// Boundary diagnostics have an independent per-file scan limit. Keep
	// it even if another file has a hub, and do not replay a cut union.
	for i, ids := range groups {
		part := parts[i]
		if part == nil {
			continue
		}
		var cut bool
		part.Boundaries, cut = graph.ImpactCallerBoundariesContext(ctx, reader, ids, seeds)
		if cut {
			part.markReadCut()
		}
		finishImpact(ctx, reader, ids, communities, processes, part, seeds)
	}
	return parts
}

// MergeFileImpacts combines independent per-file walks. A single walk seeded
// with all definitions would hide callers that are themselves in another
// target file. Count each dependent once at its nearest depth, preferring
// structural evidence over terminal parameter-type inferences at any depth.
func MergeFileImpacts(parts []*ImpactResult) *ImpactResult {
	out := &ImpactResult{ByDepth: make(map[int][]ImpactEntry)}
	seen := make(map[string]bool)
	for _, inferred := range []bool{false, true} {
		for depth := 1; depth <= 3; depth++ {
			for _, part := range parts {
				for _, entry := range part.ByDepth[depth] {
					if entry.InferredParameterType != inferred || seen[entry.ID] {
						continue
					}
					seen[entry.ID] = true
					out.ByDepth[depth] = append(out.ByDepth[depth], entry)
					if inferred {
						out.InferredCount++
					}
				}
			}
		}
	}
	out.TotalAffected = len(seen)
	out.Risk = assessRisk(len(out.ScoredAtDepth(1)), len(out.ScoredAtDepth(2)))
	for _, part := range parts {
		out.TestFiles = append(out.TestFiles, part.TestFiles...)
		out.AffectedProcesses = append(out.AffectedProcesses, part.AffectedProcesses...)
		out.AffectedCommunities = append(out.AffectedCommunities, part.AffectedCommunities...)
		out.Boundaries = append(out.Boundaries, part.Boundaries...)
		out.observeRepo(part.structuralRepo)
		out.CrossRepoImpact = out.CrossRepoImpact || part.CrossRepoImpact
		out.LowerBound = out.LowerBound || part.LowerBound
		out.Truncated = out.Truncated || part.Truncated
		out.Pending = out.Pending || part.Pending
		out.SaveRunning = out.SaveRunning || part.SaveRunning
		out.UnverifiedParameterType = out.UnverifiedParameterType || part.UnverifiedParameterType
		// Moving a transitive row to depth one must not lower a file's
		// observed risk. This also preserves the floor on partial walks.
		levels := []RiskLevel{RiskLow, RiskMedium, RiskHigh, RiskCritical}
		if slices.Index(levels, part.Risk) > slices.Index(levels, out.Risk) {
			out.Risk = part.Risk
		}
	}
	out.TestFiles = dedup(out.TestFiles)
	out.AffectedProcesses = dedup(out.AffectedProcesses)
	out.AffectedCommunities = dedup(out.AffectedCommunities)
	slices.Sort(out.TestFiles)
	slices.Sort(out.AffectedProcesses)
	slices.Sort(out.AffectedCommunities)
	out.groupByRepo()
	out.RefreshSummary()
	return out
}
