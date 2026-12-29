package indexer

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// callsOfLostSupertypes opens the calls that a Java type sent to a method it
// inherited, if the batch removes the type or changes its supertypes. The method
// itself stays, so nothing else would decide these calls again. It reads nothing
// for a batch that keeps every supertype.
func callsOfLostSupertypes(g graph.Store, prior, fresh []*graph.Node, callerSurvives func(*graph.Edge) bool) []graph.EdgeReindex {
	now := make(map[string]string)
	for _, n := range fresh {
		if n != nil && n.Language == "java" {
			now[n.ID] = stringMeta(n.Meta, "java_supers")
		}
	}
	methods := make(map[string]*graph.Node)
	var ids []string
	lost := make(map[string]bool) // the names of these types and of the ones below them
	for _, n := range prior {
		if n == nil || n.Language != "java" || stringMeta(n.Meta, "java_supers") == "" || now[n.ID] == stringMeta(n.Meta, "java_supers") {
			continue
		}
		addWithSubtypes(g, n, lost)
		for _, m := range resolver.JavaInheritedMethods(g, n) {
			if methods[m.ID] == nil {
				methods[m.ID] = m
				ids = append(ids, m.ID)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	in := graph.InEdgesByNodeIDsOfKinds(g, ids, []graph.EdgeKind{graph.EdgeCalls})
	var moves []graph.EdgeReindex
	for _, id := range ids {
		for _, edge := range in[id] {
			if edge == nil || !callerSurvives(edge) {
				continue
			}
			receiver, _, _ := strings.Cut(stringMeta(edge.Meta, "java_type"), "\n")
			if !lost[receiver[strings.LastIndexByte(receiver, '.')+1:]] {
				continue
			}
			moves = append(moves, graph.EdgeReindex{Edge: edge, OldTo: edge.To})
			graph.StashRestubProvenance(edge)
			edge.To = graph.UnresolvedMarker + "*." + methods[id].Name
		}
	}
	return moves
}

// addWithSubtypes adds the names of a Java type and of the types that extend or
// implement it, directly or through others.
func addWithSubtypes(g graph.Store, start *graph.Node, names map[string]bool) {
	seen := map[string]bool{start.ID: true}
	names[start.Name] = true
	for level := []string{start.ID}; len(level) > 0; {
		var next []string
		for _, edges := range graph.InEdgesByNodeIDsOfKinds(g, level, []graph.EdgeKind{graph.EdgeReferences}) {
			for _, edge := range edges {
				if edge == nil || edge.Meta["ref_context"] != "inherit" || seen[edge.From] {
					continue
				}
				seen[edge.From] = true
				next = append(next, edge.From)
				names[edge.From[strings.LastIndexByte(edge.From, ':')+1:]] = true
			}
		}
		level = next
	}
}
