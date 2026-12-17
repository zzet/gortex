package reach

import (
	"context"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// WalkImpactLive walks the selected reader once for all seeds, without
// consulting base-store records. Consume each tier before reading the next,
// so a later deadline cannot erase already observed impact. Returning false
// stops the walk with an incomplete result.
func WalkImpactLive(ctx context.Context, r graph.Reader, seeds []string, candidateLimit int, consume func(int, []Entry) bool) bool {
	return walkImpact(ctx, r, seeds, candidateLimit, nil, consume)
}

// A source keeps its first eligible edge. Only files can be promoted by a
// later call; only parameters can supply an indirect signature dependency.
type impactCandidate struct {
	first, call, typed *graph.Edge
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
func walkImpact(ctx context.Context, r graph.Reader, seeds []string, remaining int, keep EdgeFilter, consume func(int, []Entry) bool) bool {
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
			return true
		}
		batch, err := graph.ReadImpactEdges(ctx, r, current, graph.ImpactEdgeQuery{
			Accept: ReachableEdge, Limit: min(remaining, scan), ScanLimit: scan, WithMeta: keep != nil,
		})
		if err != nil {
			return true
		}
		scan -= batch.Scanned
		rows := batch.Rows
		if keep != nil {
			rows = keep(rows)
		}

		var ids []string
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
				// Prefer the first verified type edge. Inferred candidates
				// need independent evidence from the annotation below.
				if e.Kind == graph.EdgeTypedAs && e.To == target && !e.NameOnly && !e.Provisional {
					switch {
					case e.Origin == graph.OriginLSPResolved && e.Confidence > 0 && (c.typed == nil || c.typed.Origin != graph.OriginLSPResolved):
						c.typed = e
					case e.Origin == graph.OriginASTInferred && c.typed == nil:
						c.typed = e
					}
				}
				candidates[e.From] = c
			}
		}
		if len(ids) == 0 {
			return batch.Truncated || ctx.Err() != nil
		}
		kinds, err := graph.GetNodeKindsByIDsContext(ctx, r, ids)
		if err != nil {
			return true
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
				if row.Kind == graph.KindParam && c.typed != nil {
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
			owners, scanned, incomplete := signatureOwners(ctx, r, params, keep, scan)
			scan -= scanned
			batch.Truncated = batch.Truncated || incomplete
			var evidence []string
			for _, param := range params {
				owner := owners[param]
				if _, seen := visited[owner]; owner != "" && !seen && candidates[param].typed.Origin == graph.OriginASTInferred {
					evidence = append(evidence, param, owner, candidates[param].typed.To)
				}
			}
			var nodes map[string]*graph.Node
			if len(evidence) > 0 {
				nodes, err = graph.GetNodesByIDsContext(ctx, r, evidence)
				batch.Truncated = batch.Truncated || err != nil
			}
			// Direct owner references at this depth have already won.
			for _, param := range params {
				owner := owners[param]
				if _, seen := visited[owner]; seen || owner == "" {
					continue
				}
				typed := candidates[param].typed
				if typed.Origin == graph.OriginASTInferred && !localParameterType(nodes[param], nodes[owner], nodes[typed.To]) {
					continue
				}
				visited[owner] = false
				next = append(next, owner)
				tier = append(tier, impactEntry(owner, typed))
			}
		}
		if len(tier) > 0 && !consume(depth, tier) {
			return true
		}
		if batch.Truncated || ctx.Err() != nil {
			return true
		}
		current = next
	}
	return false
}

// localParameterType accepts a same-scope declaration only where the parser
// retains the original annotation. A canonicalized name (e.g. Go's Request
// for *http.Request) cannot distinguish an imported type from a local one.
func localParameterType(param, owner, target *graph.Node) bool {
	if param == nil || owner == nil || target == nil || target.Name == "" ||
		(target.Kind != graph.KindType && target.Kind != graph.KindInterface) ||
		param.FilePath == "" || param.FilePath != owner.FilePath || owner.FilePath != target.FilePath ||
		owner.HasTypeParam(target.Name) {
		return false
	}
	raw, _ := param.Meta["type"].(string)
	switch param.Language {
	case "typescript", "tsx", "python":
		return raw == target.Name
	case "rust":
		ownerMod, _ := owner.Meta["scope_mod"].(string)
		targetMod, _ := target.Meta["scope_mod"].(string)
		if ownerMod != targetMod {
			return false
		}
		if ref, ok := strings.CutPrefix(raw, "&"); ok {
			raw = strings.TrimPrefix(strings.TrimSpace(ref), "mut ")
		}
		return raw == target.Name
	default:
		return false
	}
}

// signatureOwners requires a single visible callable per parameter. A partial
// adjacency cannot prove uniqueness; never expand a possibly ambiguous owner.
func signatureOwners(ctx context.Context, r graph.Reader, params []string, keep EdgeFilter, scan int) (map[string]string, int, bool) {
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
	owners := make(map[string]string, len(params))
	for _, edges := range rows {
		for _, e := range edges {
			if prev, ok := owners[e.From]; ok && prev != e.To {
				owners[e.From] = ""
			} else {
				owners[e.From] = e.To
			}
		}
	}
	var ids []string
	for _, param := range params {
		if id := owners[param]; id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, batch.Scanned, ctx.Err() != nil
	}
	kinds, err := graph.GetNodeKindsByIDsContext(ctx, r, ids)
	if err != nil {
		return nil, batch.Scanned, true
	}
	for param, owner := range owners {
		switch kinds[owner].Kind {
		case graph.KindFunction, graph.KindMethod, graph.KindClosure:
		default:
			delete(owners, param)
		}
	}
	return owners, batch.Scanned, false
}
