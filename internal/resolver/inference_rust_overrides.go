package resolver

import (
	"maps"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

type rustOverrideParent struct{ from, to string }

// Rust trait and supertrait relations alone do not prove a method override.
// Use the extractor's own open method edge as a witness, including when a
// later same-named inherent method won the generic member-name projection.
// The type-level relation is a fallback, not proof of Rust path resolution:
// preserve the original spelling for the subsequent scope pass to refine.
func (r *Resolver) bindRustOverrideParents(parents []rustOverrideParent) int {
	if len(parents) == 0 {
		return 0
	}
	ids := make(map[string]bool)
	sources := make(map[string]bool)
	for _, p := range parents {
		ids[p.from] = true
		ids[p.to] = true
		sources[p.from] = true
	}
	typeIDs := sortedFrontierIDs(ids)
	incoming := graph.InEdgesByNodeIDsOfKinds(r.graph, typeIDs, []graph.EdgeKind{graph.EdgeMemberOf})
	childIDs := make(map[string]bool)
	for id := range sources {
		for _, e := range incoming[id] {
			if e != nil {
				childIDs[e.From] = true
			}
		}
	}
	out := graph.OutEdgesByNodeIDsOfKinds(r.graph, sortedFrontierIDs(childIDs), []graph.EdgeKind{graph.EdgeOverrides})
	// Warm passes with no pending explicit overrides need no declaration
	// payloads. Read only candidate children and the parent members they
	// might bind to, not every same-named inherent method's metadata.
	memberIDs := make(map[string]bool)
	for id, edges := range out {
		for _, e := range edges {
			if e != nil && graph.IsUnresolvedTarget(e.To) {
				memberIDs[id] = true
				break
			}
		}
	}
	if len(memberIDs) == 0 {
		return 0
	}
	for _, p := range parents {
		for _, e := range incoming[p.to] {
			if e != nil {
				memberIDs[e.From] = true
			}
		}
	}
	// Consult every implements parent of the selected source types, even in a
	// frontier pass. A single frontier endpoint is not proof that another
	// declared parent with the same name does not exist outside the frontier.
	parentEdges := graph.OutEdgesByNodeIDsOfKinds(r.graph, sortedFrontierIDs(sources), []graph.EdgeKind{graph.EdgeImplements})
	allTypeIDs := maps.Clone(ids)
	for _, edges := range parentEdges {
		for _, e := range edges {
			if e != nil && !graph.IsUnresolvedTarget(e.To) {
				allTypeIDs[e.To] = true
			}
		}
	}
	types := r.graph.GetNodesByIDs(sortedFrontierIDs(allTypeIDs))
	uniqueParents := make(map[string]map[string]string, len(sources))
	for id, edges := range parentEdges {
		byName := make(map[string]string)
		for _, e := range edges {
			if e == nil {
				continue
			}
			target := types[e.To]
			if target == nil || target.Kind != graph.KindInterface || target.Language != "rust" {
				continue
			}
			if prior, seen := byName[target.Name]; !seen {
				byName[target.Name] = target.ID
			} else if prior != target.ID {
				byName[target.Name] = ""
			}
		}
		uniqueParents[id] = byName
	}
	methods := r.graph.GetNodesByIDs(sortedFrontierIDs(memberIDs))
	type candidate struct {
		edge      *graph.Edge
		to        string
		ambiguous bool
	}
	candidates := make(map[graph.EdgeIdentity]candidate)
	for _, p := range parents {
		trait := types[p.to]
		if trait == nil || uniqueParents[p.from][trait.Name] != p.to {
			continue
		}
		byName := make(map[string]string)
		ambiguous := make(map[string]bool)
		for _, e := range incoming[p.to] {
			if e == nil {
				continue
			}
			m := methods[e.From]
			if m == nil || m.Kind != graph.KindMethod || m.Language != "rust" {
				continue
			}
			if old := byName[m.Name]; old != "" && old != m.ID {
				ambiguous[m.Name] = true
			}
			byName[m.Name] = m.ID
		}
		for _, e := range incoming[p.from] {
			if e == nil {
				continue
			}
			m := methods[e.From]
			if m == nil || m.Kind != graph.KindMethod || m.Language != "rust" {
				continue
			}
			target := byName[m.Name]
			if target == "" || target == m.ID || ambiguous[m.Name] {
				continue
			}
			// A qualified explicit path that scope resolution could not prove must
			// not be reduced to the basename of an unrelated local declaration.
			if raw, _ := m.Meta["rust_impl_trait"].(string); strings.Contains(rustBaseTypeName(raw), "::") {
				continue
			}
			for _, edge := range out[m.ID] {
				if edge == nil || edge.Kind != graph.EdgeOverrides || !graph.IsUnresolvedTarget(edge.To) {
					continue
				}
				name, method, ok := parseRustOverrideTarget(edge.To)
				if !ok || name != trait.Name || method != m.Name ||
					r.rustExampleMismatch(m.RepoPrefix, m.FilePath, methods[target].FilePath) {
					continue
				}
				key := graph.EdgeIdentityFor(edge)
				c := candidates[key]
				if c.edge != nil && c.to != target {
					c.ambiguous = true
				} else if c.edge == nil {
					c.edge = edge
					c.to = target
				}
				candidates[key] = c
			}
		}
	}
	keys := make([]graph.EdgeIdentity, 0, len(candidates))
	for k, c := range candidates {
		if !c.ambiguous {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.From != b.From {
			return a.From < b.From
		}
		if a.To != b.To {
			return a.To < b.To
		}
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		return a.Line < b.Line
	})
	batch := make([]graph.EdgeReindex, 0, len(keys))
	for _, key := range keys {
		c := candidates[key]
		e := *c.edge
		e.Meta = maps.Clone(e.Meta)
		if e.Meta == nil {
			e.Meta = make(map[string]any)
		}
		e.Meta[graph.MetaRustOverrideFallback] = e.To
		e.To = c.to
		e.Origin = graph.OriginASTInferred
		e.Confidence = 1
		e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
		batch = append(batch, graph.EdgeReindex{Edge: &e, OldTo: key.To})
	}
	if len(batch) > 0 {
		r.graph.ReindexEdges(batch)
	}
	return len(batch)
}
