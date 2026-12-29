package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// resolveCSharpAttribute binds an attribute to an attribute class. C# allows
// [Checked] to name either Checked or CheckedAttribute, but never an ordinary
// class named Checked.
func (r *Resolver) resolveCSharpAttribute(e *graph.Edge, name string, stats *ResolveStats) {
	repo := r.callerRepoPrefix(e)
	var candidates []*graph.Node
	for _, candidateName := range []string{name + "Attribute", name} {
		for _, c := range r.cachedFindNodesByNameInRepoForEdge(candidateName, repo, e) {
			if c != nil && c.Kind == graph.KindType && c.Language == "csharp" && r.csharpIsAttributeClass(c) {
				candidates = append(candidates, c)
			}
		}
	}
	if narrowed := r.csharpNarrowByNamespace(e, candidates); len(narrowed) > 0 {
		candidates = narrowed
	}
	if best := bestTypeCandidate(candidates, r.dirFor(e.FilePath)); best != nil {
		e.To = best.ID
		stats.Resolved++
		return
	}
	stats.Unresolved++
}

// csharpIsAttributeClass follows the declared base types. Inheritance edges
// may still be unresolved while this pass runs, so both forms are handled.
func (r *Resolver) csharpIsAttributeClass(n *graph.Node) bool {
	seen := map[string]bool{}
	queue := []*graph.Node{n}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == nil || seen[cur.ID] || cur.Kind != graph.KindType || cur.Language != "csharp" {
			continue
		}
		seen[cur.ID] = true
		for _, edge := range r.graph.GetOutEdges(cur.ID) {
			if edge == nil || edge.Kind != graph.EdgeExtends {
				continue
			}
			base := r.cachedGetNode(edge.To)
			var label string
			if base != nil {
				label = base.Name
			} else if fqn, _ := edge.Meta["target_fqn"].(string); fqn != "" {
				label = fqn
			} else {
				label = graph.UnresolvedName(edge.To)
				if label == "" {
					label = strings.TrimPrefix(edge.To, "external::")
				}
			}
			if i := strings.IndexByte(label, '<'); i >= 0 {
				label = label[:i]
			}
			short := label[strings.LastIndexAny(label, ".:")+1:]
			short = strings.TrimPrefix(strings.TrimSpace(short), "@")

			if base != nil {
				queue = append(queue, base)
				if base.Kind == graph.KindType {
					continue
				}
			}
			// An external base commonly carries the Attribute suffix even
			// when its declaration is outside the indexed project.
			if short == "Attribute" || strings.HasSuffix(short, "Attribute") {
				return true
			}
			if base == nil && short != "" {
				for _, parent := range r.cachedFindNodesByNameInRepoForEdge(short, cur.RepoPrefix, edge) {
					if parent != nil && parent.Kind == graph.KindType && parent.Language == "csharp" {
						queue = append(queue, parent)
					}
				}
			}
		}
	}
	return false
}

// csharpAttributeAliasKeys returns the short attribute spellings waiting for a
// C# type declared with the Attribute suffix.
func csharpAttributeAliasKeys(n *graph.Node) []string {
	if n == nil || n.Kind != graph.KindType || n.Language != "csharp" {
		return nil
	}
	short, ok := strings.CutSuffix(n.Name, "Attribute")
	if !ok || short == "" {
		return nil
	}
	keys := []string{graph.UnresolvedMarker + short}
	repo := n.RepoPrefix
	if repo == "" {
		repo = graph.RepoPrefixOfID(n.ID)
	}
	if repo != "" {
		keys = append(keys, repo+"::"+graph.UnresolvedMarker+short)
	}
	return keys
}
