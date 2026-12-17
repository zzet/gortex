package reach

import (
	"context"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// Status distinguishes a physical read limit from unresolved type evidence.
// UnverifiedOwners is read-only, not a result tier: another seed may already
// establish the same dependency, so callers must reconcile it before reporting.
type Status struct {
	Truncated        bool
	UnverifiedOwners []string
}

func (s Status) Incomplete() bool {
	return s.Truncated || len(s.UnverifiedOwners) != 0
}

// WalkImpactLive walks the selected reader once for all seeds, without
// consulting base-store records. Consume each tier before reading the next,
// so a later deadline cannot erase already observed impact. Returning false
// stops the walk with an incomplete result.
func WalkImpactLive(ctx context.Context, r graph.Reader, seeds []string, candidateLimit int, consume func(int, []Entry) bool) Status {
	return walkImpact(ctx, r, seeds, candidateLimit, nil, consume)
}

// A source keeps its first eligible edge. Only files can be promoted by a
// later call; only parameters can supply an indirect signature dependency.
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

// walkImpact is the admission point for live, lazy, and published impact.
// A visible incoming edge costs a candidate slot; every physical row, even
// hidden rows and ownership evidence, costs part of the scan allowance.
func walkImpact(ctx context.Context, r graph.Reader, seeds []string, remaining int, keep EdgeFilter, consume func(int, []Entry) bool) Status {
	var status Status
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
					c.first = e
				}
				if c.call == nil && e.Kind == graph.EdgeCalls {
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
						status.UnverifiedOwners = append(status.UnverifiedOwners, owner)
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
	// A later path, even at another depth, can settle an earlier sighting.
	if len(status.UnverifiedOwners) != 0 {
		unresolved := slices.DeleteFunc(status.UnverifiedOwners, func(id string) bool {
			_, seen := visited[id]
			return seen
		})
		slices.Sort(unresolved)
		status.UnverifiedOwners = slices.Compact(unresolved)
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
				// Only visible callables can contribute uncertainty.
				if prev != "" {
					status.UnverifiedOwners = append(status.UnverifiedOwners, prev)
				}
				status.UnverifiedOwners = append(status.UnverifiedOwners, e.To)
				owners[e.From] = ""
			} else {
				owners[e.From] = e.To
			}
		}
	}
	return owners, batch.Scanned, false
}
