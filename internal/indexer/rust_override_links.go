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
	var open []string
	for _, n := range fresh {
		if n == nil {
			continue
		}
		if _, was := known[n.ID]; was {
			continue
		}
		if stringMeta(n.Meta, "trait_decl") == "true" {
			open = append(open, graph.UnresolvedMarker+stringMeta(n.Meta, "receiver")+"."+n.Name)
		}
		if n.Kind == graph.KindMethod {
			// The first call in x.first().size() waits under *.first.
			open = append(open, graph.UnresolvedMarker+"*."+n.Name, graph.UnresolvedMarker+graph.RustOpaqueMacroSelectorPrefix+n.Name)
		}
	}
	if len(open) == 0 {
		return nil
	}
	files := make(map[string]struct{})
	for _, edges := range graph.InEdgesByNodeIDsOfKinds(idx.graph, open, []graph.EdgeKind{graph.EdgeOverrides, graph.EdgeCalls}) {
		for _, e := range edges {
			if e == nil || e.FilePath == graphPath || e.Kind == graph.EdgeCalls && e.Meta["via_macro"] == nil {
				continue
			}
			if idx.repoPrefix == "" || strings.HasPrefix(e.FilePath, idx.repoPrefix+"/") {
				files[e.FilePath] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(files))
}
