package indexer

import (
	"iter"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// fingerprintNeutralReader hides the per-file extraction fingerprints the
// incremental path stamps on file nodes (source_*_fingerprint). They are index
// bookkeeping — a pure function of the file's bytes that decides whether the
// next save may take the delta shortcut — and a whole index never writes
// them, so a strict row comparison has to set them aside to compare content.
type fingerprintNeutralReader struct{ graph.Reader }

func neutralNode(n *graph.Node) *graph.Node {
	if n == nil || len(n.Meta) == 0 {
		return n
	}
	var drop bool
	for k := range n.Meta {
		if strings.HasPrefix(k, "source_") && strings.HasSuffix(k, "_fingerprint") {
			drop = true
			break
		}
	}
	if !drop {
		return n
	}
	c := *n
	c.Meta = make(map[string]any, len(n.Meta))
	for k, v := range n.Meta {
		if strings.HasPrefix(k, "source_") && strings.HasSuffix(k, "_fingerprint") {
			continue
		}
		c.Meta[k] = v
	}
	return &c
}

func neutralNodes(in []*graph.Node) []*graph.Node {
	out := make([]*graph.Node, len(in))
	for i, n := range in {
		out[i] = neutralNode(n)
	}
	return out
}

func (r fingerprintNeutralReader) GetNode(id string) *graph.Node {
	return neutralNode(r.Reader.GetNode(id))
}
func (r fingerprintNeutralReader) GetNodeByQualName(q string) *graph.Node {
	return neutralNode(r.Reader.GetNodeByQualName(q))
}
func (r fingerprintNeutralReader) FindNodesByName(n string) []*graph.Node {
	return neutralNodes(r.Reader.FindNodesByName(n))
}
func (r fingerprintNeutralReader) GetFileNodes(p string) []*graph.Node {
	return neutralNodes(r.Reader.GetFileNodes(p))
}
func (r fingerprintNeutralReader) GetRepoNodes(p string) []*graph.Node {
	return neutralNodes(r.Reader.GetRepoNodes(p))
}
func (r fingerprintNeutralReader) AllNodes() []*graph.Node { return neutralNodes(r.Reader.AllNodes()) }
func (r fingerprintNeutralReader) GetNodesByIDs(ids []string) map[string]*graph.Node {
	in := r.Reader.GetNodesByIDs(ids)
	out := make(map[string]*graph.Node, len(in))
	for k, v := range in {
		out[k] = neutralNode(v)
	}
	return out
}
func (r fingerprintNeutralReader) NodesByKind(k graph.NodeKind) iter.Seq[*graph.Node] {
	return func(yield func(*graph.Node) bool) {
		for n := range r.Reader.NodesByKind(k) {
			if !yield(neutralNode(n)) {
				return
			}
		}
	}
}
