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

// isSharedNode reports whether n is one node that several files state: an
// annotation, the license of the files under it, or a CODEOWNERS owner. The
// last two carry the path of one of their files, like an annotation.
func isSharedNode(n *graph.Node) bool {
	if n == nil {
		return false
	}
	return n.Kind == graph.KindLicense || graph.IsCodeownersOwner(n) || isSharedAnnotationNode(n)
}

// sharedNodeLinks returns the links that can keep node. An owner points at its
// files; an annotation and a license are pointed at by theirs.
func sharedNodeLinks(node *graph.Node, in, out map[string][]*graph.Edge) []*graph.Edge {
	if node.Kind == graph.KindTeam {
		return out[node.ID]
	}
	return in[node.ID]
}

// statesSharedNode reports whether a file states its shared node through e. A
// person's authored links are not such a statement: blame adds them, no parse.
func statesSharedNode(e *graph.Edge) bool {
	switch e.Kind {
	case graph.EdgeAnnotated, graph.EdgeLicensedAs, graph.EdgeOwns:
		return e.FilePath != ""
	}
	return false
}

// carrySharedNode returns the links of node that survive the eviction of its
// file, and the copy of node to write back with them. The copy is owned by the
// smallest surviving use (path, then line), as in a whole index. survives is
// asked with the end of the link that is not node. statedAt is the smallest path
// of a re-parsed file that states the node itself, or empty: when it is smaller
// than every surviving use, that file's own copy wins and the links are returned
// without a node. The same happens when no surviving link states the node but a
// re-parsed file does. With neither both results are nil and the node goes away.
// fileNode reads the new owner's file node.
func carrySharedNode(
	node *graph.Node,
	links []*graph.Edge,
	survives func(end string, e *graph.Edge) bool,
	statedAt string,
	fileNode func(id string) *graph.Node,
) (carried []*graph.Edge, owner *graph.Node) {
	var first *graph.Edge
	for _, e := range links {
		if e == nil {
			continue
		}
		end := e.From
		if end == node.ID {
			end = e.To
		}
		if !survives(end, e) {
			continue
		}
		carried = append(carried, e)
		if !statesSharedNode(e) {
			continue
		}
		if first == nil || e.FilePath < first.FilePath || (e.FilePath == first.FilePath && e.Line < first.Line) {
			first = e
		}
	}
	if statedAt != "" && (first == nil || statedAt < first.FilePath) {
		return carried, nil
	}
	if first == nil {
		return nil, nil
	}
	moved := *node
	moved.Meta = maps.Clone(node.Meta)
	moved.FilePath, moved.StartLine, moved.EndLine = first.FilePath, first.Line, first.Line
	if !isSharedAnnotationNode(node) {
		// An annotation is per language; these take the language of their file.
		if file := fileNode(first.FilePath); file != nil {
			moved.Language = file.Language
		}
	}
	return carried, &moved
}

// statedSharedNodes maps each shared node that the re-parsed
// files of stages state to the smallest path among those files. It is the
// source of carrySharedNode's statedAt.
func statedSharedNodes(stages []*incrementalBatchStage) map[string]string {
	stated := make(map[string]string)
	for _, stage := range stages {
		for _, n := range extractionNodes(stage.result) {
			if !isSharedNode(n) {
				continue
			}
			if at, ok := stated[n.ID]; !ok || stage.graphPath < at {
				stated[n.ID] = stage.graphPath
			}
		}
	}
	return stated
}

// edgesTouching returns the edges with an end in nodes.
func edgesTouching(edges []*graph.Edge, nodes []*graph.Node) []*graph.Edge {
	ids := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		ids[n.ID] = struct{}{}
	}
	var out []*graph.Edge
	for _, e := range edges {
		if e == nil {
			continue
		}
		_, to := ids[e.To]
		_, from := ids[e.From]
		if to || from {
			out = append(out, e)
		}
	}
	return out
}

func (idx *Indexer) indexSharedNodes(stages []*incrementalBatchStage) {
	idx.updateIncrementalSearch(stages)
	idx.upsertIncrementalFTS(stages)
}

func (s *incrementalBatchStage) searchNodes() []*graph.Node {
	return append(slices.Clip(extractionNodes(s.result)), s.sharedNodes...)
}
