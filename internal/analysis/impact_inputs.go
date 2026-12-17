package analysis

import (
	"context"
	"errors"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

// StructuralImpactIDs selects automatic seeds when the change inventory only
// supplies IDs. Missing nodes (notably deletions) are not evidence of a binding.
func StructuralImpactIDs(ctx context.Context, r graph.Reader, ids []string) ([]string, error) {
	unique := dedupStrings(ids)
	if len(unique) == 0 {
		return unique, ctx.Err()
	}
	kinds, err := graph.GetNodeKindsByIDsContext(ctx, r, unique)
	if err != nil {
		return nil, err
	}
	seeds := unique[:0]
	for _, id := range unique {
		if !reach.IsImpactBinding(kinds[id].Kind) {
			seeds = append(seeds, id)
		}
	}
	return seeds, nil
}

// ImpactNeighborLimit bounds the separate one-hop structural signals. They
// aren't a second reach walk and don't consume the impact tier display cap.
const ImpactNeighborLimit = 5000

// ImpactFanIn counts distinct non-self callers and references to each structural
// target. Unlike generic hotspot counts, binding sources are not callers.
// A non-nil error means the counts are at most a partial observation.
func ImpactFanIn(ctx context.Context, r graph.Reader, ids []string) (map[string]int, error) {
	direct, err := impactDirectInputs(ctx, r, ids, nil, nil)
	return direct.fanIn, err
}

type impactDirect struct {
	fanIn   map[string]int
	covered map[string]bool
}

// The risk gate only needs fan-in. PR scoring uses the same bounded batch for
// coverage and, when requested, the grouped caller/test evidence.
func impactDirectInputs(ctx context.Context, r graph.Reader, ids []string, changes *prInventory, blast *PRBlast) (impactDirect, error) {
	var out impactDirect
	if len(ids) == 0 {
		return out, ctx.Err()
	}
	batch, err := graph.ReadImpactEdges(ctx, r, ids, graph.ImpactEdgeQuery{
		Limit: ImpactNeighborLimit, ScanLimit: ImpactNeighborLimit,
		Accept: func(k graph.EdgeKind) bool {
			return k == graph.EdgeCalls || k == graph.EdgeReferences ||
				(changes != nil && k == graph.EdgeTests) || (blast != nil && k == graph.EdgeMatches)
		},
	})
	var sources []string
	for _, edges := range batch.Rows {
		for _, e := range edges {
			sources = append(sources, e.From)
		}
	}
	if len(sources) > 0 {
		kinds, kindErr := graph.GetNodeKindsByIDsContext(ctx, r, sources)
		if kindErr != nil {
			return out, kindErr
		}
		out.fanIn = make(map[string]int, len(batch.Rows))
		// Rows are grouped by target, so the last target seen for each
		// source suffices to deduplicate call sites and references.
		lastTarget := make(map[string]string)
		for id, edges := range batch.Rows {
			for _, e := range edges {
				from := kinds[e.From]
				if e.From == "" || e.From == id || reach.IsImpactBinding(from.Kind) {
					continue
				}
				var changed bool
				if changes != nil {
					kind, known := changes.kinds[e.From]
					if reach.IsImpactBinding(kind) {
						continue
					}
					changed = known
				}
				switch e.Kind {
				case graph.EdgeTests:
					if out.covered == nil {
						out.covered = make(map[string]bool)
					}
					out.covered[id] = true
					if blast != nil {
						blast.TestIDs = append(blast.TestIDs, e.From)
					}
					continue
				case graph.EdgeCalls, graph.EdgeReferences:
					if lastTarget[e.From] != id {
						lastTarget[e.From] = id
						out.fanIn[id]++
					}
				}
				// Cross-service matches belong in the PR's caller grouping,
				// but only calls and references count towards fan-in.
				if blast != nil && !changed && from.FilePath != "" && reach.TierNode(from.Kind, e.Kind) {
					if blast.CallersByFile[from.FilePath] == nil {
						blast.CallersByFile[from.FilePath] = make(map[string]bool)
					}
					blast.CallersByFile[from.FilePath][e.From] = true
				}
			}
		}
	}
	if err != nil {
		return out, err
	}
	if batch.Truncated {
		return out, errors.New("impact neighbor scan incomplete")
	}
	return out, ctx.Err()
}
