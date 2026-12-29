package reach

import (
	"context"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// MaxImpactEntriesPerTier bounds both the displayed tier and the terminal
// evidence retained per depth in a published record.
const MaxImpactEntriesPerTier = 50

// Status separates traversal limits from terminal signature evidence. Inferred
// IDs are read-only and disjoint from the walked tiers. A different seed can
// still establish the same owner independently, possibly at a later depth.
type Status struct {
	Truncated      bool
	AmbiguousOwner bool
	// Pending says a repository the walk may cross has relations an earlier
	// mutation still owes, so a dependent may be missing. It describes one
	// read and is never part of a published record.
	Pending bool
	// MutationRunning means a mutation held the topology gate, so rows it was
	// replacing may be missing. Truncated is set too, unless the lookup is a
	// plain miss.
	MutationRunning bool
	Inferred        [3][]string
}

func (s Status) InferredCount() int {
	return len(s.Inferred[0]) + len(s.Inferred[1]) + len(s.Inferred[2])
}

// Incomplete reports whether returning just the ordinary tiers would lose
// evidence. Status-aware callers use Truncated to test the walk itself.
func (s Status) Incomplete() bool {
	return s.Truncated || s.Pending || s.AmbiguousOwner || s.InferredCount() != 0
}

// WalkImpactLive walks the selected reader once for all seeds, without
// consulting base-store records. Consume each tier before reading the next,
// so a later deadline cannot erase already observed impact. Returning false
// stops the walk with an incomplete result.
//
// The walk takes no gate, so relations parked before it or while it ran make
// the status Pending. Only a WithParkedWait caller waits for them first.
func WalkImpactLive(ctx context.Context, r graph.Reader, seeds []string, candidateLimit int, consume func(int, []Entry) bool) Status {
	parked := seedsParked(ctx, r, seeds)
	if parked && awaitUnparked(ctx, storeBelow(r), seedsScope(ctx, r, seeds)) {
		parked = seedsParked(ctx, r, seeds)
	}
	status := walkImpact(ctx, r, seeds, candidateLimit, nil, consume)
	if parked || seedsParked(ctx, r, seeds) {
		status.Pending = true
		MarkParkedRead(ctx)
	}
	return status
}

// A source keeps its first eligible edge, but a mere name match gives way to a
// later edge that isn't one. Only files can be promoted by a later call; only
// parameters can supply an indirect signature dependency.
type impactCandidate struct {
	first, call *graph.Edge
	hasType     bool
}

func impactEntry(id string, edge *graph.Edge) Entry {
	label := graph.ConfidenceLabelFor(edge.Kind, edge.Confidence)
	if edge.Kind == graph.EdgeTypedAs && edge.ConfidenceLabel != "" {
		label = edge.ConfidenceLabel
	}
	return Entry{ID: id, Conf: edge.Confidence, Label: label}
}

// NameOnly reports the confidence and label of an edge that was only matched by
// name. AnalyzeImpact lists a row with such an edge at depth 1 and drops it
// below.
func NameOnly(conf float64, label string) bool {
	return conf == 0 && label == "INFERRED"
}

// outranks reports whether edge should stand for its source instead of chosen.
func outranks(edge, chosen *graph.Edge) bool {
	if chosen == nil {
		return true
	}
	was, is := impactEntry("", chosen), impactEntry("", edge)
	return NameOnly(was.Conf, was.Label) && !NameOnly(is.Conf, is.Label)
}

// walkImpact is the admission point for live, lazy, and published impact.
// A visible incoming edge costs a candidate slot; every physical row, even
// hidden rows and ownership evidence, costs part of the scan allowance.
func walkImpact(ctx context.Context, r graph.Reader, seeds []string, remaining int, keep EdgeFilter, consume func(int, []Entry) bool) Status {
	var status Status
	var inferredDepth map[string]int
	// Presence means already walked. A true value marks a wiring-only file
	// that can still be listed by a subsequent call without walking it twice.
	visited := make(map[string]bool, len(seeds))
	current := make([]string, 0, len(seeds))
	for _, id := range seeds {
		if _, seen := visited[id]; !seen {
			visited[id] = false
			current = append(current, id)
		}
	}
	scan := maxLookupEdges
	for depth := 1; depth <= 3 && len(current) > 0; depth++ {
		if ctx.Err() != nil || remaining <= 0 || scan <= 0 {
			status.Truncated = true
			break
		}
		slices.Sort(current)
		batch, err := graph.ReadImpactEdges(ctx, r, current, graph.ImpactEdgeQuery{
			Accept: ReachableEdge, Limit: min(remaining, scan), ScanLimit: scan, WithMeta: keep != nil,
		})
		if err != nil {
			status.Truncated = true
			break
		}
		scan -= batch.Scanned
		rows := batch.Rows
		if keep != nil {
			rows = keep(rows)
		}

		var ids []string
		var types []*graph.Edge
		candidates := make(map[string]impactCandidate)
		for _, target := range current {
			remaining -= len(rows[target])
			for _, e := range rows[target] {
				if wiring, seen := visited[e.From]; seen && (!wiring || e.Kind != graph.EdgeCalls) {
					continue
				}
				c := candidates[e.From]
				if c.first == nil {
					ids = append(ids, e.From)
				}
				if outranks(e, c.first) {
					c.first = e
				}
				if e.Kind == graph.EdgeCalls && outranks(e, c.call) {
					c.call = e
				}
				// A parameter can have several type targets in this frontier.
				// Don't let an inconclusive edge hide a later verified one.
				if e.Kind == graph.EdgeTypedAs && e.To == target {
					c.hasType = true
					types = append(types, e)
				}
				candidates[e.From] = c
			}
		}
		if len(ids) == 0 {
			status.Truncated = batch.Truncated || ctx.Err() != nil
			break
		}
		kinds, err := graph.GetNodeKindsByIDsContext(ctx, r, ids)
		if err != nil {
			status.Truncated = true
			break
		}
		// Compact the frontier in discovery order. Bindings stop, wiring
		// and absent kind rows traverse only, ordinary consumers do both.
		next := ids[:0]
		var tier []Entry
		var params []string
		for _, id := range ids {
			row, known := kinds[id]
			c := candidates[id]
			if IsImpactBinding(row.Kind) {
				if row.Kind == graph.KindParam && c.hasType {
					params = append(params, id)
				}
				continue
			}
			if _, seen := visited[id]; !seen {
				next = append(next, id)
			}
			edge := c.first
			if row.Kind == graph.KindFile && c.call != nil {
				edge = c.call
			}
			visited[id] = row.Kind == graph.KindFile && c.call == nil
			if known && TierNode(row.Kind, edge.Kind) {
				tier = append(tier, impactEntry(id, edge))
			}
		}
		if len(params) > 0 {
			owners, scanned, incomplete := signatureOwners(ctx, r, params, keep, scan, &status)
			scan -= scanned
			nodes, err := signatureEvidence(ctx, r, types, owners, visited)
			batch.Truncated = batch.Truncated || incomplete || err != nil
			// Direct references at this depth have already won.
			for _, edge := range types {
				owner := owners[edge.From]
				if _, seen := visited[owner]; owner == "" || seen {
					continue
				}
				if !semanticParameterType(edge) {
					verdict := localParameterType(nodes[edge.From], nodes[owner], nodes[edge.To])
					if verdict == typeExcluded {
						continue
					}
					if verdict != typeVerified || edge.Origin != graph.OriginASTInferred || edge.NameOnly || edge.Provisional {
						if inferredDepth == nil {
							inferredDepth = make(map[string]int)
						}
						if inferredDepth[owner] == 0 {
							inferredDepth[owner] = depth
						}
						continue
					}
				}
				visited[owner] = false
				next = append(next, owner)
				tier = append(tier, impactEntry(owner, edge))
			}
		}
		if (len(tier) > 0 && !consume(depth, tier)) || batch.Truncated || ctx.Err() != nil {
			status.Truncated = true
			break
		}
		current = next
	}
	// Reconcile before capping: a later real path takes its own depth and
	// must not consume an inference slot or leave a spurious overflow.
	for id, depth := range inferredDepth {
		if _, seen := visited[id]; !seen {
			status.Inferred[depth-1] = append(status.Inferred[depth-1], id)
		}
	}
	for i, ids := range status.Inferred {
		slices.Sort(ids)
		if len(ids) > MaxImpactEntriesPerTier {
			status.Truncated = true
			// Don't retain the hub-sized backing array in Node.Meta.
			status.Inferred[i] = slices.Clone(ids[:MaxImpactEntriesPerTier])
		}
	}
	return status
}

func semanticParameterType(e *graph.Edge) bool {
	return e.Origin == graph.OriginLSPResolved && e.Confidence > 0 && !e.NameOnly && !e.Provisional
}

// Only inferred signatures need bodies. Fetch a shared type or owner once,
// even for a hub with many parameters, and only through the selected reader.
func signatureEvidence(ctx context.Context, r graph.Reader, types []*graph.Edge, owners map[string]string, visited map[string]bool) (map[string]*graph.Node, error) {
	var ids []string
	seen := make(map[string]bool)
	for _, e := range types {
		owner := owners[e.From]
		if _, known := visited[owner]; owner == "" || known || semanticParameterType(e) {
			continue
		}
		for _, id := range [...]string{e.From, owner, e.To} {
			if !seen[id] {
				ids = append(ids, id)
				seen[id] = true
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return graph.GetNodesByIDsContext(ctx, r, ids)
}

// signatureOwners requires a single visible callable per parameter. A partial
// adjacency cannot prove uniqueness; never expand a possibly ambiguous owner.
func signatureOwners(ctx context.Context, r graph.Reader, params []string, keep EdgeFilter, scan int, status *Status) (map[string]string, int, bool) {
	if scan <= 0 {
		return nil, 0, true
	}
	batch, err := graph.ReadImpactEdges(ctx, r, params, graph.ImpactEdgeQuery{
		Outgoing: true, Accept: func(k graph.EdgeKind) bool { return k == graph.EdgeParamOf },
		Limit: scan, ScanLimit: scan, WithMeta: keep != nil,
	})
	if err != nil || batch.Truncated {
		return nil, batch.Scanned, true
	}
	rows := batch.Rows
	if keep != nil {
		// EdgeFilter is keyed by destination, including for an outgoing read.
		byOwner := make(map[string][]*graph.Edge)
		for _, edges := range rows {
			for _, e := range edges {
				byOwner[e.To] = append(byOwner[e.To], e)
			}
		}
		rows = keep(byOwner)
	}
	var ids []string
	seen := make(map[string]bool)
	for _, edges := range rows {
		for _, e := range edges {
			if !seen[e.To] {
				seen[e.To] = true
				ids = append(ids, e.To)
			}
		}
	}
	if len(ids) == 0 {
		return nil, batch.Scanned, ctx.Err() != nil
	}
	kinds, err := graph.GetNodeKindsByIDsContext(ctx, r, ids)
	if err != nil {
		return nil, batch.Scanned, true
	}
	owners := make(map[string]string, len(params))
	for _, edges := range rows {
		for _, e := range edges {
			switch kinds[e.To].Kind {
			case graph.KindFunction, graph.KindMethod, graph.KindClosure:
			default:
				continue
			}
			if prev, ok := owners[e.From]; ok && prev != e.To {
				// Conflicting ownership is not evidence against either name.
				status.AmbiguousOwner = true
				owners[e.From] = ""
			} else {
				owners[e.From] = e.To
			}
		}
	}
	return owners, batch.Scanned, false
}
