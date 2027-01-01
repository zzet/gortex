package mcp

import (
	"context"
	"encoding/json"
	"sort"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
)

// impactSideListCap is how many entries of each unpaged list (tests,
// communities, dispatch sites, …) survive once cutting affected-symbol rows
// alone cannot meet the budget.
const impactSideListCap = 5

// impactSideLists names the unpaged lists of an impact answer.
var impactSideLists = []string{"test_files", "affected_processes", "affected_communities", "boundaries", "zero_impact_caveat"}

// fitImpactResult shrinks an impact answer to the request's byte budget before
// it is encoded. The affected-symbol rows are nested by depth, out of reach of
// the generic list trimmer, and are paged: cutting them here keeps
// by_depth_returned equal to the rows sent, so offset+returned continues
// without a gap. Rows go first because the caller can page them; the unpaged
// lists are shortened only when one row still does not fit.
func (s *Server) fitImpactResult(ctx context.Context, req mcp.CallToolRequest, result map[string]any, label relationFreshness, offset int) *mcp.CallToolResult {
	budget, _ := gcxPayloadBudget(req)
	if budget <= 0 {
		return nil
	}
	asGCX := s.isGCX(ctx, req)
	asTOON := !asGCX && s.isTOON(ctx, req)
	budget -= routedViewJSONReserve(ctx, asTOON)
	if _, reserved := ctx.Value(toolFreshnessBudgetKey{}).(toolFreshnessBudget); !reserved && label.state != "" {
		budget -= impactLabelReserve(label, asGCX, asTOON)
	}
	budget = max(1, budget)
	wireSize := func() (int, error) {
		if asGCX {
			encoded, err := encodeChangeImpact(result)
			return len(encoded), err
		}
		return payloadWireSize(result, asTOON)
	}
	fits := func() bool {
		size, err := wireSize()
		return err != nil || size <= budget
	}
	if fits() {
		return nil
	}
	if !asGCX {
		// pending_file_count still says how many files are waiting.
		delete(result, "pending_files")
		if fits() {
			return nil
		}
	}
	result[budgetTruncatedKey] = true

	page, _ := result["by_depth"].(map[int][]analysis.ImpactEntry)
	rows := 0
	for _, entries := range page {
		rows += len(entries)
	}
	_, grouped := result["by_repo"]
	more, _ := result["by_depth_truncated"].(bool)
	keepRows := func(n int) {
		if rows == 0 {
			return
		}
		kept := map[int][]analysis.ImpactEntry{}
		if n > 0 {
			kept, _, _ = pageByDepth(page, 0, n)
		}
		result["by_depth"] = kept
		if grouped {
			result["by_repo"] = analysis.ImpactByRepo(kept)
		}
		result["by_depth_offset"] = offset
		result["by_depth_returned"] = n
		result["by_depth_truncated"] = more || n < rows
	}
	// largestPage keeps the most rows that fit; false when none do.
	largestPage := func() bool {
		n := sort.Search(rows, func(i int) bool {
			keepRows(i + 1)
			return !fits()
		})
		keepRows(n)
		return n > 0
	}
	if largestPage() {
		return nil
	}
	for _, limit := range []int{impactSideListCap, 0} {
		capImpactSideLists(result, limit)
		if largestPage() || fits() {
			return nil
		}
	}
	// File verdicts are neither optional side lists nor pageable. Never
	// let a generic encoder trim the file table or send oversized TOON.
	if _, batch := result["files"].([]impactFileRow); batch {
		size, err := wireSize()
		if err == nil && size > budget {
			cap := effectiveBudget(req)
			needed := size + (cap - budget) // view and encoding overhead
			if reserved, ok := ctx.Value(toolFreshnessBudgetKey{}).(toolFreshnessBudget); ok {
				cap = reserved.cap
				needed += reserved.retryReserve
			}
			return responseBudgetError(needed, cap)
		}
	}
	return nil
}

// impactLabelReserve is the room a freshness label takes when it appeared
// after the wrapper made its reservation: a line for TOON, a freshness object
// for JSON, and both a comment line and header fields for GCX.
func impactLabelReserve(label relationFreshness, asGCX, asTOON bool) int {
	line := len(label.line()) + len("# \n")
	if asTOON {
		return line
	}
	fields := make(map[string]any)
	label.apply(fields)
	delete(fields, "pending_files")
	encoded, _ := json.Marshal(fields)
	reserve := len(encoded) + len(`"freshness":,`)
	if asGCX {
		reserve += line
	}
	return reserve
}

// capImpactSideLists shortens every unpaged list to limit entries and records
// the original length of each one it cut.
func capImpactSideLists(result map[string]any, limit int) {
	for _, key := range impactSideLists {
		switch list := result[key].(type) {
		case []string:
			capImpactList(result, key, list, limit)
		case []graph.EpistemicBoundary:
			capImpactList(result, key, list, limit)
		case []graph.ZeroImpactCaveat:
			capImpactList(result, key, list, limit)
		}
	}
	if ci, ok := result["contract_impact"].(*contractImpact); ok && ci != nil {
		capped := *ci
		if len(ci.Affected) > limit {
			capped.Affected = ci.Affected[:limit]
			noteImpactOriginalCount(result, "contract_affected", len(ci.Affected))
		}
		if len(ci.SampleIssues) > limit {
			capped.SampleIssues = ci.SampleIssues[:limit]
			noteImpactOriginalCount(result, "contract_sample_issues", len(ci.SampleIssues))
		}
		result["contract_impact"] = &capped
	}
}

func capImpactList[T any](result map[string]any, key string, list []T, limit int) {
	if len(list) <= limit {
		return
	}
	noteImpactOriginalCount(result, key, len(list))
	result[key] = list[:limit]
}

// noteImpactOriginalCount keeps the first recorded length: a later, tighter
// pass sees an already shortened list.
func noteImpactOriginalCount(result map[string]any, key string, count int) {
	if _, noted := result["_original_count_"+key]; !noted {
		result["_original_count_"+key] = count
	}
}

func impactOriginalCount(result map[string]any, key string, current int) int {
	if count, ok := result["_original_count_"+key].(int); ok {
		return count
	}
	return current
}
