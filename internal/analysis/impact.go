package analysis

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/testpath"
)

// RiskLevel represents the severity of a change's impact.
type RiskLevel string

const (
	RiskLow      RiskLevel = "LOW"
	RiskMedium   RiskLevel = "MEDIUM"
	RiskHigh     RiskLevel = "HIGH"
	RiskCritical RiskLevel = "CRITICAL"
)

// ImpactEntry is a symbol affected at a specific depth.
type ImpactEntry struct {
	ID                    string  `json:"id"`
	Name                  string  `json:"name"`
	Kind                  string  `json:"kind"`
	FilePath              string  `json:"file_path"`
	Line                  int     `json:"start_line"`
	RepoPrefix            string  `json:"repo_prefix,omitempty"`
	EdgeConfidence        float64 `json:"edge_confidence,omitempty"`
	ConfidenceLabel       string  `json:"confidence_label,omitempty"`
	InferredParameterType bool    `json:"inferred_parameter_type,omitempty"`
}

// ImpactResult is the output of risk-tiered impact analysis.
type ImpactResult struct {
	Risk                RiskLevel                `json:"risk"`
	Summary             string                   `json:"summary"`
	ByDepth             map[int][]ImpactEntry    `json:"by_depth"`
	AffectedProcesses   []string                 `json:"affected_processes,omitempty"`
	AffectedCommunities []string                 `json:"affected_communities,omitempty"`
	TestFiles           []string                 `json:"test_files,omitempty"`
	TotalAffected       int                      `json:"total_affected"`
	CrossRepoImpact     bool                     `json:"cross_repo_impact,omitempty"`
	ByRepo              map[string][]ImpactEntry `json:"by_repo,omitempty"`
	// LowerBound means the observed count is a floor, not an exact number.
	LowerBound bool `json:"lower_bound,omitempty"`
	// InferredCount is included in TotalAffected but not in risk or coverage.
	InferredCount int `json:"inferred_count,omitempty"`
	// Includes visible signatures whose owner could not be disambiguated.
	UnverifiedParameterType bool `json:"unverified_parameter_type,omitempty"`
	// Truncated means traversal or response fan-out hit a safety budget.
	// ByDepth and TotalAffected are then a lower bound, never proof that the
	// omitted portion is empty.
	Truncated bool `json:"truncated,omitempty"`
	// Pending means relations of a recent edit that the walk may cross are
	// still being caught up, so dependents may be missing. It makes the count
	// a lower bound; asking again a little later gives the full answer.
	Pending bool `json:"pending,omitempty"`
	// SaveRunning means a save was replacing rows while they were read, so
	// callers may be missing. Truncated is set too.
	SaveRunning bool `json:"-"`
	// Boundaries names the unresolved/dispatch sites that make the count a
	// floor, so an agent can act on them (e.g. find_implementations on the
	// interface). Omitted when empty.
	Boundaries []graph.EpistemicBoundary `json:"boundaries,omitempty"`
	// ReachMode describes the index or live traversal used for the depth tiers.
	// It is empty if neither path started.
	ReachMode string `json:"-"`
}

// Values of ImpactResult.ReachMode.
const (
	ReachModeIndex    = "index"
	ReachModeLiveWalk = "live_walk"
)

// ScoredAtDepth excludes the terminal signature rows appended after ordinary
// dependencies. Confidence labels alone cannot distinguish the two.
func (result *ImpactResult) ScoredAtDepth(depth int) []ImpactEntry {
	rows := result.ByDepth[depth]
	for len(rows) > 0 && rows[len(rows)-1].InferredParameterType {
		rows = rows[:len(rows)-1]
	}
	return rows
}

// ScoredTotal is the structural blast radius, independent of display paging.
func (result *ImpactResult) ScoredTotal() int {
	return result.TotalAffected - result.InferredCount
}

// AnalyzeImpact performs depth-tiered blast radius analysis on a set of symbols.
//
// Reach lookups use current published records or compute missing tiers
// read-only. Readers without a reach probe, and requests with non-indexable
// seeds, walk the selected graph live.
func AnalyzeImpact(g graph.Reader, symbolIDs []string, communities *CommunityResult, processes *ProcessResult) *ImpactResult {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return AnalyzeImpactContext(ctx, g, symbolIDs, communities, processes)
}

// AnalyzeImpactContext is the cancellable form used by interactive callers.
// The compatibility wrapper above supplies a strict deadline so even callers
// that have not yet propagated their request context cannot hang on a hub.
func AnalyzeImpactContext(ctx context.Context, g graph.Reader, symbolIDs []string, communities *CommunityResult, processes *ProcessResult) *ImpactResult {
	if ctx == nil {
		ctx = context.Background()
	}
	result := &ImpactResult{
		ByDepth: make(map[int][]ImpactEntry),
	}
	if !fillImpactFromReach(ctx, g, result, symbolIDs) {
		fillImpactLive(ctx, g, result, symbolIDs)
	}
	result.Truncated = result.Truncated || result.SaveRunning

	// Trim noise from the transitive tiers: a resolution edge with
	// confidence == 0 AND ConfidenceLabel == "INFERRED" means the
	// resolver produced the link without type info — essentially a
	// name-text match. At d=2 and d=3 these multiply the blast radius
	// through shared upstream helpers (e.g. every analyze_* handler
	// sharing respondJSONOrTOON), turning a leaf change into hundreds
	// of "transitively affected" rows the user can't act on. d=1 is
	// preserved untouched because direct dependents are always
	// informative even at low confidence.
	for depth := 2; depth <= 3; depth++ {
		result.ByDepth[depth] = filterHeuristicEntries(result.ByDepth[depth])
	}
	// Deduplicate test files
	result.TestFiles = dedup(result.TestFiles)

	// Count total
	for _, entries := range result.ByDepth {
		result.TotalAffected += len(entries)
	}

	// Determine risk level
	d1 := len(result.ScoredAtDepth(1))
	d2 := len(result.ScoredAtDepth(2))
	result.Risk = assessRisk(d1, d2)

	// Find affected processes
	if processes != nil {
		procSet := make(map[string]bool)
		for _, id := range symbolIDs {
			for _, pid := range processes.NodeToProcs[id] {
				procSet[pid] = true
			}
		}
		for depth := 1; depth <= 3; depth++ {
			for _, entry := range result.ScoredAtDepth(depth) {
				for _, pid := range processes.NodeToProcs[entry.ID] {
					procSet[pid] = true
				}
			}
		}
		for pid := range procSet {
			result.AffectedProcesses = append(result.AffectedProcesses, pid)
		}
		sort.Strings(result.AffectedProcesses)
	}

	// Find affected communities
	if communities != nil {
		commSet := make(map[string]bool)
		for _, id := range symbolIDs {
			if cid, ok := communities.NodeToComm[id]; ok {
				commSet[cid] = true
			}
		}
		for depth := 1; depth <= 3; depth++ {
			for _, entry := range result.ScoredAtDepth(depth) {
				if cid, ok := communities.NodeToComm[entry.ID]; ok {
					commSet[cid] = true
				}
			}
		}
		for cid := range commSet {
			result.AffectedCommunities = append(result.AffectedCommunities, cid)
		}
		sort.Strings(result.AffectedCommunities)
	}

	seedNodes, seedNodeErr := getImpactNodesContext(ctx, g, symbolIDs)
	if seedNodeErr != nil {
		result.Truncated = true
	}

	var vueComponentIDs []string
	for _, id := range symbolIDs {
		if n := seedNodes[id]; n != nil && n.Language == "vue" && n.Meta["component"] == true {
			vueComponentIDs = append(vueComponentIDs, id)
		}
	}
	if len(vueComponentIDs) > 0 {
		refSources, refTruncated, refErr := incomingSourceIDsByKindContext(ctx, g, vueComponentIDs, graph.EdgeReferences, maxImpactEntriesPerTier*4)
		if refErr != nil || refTruncated {
			result.Truncated = true
		}
		if len(refSources) > 0 {
			sourceNodes, srcErr := getImpactNodesContext(ctx, g, refSources)
			if srcErr != nil {
				result.Truncated = true
			}
			added := false
			for _, srcID := range refSources {
				sn := sourceNodes[srcID]
				if sn != nil && sn.Kind == graph.KindFile && graph.NodeIsTest(g, sn) {
					fp := sn.FilePath
					if fp == "" {
						fp = sn.ID
					}
					if fp != "" {
						result.TestFiles = append(result.TestFiles, fp)
						added = true
					}
				}
			}
			if added {
				result.TestFiles = dedup(result.TestFiles)
			}
		}
	}

	// Epistemic lower bound: blast radius is a count of *callers*, so a seed
	// that implements/overrides an interface may be reached through dynamic
	// dispatch the resolver could not attribute — the count is then a floor.
	boundaries, boundaryTruncated := graph.ImpactCallerBoundariesContext(ctx, g, symbolIDs, seedNodes)
	result.Boundaries = boundaries
	result.Truncated = result.Truncated || boundaryTruncated
	result.LowerBound = result.Truncated || result.Pending || graph.LowerBoundCaveat(result.Boundaries)
	// A partial traversal is never a LOW-risk verdict. MEDIUM is the minimum
	// conservative posture; observed direct/transitive fan-out can still raise
	// it to HIGH or CRITICAL through assessRisk above.
	if result.LowerBound && result.Risk == RiskLow {
		result.Risk = RiskMedium
	}

	result.RefreshSummary()

	// Only structural evidence establishes a crossing. Once established,
	// group every displayed row, including labeled terminal signatures.
	repoSet := make(map[string]bool)
	for _, id := range symbolIDs {
		if n := seedNodes[id]; n != nil && n.RepoPrefix != "" {
			repoSet[n.RepoPrefix] = true
		}
	}
	for depth := 1; depth <= 3 && len(repoSet) < 2; depth++ {
		for _, entry := range result.ScoredAtDepth(depth) {
			if entry.RepoPrefix != "" {
				repoSet[entry.RepoPrefix] = true
			}
		}
	}
	if len(repoSet) > 1 {
		result.CrossRepoImpact = true
		result.ByRepo = ImpactByRepo(result.ByDepth)
	}

	return result
}

// ImpactByRepo groups exactly the supplied rows, including a partial page.
func ImpactByRepo(byDepth map[int][]ImpactEntry) map[string][]ImpactEntry {
	byRepo := make(map[string][]ImpactEntry)
	for depth := 1; depth <= 3; depth++ {
		for _, entry := range byDepth[depth] {
			if entry.RepoPrefix != "" {
				byRepo[entry.RepoPrefix] = append(byRepo[entry.RepoPrefix], entry)
			}
		}
	}
	return byRepo
}

// RefreshSummary renders the complete observed tiers, including any test
// enrichment or final risk override, before a response is paged.
func (result *ImpactResult) RefreshSummary() {
	summary := fmt.Sprintf("%s, %s, %d total affected, %s, risk: %s",
		formatCount(len(result.ByDepth[1]), "direct dependent", "direct dependents"),
		formatCount(len(result.ByDepth[2])+len(result.ByDepth[3]), "indirect dependent", "indirect dependents"),
		result.TotalAffected, formatCount(len(result.TestFiles), "test file", "test files"), result.Risk)
	if result.SaveRunning && result.TotalAffected == 0 {
		summary += " — lower bound: a save is running and callers may be missing; no callers found is not a result yet, ask again when it has finished"
	} else if result.SaveRunning {
		summary += " — lower bound: a save is running and callers may be missing"
	} else if result.Truncated {
		summary += " — lower bound: reach traversal or output budget was reached; more callers may exist"
	}
	if result.Pending {
		summary += " — lower bound: relations of recent edits are still being resolved; ask again shortly"
	}
	if result.InferredCount > 0 {
		summary += fmt.Sprintf(" — %d inferred from parameter types; callers not followed", result.InferredCount)
	} else if result.UnverifiedParameterType {
		summary += " — unverified parameter type; no attributable owner shown"
	}
	if graph.LowerBoundCaveat(result.Boundaries) {
		summary += fmt.Sprintf(
			" — lower bound: %d dispatch boundary(ies) may add more callers",
			len(result.Boundaries),
		)
	}
	result.Summary = summary
}

func incomingSourceIDsByKindContext(
	ctx context.Context,
	g graph.Reader,
	targetIDs []string,
	kind graph.EdgeKind,
	limit int,
) ([]string, bool, error) {
	if g == nil || len(targetIDs) == 0 || limit <= 0 {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	// Preserve the enrichment read's bounded allowance even for an overlay
	// or filtered reader, without replaying an overflowing prefix.
	batch, err := graph.ReadImpactEdges(ctx, g, targetIDs, graph.ImpactEdgeQuery{
		Accept: func(k graph.EdgeKind) bool { return k == kind }, Limit: limit * 4, ScanLimit: limit * 4,
	})
	if err != nil {
		return nil, true, err
	}
	truncated := batch.Truncated
	seen := make(map[string]struct{})
	var sources []string
	for _, targetID := range targetIDs {
		for _, edge := range batch.Rows[targetID] {
			if edge.From == "" {
				continue
			}
			if _, dup := seen[edge.From]; dup {
				continue
			}
			if len(seen) >= limit {
				truncated = true
				break
			}
			seen[edge.From] = struct{}{}
			sources = append(sources, edge.From)
		}
	}
	sort.Strings(sources)
	return sources, truncated, nil
}

// IncludeFileImporterTestsContext supplements result.TestFiles with test files
// that directly import targetFile (matching file-level dependents in read.file)
// and refreshes result.Summary. ByDepth and Risk are left unchanged unless
// bounded lookup truncation elevates a LOW risk verdict to MEDIUM.
func IncludeFileImporterTestsContext(ctx context.Context, g graph.Reader, result *ImpactResult, targetFile string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if g == nil || result == nil || targetFile == "" || ctx.Err() != nil {
		return
	}
	sources, truncated, err := incomingSourceIDsByKindContext(ctx, g, []string{targetFile}, graph.EdgeImports, maxImpactEntriesPerTier*4)
	if err != nil || truncated {
		result.Truncated = true
		result.LowerBound = true
		if result.Risk == RiskLow {
			result.Risk = RiskMedium
		}
	}
	if len(sources) > 0 {
		nodes, nodeErr := getImpactNodesContext(ctx, g, sources)
		if nodeErr != nil {
			result.Truncated = true
			result.LowerBound = true
			if result.Risk == RiskLow {
				result.Risk = RiskMedium
			}
		}
		for _, id := range sources {
			node := nodes[id]
			if (node != nil && graph.NodeIsTest(g, node)) || (node == nil && IsTestFile(id)) {
				fp := id
				if node != nil && node.FilePath != "" {
					fp = node.FilePath
				} else if node != nil && node.ID != "" {
					fp = node.ID
				}
				if fp != "" {
					result.TestFiles = append(result.TestFiles, fp)
				}
			}
		}
	}
	if len(result.TestFiles) > 0 {
		result.TestFiles = dedup(result.TestFiles)
		sort.Strings(result.TestFiles)
	}
	result.RefreshSummary()
}

const maxImpactEntriesPerTier = reach.MaxImpactEntriesPerTier

type impactNodesContextGetter interface {
	GetNodesByIDsContext(context.Context, []string) (map[string]*graph.Node, error)
}

func getImpactNodesContext(ctx context.Context, g graph.Reader, ids []string) (map[string]*graph.Node, error) {
	if getter, ok := g.(impactNodesContextGetter); ok {
		return getter.GetNodesByIDsContext(ctx, ids)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return g.GetNodesByIDs(ids), nil
}

func fillImpactLive(ctx context.Context, g graph.Reader, result *ImpactResult, symbolIDs []string) {
	if ctx.Err() == nil && len(symbolIDs) != 0 {
		result.ReachMode = ReachModeLiveWalk
	}
	status := reach.WalkImpactLive(ctx, g, symbolIDs, maxImpactEntriesPerTier+1, func(depth int, entries []reach.Entry) bool {
		var tiers [3][]reach.Entry
		tiers[depth-1] = entries
		hydrateImpactTiers(ctx, g, result, tiers, reach.Status{})
		return !result.Truncated
	})
	// A later tier can supersede an earlier inference, so append terminal
	// rows only once the walk has settled every ordinary dependency.
	hydrateImpactTiers(ctx, g, result, [3][]reach.Entry{}, status)
}

// impactReachReader is a request reader that hides part of a store's
// adjacency yet can run the bounded reach traversal over the edges it shows.
// hit=false sends impact to the live walk, as a store's miss does.
type impactReachReader interface {
	ImpactReachContext(ctx context.Context, seedID string) (d1, d2, d3 []reach.Entry, hit bool, status reach.Status)
}

// fillImpactFromReach uses the store index or a filtered traversal. Returns false if any seed
// cannot produce a complete reach record — the caller must then run
// fillImpactLive. A merely stamped but incomplete record is never a hit.
// The union of per-seed reach_d1 sets becomes the
// depth-1 tier; depth-2 is the union of per-seed reach_d2 minus
// seeds and minus the depth-1 set; depth-3 is built the same way.
// Each record includes its representative edge's confidence and label.
//
// The reach index is built over the base corpus and is keyed off node Meta
// plus the store's resolve mutex, so it is only consulted when the reader is
// the base store itself. A reader that only hides some of the base store's
// edges runs the same bounded traversal over the edges it shows through
// impactReachReader. A reader that layers unsaved edits over the base (a
// request overlay view) is neither, and the miss sends the caller to
// fillImpactLive, which walks the reader's own edges and so reflects the
// layered state.
func fillImpactFromReach(ctx context.Context, r graph.Reader, result *ImpactResult, symbolIDs []string) bool {
	if len(symbolIDs) == 0 {
		return true
	}
	var lookup func(context.Context, string) (d1, d2, d3 []reach.Entry, hit bool, status reach.Status)
	var mode string
	if g, ok := r.(graph.Store); ok {
		mode = ReachModeIndex
		lookup = func(ctx context.Context, seedID string) (d1, d2, d3 []reach.Entry, hit bool, status reach.Status) {
			return reach.LookupContext(ctx, g, seedID)
		}
	} else if filtered, ok := r.(impactReachReader); ok {
		mode = ReachModeLiveWalk
		lookup = filtered.ImpactReachContext
	} else {
		return false
	}
	if ctx.Err() == nil {
		result.ReachMode = mode
	}
	// Single-seed tiers are already unique and sorted by ID. They need
	// neither the multi-seed merge nor another traversal for confidence.
	if len(symbolIDs) == 1 {
		seedID := symbolIDs[0]
		d1, d2, d3, hit, status := lookup(ctx, seedID)
		result.SaveRunning = status.MutationRunning
		if !hit {
			// Do not retry an interrupted read through the live path.
			result.Truncated = status.Truncated
			result.Pending = status.Pending
			return status.Truncated
		}
		hydrateImpactTiers(ctx, r, result, [3][]reach.Entry{d1, d2, d3}, status)
		return true
	}

	perSeed := make([][3][]reach.Entry, len(symbolIDs))
	var inferred [][3][]string
	var merged reach.Status
	for i, id := range symbolIDs {
		d1, d2, d3, hit, status := lookup(ctx, id)
		result.Truncated = result.Truncated || status.Truncated
		result.Pending = result.Pending || status.Pending
		result.SaveRunning = result.SaveRunning || status.MutationRunning
		if !hit {
			if status.Truncated {
				continue
			}
			return false
		}
		merged.AmbiguousOwner = merged.AmbiguousOwner || status.AmbiguousOwner
		if status.InferredCount() != 0 {
			inferred = append(inferred, status.Inferred)
		}
		perSeed[i] = [3][]reach.Entry{d1, d2, d3}
	}

	// `seen` tracks every ID already emitted at a prior depth (and
	// the seed set itself) so a node appears in at most one ByDepth
	// slot — matches the BFS visited-set discipline the live walk has.
	// The nearest depth wins on cross-seed overlap. Within a depth the
	// first appearance wins, unless it is only a name match and a later
	// one is not: the live walk picks its edges by the same rule.
	seen := make(map[string]struct{}, len(symbolIDs)+32)
	for _, id := range symbolIDs {
		seen[id] = struct{}{}
	}
	var tiers [3][]reach.Entry
	for depth := 1; depth <= 3; depth++ {
		var tier []reach.Entry
		at := make(map[string]int)
		for s := range perSeed {
			for _, e := range perSeed[s][depth-1] {
				if i, listed := at[e.ID]; listed {
					if reach.NameOnly(tier[i].Conf, tier[i].Label) && !reach.NameOnly(e.Conf, e.Label) {
						tier[i] = e
					}
					continue
				}
				if _, already := seen[e.ID]; already {
					continue
				}
				seen[e.ID] = struct{}{}
				at[e.ID] = len(tier)
				tier = append(tier, e)
			}
		}
		// Deterministic emission — matches each per-seed slice's
		// build-time sort + makes the JSON payload diff-stable.
		sort.Slice(tier, func(i, j int) bool { return tier[i].ID < tier[j].ID })
		tiers[depth-1] = tier
	}
	// A seed or a real path at any depth wins over every inferred sighting.
	// Merge the remaining unique IDs at their earliest depth, without
	// modifying slices borrowed from the published records.
	for i := range merged.Inferred {
		for _, owners := range inferred {
			for _, id := range owners[i] {
				if _, known := seen[id]; !known {
					seen[id] = struct{}{}
					merged.Inferred[i] = append(merged.Inferred[i], id)
				}
			}
		}
		slices.Sort(merged.Inferred[i])
	}
	hydrateImpactTiers(ctx, r, result, tiers, merged)
	return true
}

// Bound each tier before fetching any bodies. The same selected reader
// supplies the node and test metadata for live and precomputed entries.
func hydrateImpactTiers(ctx context.Context, r graph.Reader, result *ImpactResult, tiers [3][]reach.Entry, status reach.Status) {
	result.Truncated = result.Truncated || status.Truncated
	result.Pending = result.Pending || status.Pending
	result.UnverifiedParameterType = status.AmbiguousOwner || status.InferredCount() > 0
	total := 0
	for i, tier := range tiers {
		sorted := slices.Clone(tier)
		slices.SortStableFunc(sorted, func(a, b reach.Entry) int {
			return cmp.Compare(a.ID, b.ID)
		})
		if len(sorted) > maxImpactEntriesPerTier {
			result.Truncated = true
			sorted = sorted[:maxImpactEntriesPerTier]
		}
		tiers[i] = sorted
		// Live ordinary entries may already have been delivered. Neither
		// duplicate parameters nor terminal users can displace them.
		free := maxImpactEntriesPerTier - len(result.ByDepth[i+1]) - len(tiers[i])
		if len(status.Inferred[i]) > free {
			result.Truncated = true
			status.Inferred[i] = status.Inferred[i][:free]
		}
		total += len(tiers[i]) + len(status.Inferred[i])
	}
	if total == 0 {
		return
	}
	ids := make([]string, 0, total)
	for i, tier := range tiers {
		for _, entry := range tier {
			ids = append(ids, entry.ID)
		}
		ids = append(ids, status.Inferred[i]...)
	}
	nodes, err := getImpactNodesContext(ctx, r, ids)
	if err != nil {
		result.Truncated = true
		return
	}
	for i, tier := range tiers {
		count := len(tier) + len(status.Inferred[i])
		if count == 0 {
			continue
		}
		out := slices.Grow(result.ByDepth[i+1], count)
		for j := range count {
			if ctx.Err() != nil {
				result.Truncated = true
				break
			}
			inferred := j >= len(tier)
			var entry reach.Entry
			if inferred {
				entry = reach.Entry{ID: status.Inferred[i][j-len(tier)], Label: "INFERRED"}
			} else {
				entry = tier[j]
			}
			n := nodes[entry.ID]
			if n == nil || n.Kind == graph.KindImport || reach.IsImpactBinding(n.Kind) {
				continue
			}
			out = append(out, ImpactEntry{
				ID:                    n.ID,
				Name:                  n.Name,
				Kind:                  string(n.Kind),
				FilePath:              n.FilePath,
				Line:                  n.StartLine,
				RepoPrefix:            n.RepoPrefix,
				EdgeConfidence:        entry.Conf,
				ConfidenceLabel:       entry.Label,
				InferredParameterType: inferred,
			})
			if inferred {
				result.InferredCount++
			} else if graph.NodeIsTest(r, n) {
				result.TestFiles = append(result.TestFiles, n.FilePath)
			}
		}
		result.ByDepth[i+1] = out
	}
}

// filterHeuristicEntries strips ImpactEntries whose representative
// edge was a heuristic / text-matched resolution (Confidence == 0 +
// label == "INFERRED"). Returns the kept prefix to avoid an extra
// allocation. The input slice is mutated.
func filterHeuristicEntries(entries []ImpactEntry) []ImpactEntry {
	kept := entries[:0]
	for _, e := range entries {
		if !e.InferredParameterType && reach.NameOnly(e.EdgeConfidence, e.ConfidenceLabel) {
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

func assessRisk(directDeps, transitiveDeps int) RiskLevel {
	if directDeps >= 10 || (directDeps >= 5 && transitiveDeps >= 20) {
		return RiskCritical
	}
	if directDeps >= 5 || transitiveDeps >= 10 {
		return RiskHigh
	}
	if directDeps >= 2 || transitiveDeps >= 5 {
		return RiskMedium
	}
	return RiskLow
}

// IsTestFile reports whether the path follows a test source convention.
// Impact traversal also recognizes test symbols stamped by the indexer in
// files whose paths do not identify them as tests.
//
// It delegates to internal/testpath, the convention table the indexer's
// test-edge pass classifies with. Before that, this was a seven-fragment
// substring match of its own, and the two disagreed: a `_spec.rb`,
// a `FooTest.java`, or anything under a `tests/` directory got a `tests`
// edge from the indexer but was not counted as a covering test here, so the
// same change read as untested in the review's per-file rows and covered in
// the risk receipt. The old match was also too loose in the other
// direction — "test_" anywhere in the path made `src/latest_release.go` a
// test file.
func IsTestFile(path string) bool { return isTestFile(path) }

func isTestFile(path string) bool { return testpath.IsTestFile(path) }

func dedup(ss []string) []string {
	seen := make(map[string]bool, len(ss))
	var result []string
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			result = append(result, s)
		}
	}
	return result
}
