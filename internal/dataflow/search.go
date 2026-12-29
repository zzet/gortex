package dataflow

import (
	"context"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

type flowSearch struct {
	*Engine
	ctx     context.Context
	minTier string
	out     map[string][]*graph.Edge

	readBudget int
}

type sinkWalk struct {
	sinkID   string
	dist     map[string]int
	frontier []string
	depth    int
}

func (e *Engine) newFlowSearch(ctx context.Context, minTier string) *flowSearch {
	return &flowSearch{Engine: e, ctx: ctx, minTier: minTier, out: map[string][]*graph.Edge{}, readBudget: e.readBudget}
}

func newSinkWalk(sinkID string) *sinkWalk {
	return &sinkWalk{sinkID: sinkID, dist: map[string]int{sinkID: 0}, frontier: []string{sinkID}}
}

func (w *sinkWalk) distance(near map[string]int, id string) (int, bool) {
	if d, ok := w.dist[id]; ok {
		return d, true
	}
	d, ok := near[id]
	return d, ok
}

func (w *sinkWalk) within(near map[string]int, id string, hops int) bool {
	d, ok := w.distance(near, id)
	return ok && d <= hops
}

func (s *flowSearch) follows(ed *graph.Edge) bool {
	return graph.IsDataflowKind(ed.Kind) && (s.minTier == "" || graph.MeetsMinTier(edgeOrigin(ed), s.minTier))
}

func (s *flowSearch) outEdges(id string) ([]*graph.Edge, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if out, ok := s.out[id]; ok {
		return out, nil
	}
	out := slices.DeleteFunc(s.g.GetOutEdges(id), func(ed *graph.Edge) bool { return !s.follows(ed) })
	// maxPaths stops the walk, so the order edges are followed in
	// decides which paths come back.
	query.SortEdgesForPage(out)
	s.out[id] = out
	return out, nil
}

func (s *flowSearch) grow(w *sinkWalk) error {
	var next []string
	for _, id := range w.frontier {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		for _, ed := range s.g.GetInEdges(id) {
			if _, ok := w.dist[ed.From]; ok || !s.follows(ed) {
				continue
			}
			w.dist[ed.From] = w.depth + 1
			next = append(next, ed.From)
		}
	}
	w.frontier = next
	w.depth++
	return nil
}

func (s *flowSearch) reach(sourceID string, w *sinkWalk, maxDepth int) (map[string]int, error) {
	frontier := []string{sourceID}
	seen := map[string]bool{sourceID: true, w.sinkID: true}
	var expanded []string
	for depth := 0; len(frontier) > 0 && len(w.frontier) > 0 && depth < maxDepth-w.depth; {
		if len(frontier) > len(w.frontier) {
			if err := s.grow(w); err != nil {
				return nil, err
			}
			continue
		}
		var next []string
		for _, id := range frontier {
			out, err := s.outEdges(id)
			if err != nil {
				return nil, err
			}
			expanded = append(expanded, id)
			for _, ed := range out {
				if !seen[ed.To] {
					seen[ed.To] = true
					next = append(next, ed.To)
				}
			}
		}
		frontier = next
		depth++
	}

	near := map[string]int{}
	for d := w.depth + 1; d < maxDepth; d++ {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		var found []string
		for _, id := range expanded {
			if _, ok := w.distance(near, id); ok {
				continue
			}
			if slices.ContainsFunc(s.out[id], func(ed *graph.Edge) bool {
				next, ok := w.distance(near, ed.To)
				return ok && next == d-1
			}) {
				found = append(found, id)
			}
		}
		if len(found) == 0 {
			break
		}
		for _, id := range found {
			near[id] = d
		}
	}
	return near, nil
}
