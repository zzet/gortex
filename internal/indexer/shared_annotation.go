package indexer

import (
	"maps"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

func isSharedAnnotationNode(n *graph.Node) bool {
	if n == nil || n.Kind != graph.KindType || !strings.Contains(n.ID, "annotation::") {
		return false
	}
	synthetic, _ := n.Meta["synthetic"].(bool)
	return synthetic
}

func carrySharedAnnotation(
	node *graph.Node,
	links []*graph.Edge,
	survives func(*graph.Edge) bool,
	statedAt string,
) (carried []*graph.Edge, owner *graph.Node) {
	var first *graph.Edge
	for _, e := range links {
		if e == nil || !survives(e) {
			continue
		}
		carried = append(carried, e)
		if e.Kind != graph.EdgeAnnotated || e.FilePath == "" {
			continue
		}
		if first == nil || e.FilePath < first.FilePath || (e.FilePath == first.FilePath && e.Line < first.Line) {
			first = e
		}
	}
	if first == nil {
		return nil, nil
	}
	if statedAt != "" && statedAt < first.FilePath {
		return carried, nil
	}
	moved := *node
	moved.Meta = maps.Clone(node.Meta)
	moved.FilePath, moved.StartLine, moved.EndLine = first.FilePath, first.Line, first.Line
	return carried, &moved
}

func statedSharedAnnotations(stages []*incrementalBatchStage) map[string]string {
	stated := make(map[string]string)
	for _, stage := range stages {
		for _, n := range extractionNodes(stage.result) {
			if !isSharedAnnotationNode(n) {
				continue
			}
			if at, ok := stated[n.ID]; !ok || stage.graphPath < at {
				stated[n.ID] = stage.graphPath
			}
		}
	}
	return stated
}

func edgesInto(edges []*graph.Edge, nodes []*graph.Node) []*graph.Edge {
	into := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		into[n.ID] = struct{}{}
	}
	var out []*graph.Edge
	for _, e := range edges {
		if e == nil {
			continue
		}
		if _, ok := into[e.To]; ok {
			out = append(out, e)
		}
	}
	return out
}

func (idx *Indexer) indexSharedAnnotations(stages []*incrementalBatchStage) {
	idx.updateIncrementalSearch(stages)
	idx.upsertIncrementalFTS(stages)
}

func (s *incrementalBatchStage) searchNodes() []*graph.Node {
	return append(slices.Clip(extractionNodes(s.result)), s.sharedNodes...)
}
