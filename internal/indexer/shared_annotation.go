package indexer

import (
	"maps"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// isSharedAnnotationNode reports whether n is the one node that all uses of an
// annotation share. It carries the path of the file whose copy was kept, but
// belongs to every file that uses it.
func isSharedAnnotationNode(n *graph.Node) bool {
	if n == nil || n.Kind != graph.KindType || !strings.Contains(n.ID, "annotation::") {
		return false
	}
	synthetic, _ := n.Meta["synthetic"].(bool)
	return synthetic
}

// carrySharedAnnotation returns the links into node that survive the eviction of
// its file, and the copy of node to write back with them. The copy is owned by
// the smallest surviving use (path, then line), as in a whole index. statedAt is
// the smallest path of a re-parsed file that states the annotation itself, or
// empty: when it is smaller than every surviving use, that file's own copy wins
// and the links are returned without a node. With no surviving use both results
// are nil and the node goes away.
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

// statedSharedAnnotations maps each shared annotation node that the re-parsed
// files of stages state to the smallest path among those files. It is the
// source of carrySharedAnnotation's statedAt.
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
