package indexer

import (
	"maps"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// rustOverride reports a link from a method of a Rust impl block to the trait
// method it implements. The impl block names the trait, so the link holds while
// both methods exist, whatever else the trait's file declares. The hierarchy
// inference does not find it again when the type is declared in another file
// than the impl block, or in another crate.
func rustOverride(e *graph.Edge) bool {
	return e != nil && e.Kind == graph.EdgeOverrides && strings.HasSuffix(e.FilePath, ".rs") && !graph.IsUnresolvedTarget(e.To)
}

// openRustOverride gives a link whose trait method goes away the open target
// the extractor writes. It returns nil for a link that was only inferred: the
// impl block names another trait or none, and has its own link if it names one.
func openRustOverride(g graph.Reader, e *graph.Edge, target *graph.Node) *graph.EdgeReindex {
	from := g.GetNode(e.From)
	if from == nil {
		return nil
	}
	// The name the impl block uses, without the path and the type arguments.
	trait, _, _ := strings.Cut(stringMeta(from.Meta, "rust_impl_trait"), "<")
	trait = strings.TrimSpace(trait[strings.LastIndex(trait, ":")+1:])
	if trait == "" || stringMeta(e.Meta, "rust_resolution") == "" && trait != stringMeta(target.Meta, "receiver") {
		return nil
	}
	move := &graph.EdgeReindex{Edge: e, OldTo: e.To}
	e.To = graph.UnresolvedMarker + trait + "." + target.Name
	e.CrossRepo = false
	e.Origin, e.Tier, e.Confidence, e.ConfidenceLabel = "", "", 0, ""
	delete(e.Meta, "rust_resolution")
	delete(e.Meta, graph.MetaRustOverrideFallback)
	return move
}

// A macro chain can cross files. When a method in the middle changes,
// revisit selectors of the same caller even if their targets did not change.
type rustMacroHops map[string][]string

func (h *rustMacroHops) note(e *graph.Edge, n *graph.Node, callers *[]string) {
	if n.Kind != graph.KindMethod || e.Kind != graph.EdgeCalls || e.Meta["via_macro"] == nil || !strings.HasSuffix(e.FilePath, ".rs") {
		return
	}
	if *h == nil {
		*h = make(rustMacroHops)
	}
	(*h)[e.From] = append((*h)[e.From], n.Name)
	if callers != nil {
		*callers = append(*callers, e.FilePath)
	}
}

// park skips in-edges handled by the replacement itself. The receiver
// expression records the successive hops, including through local aliases.
func (h rustMacroHops) park(g graph.Reader, evicted map[string]struct{}, moves []graph.EdgeReindex) []graph.EdgeReindex {
	if len(h) == 0 {
		return moves
	}
	ids := slices.Sorted(maps.Keys(h))
	calls := graph.OutEdgesByNodeIDsOfKinds(g, ids, []graph.EdgeKind{graph.EdgeCalls})
	for _, id := range ids {
		for _, e := range calls[id] {
			if e == nil || e.Meta["rust_macro_selector"] == nil || graph.IsUnresolvedTarget(e.To) {
				continue
			}
			if _, replaced := evicted[e.To]; replaced {
				continue
			}
			for hop := range strings.SplitSeq(stringMeta(e.Meta, "rust_recv_expr"), ".") {
				// Match declaration names, not field or unwrap markers.
				name, _, _ := strings.Cut(hop, "#field")
				if slices.Contains(h[id], strings.TrimSuffix(name, "?")) {
					moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: e.To})
					parkRustMacroSelector(e)
					break
				}
			}
		}
	}
	return moves
}

// The name pass never sees opaque stubs. Let Rust scope re-prove the
// whole chain without a prior-target shortcut.
func parkRustMacroSelector(e *graph.Edge) {
	e.To = graph.UnresolvedMarker + stringMeta(e.Meta, "rust_macro_selector")
	e.CrossRepo = false
	e.Origin, e.Tier, e.Confidence, e.ConfidenceLabel = "", "", 0, ""
	delete(e.Meta, "rust_resolution")
}

// filesWaitingForRustMethods finds callers to revisit in Rust scope when
// a new method can satisfy an override or a missing hop in a macro chain.
func (idx *Indexer) filesWaitingForRustMethods(graphPath string, prior, fresh []*graph.Node) []string {
	if !strings.HasSuffix(graphPath, ".rs") {
		return nil
	}
	known := make(map[string]struct{}, len(prior))
	for _, n := range prior {
		if n != nil {
			known[n.ID] = struct{}{}
		}
	}
	var traits, methods []string
	for _, n := range fresh {
		if n == nil {
			continue
		}
		if _, was := known[n.ID]; was {
			continue
		}
		if stringMeta(n.Meta, "trait_decl") == "true" {
			traits = append(traits, graph.UnresolvedMarker+stringMeta(n.Meta, "receiver")+"."+n.Name)
		}
		if n.Kind == graph.KindMethod {
			// The first call in x.first().size() waits under *.first.
			methods = append(methods, graph.UnresolvedMarker+"*."+n.Name, graph.UnresolvedMarker+graph.RustOpaqueMacroSelectorPrefix+n.Name)
		}
	}
	if len(methods)+len(traits) == 0 {
		return nil
	}
	files := make(map[string]struct{})
	collect := func(in map[string][]*graph.Edge) {
		for _, edges := range in {
			for _, e := range edges {
				if e == nil || e.FilePath == graphPath || e.Kind == graph.EdgeCalls && e.Meta["via_macro"] == nil {
					continue
				}
				if idx.repoPrefix == "" || strings.HasPrefix(e.FilePath, idx.repoPrefix+"/") {
					files[e.FilePath] = struct{}{}
				}
			}
		}
	}
	if len(traits) > 0 {
		collect(graph.InEdgesByNodeIDsOfKinds(idx.graph, traits, []graph.EdgeKind{graph.EdgeOverrides}))
	}
	if len(methods) > 0 {
		if reader, ok := idx.graph.(graph.CallCandidateReader); ok {
			collect(reader.GetCallCandidatesByTargetIDs(methods, "via_macro"))
		} else {
			collect(graph.InEdgesByNodeIDsOfKinds(idx.graph, methods, []graph.EdgeKind{graph.EdgeCalls}))
		}
	}
	return slices.Sorted(maps.Keys(files))
}
