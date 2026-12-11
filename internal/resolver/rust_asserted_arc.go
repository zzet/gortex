package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const rustAssertedArcVia = "rust_assert_arc"

func rustAssertedArcCandidate(e graph.FrameworkCensusEdge) bool {
	return e.Via == rustAssertedArcVia
}

func resolveRustAssertedArc(g graph.Store, cands *frameworkPassCandidates) int {
	stream := g.EdgesByKind(graph.EdgeCalls)
	if cands != nil {
		stream = frameworkEdgeSeq(cands.calls)
	}
	var aliases *rustTypeAliasIndex
	aliasesBuilt := false
	var batch []graph.EdgeReindex
	for e := range stream {
		if e == nil || e.Meta["via"] != rustAssertedArcVia {
			continue
		}
		owner, _ := e.Meta["rust_arc_owner"].(string)
		name, _ := e.Meta["rust_arc_method"].(string)
		caller := g.GetNode(e.From)
		if owner == "" || name == "" || caller == nil || caller.Language != "rust" {
			continue
		}
		if !aliasesBuilt {
			aliases = newRustTypeAliasIndexWithPath(g, rustVariantImportEvidence)
			aliasesBuilt = true
		}
		to, origin, confidence, resolution := graph.UnresolvedMarker+"rust_assert_arc/"+owner+"/"+name, "", 0.0, ""
		if method := rustArcInnerMethod(g, aliases, caller, owner, name); method != nil {
			to, origin, confidence, resolution = method.ID, graph.OriginASTInferred, 0.85, "rust_std_arc_deref"
		}
		if e.To == to && e.Origin == origin && e.Confidence == confidence {
			continue
		}
		oldTo := e.To
		e.To, e.Origin, e.Confidence = to, origin, confidence
		e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, confidence)
		if resolution == "" {
			delete(e.Meta, "resolution")
		} else {
			e.Meta["resolution"] = resolution
		}
		batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
	}
	if len(batch) > 0 {
		g.ReindexEdges(batch)
	}
	return len(batch)
}

func rustArcInnerMethod(g graph.Store, aliases *rustTypeAliasIndex, caller *graph.Node, owner, name string) *graph.Node {
	// Arc's inherent API is associated functions, but trait dispatch can
	// stop at Arc before autoderef. Never guess its common std/blanket
	// trait methods, or any name with a competing in-repo method.
	if rustMayDispatchViaStandardTrait(name) {
		return nil
	}
	if !rustArcImportsIndexed(g, aliases, caller) {
		return nil
	}
	typ := rustNamedTypeInScope(g, aliases, caller, owner)
	if typ == nil || typ.Meta["type_flavor"] != "struct" {
		return nil
	}
	ctor := rustAssertedFieldMethod(g, typ, "new")
	if ctor == nil || (ctor.Meta["rust_returns_self"] != true && ctor.Meta["return_type"] != "Self") || ctor.Meta["is_async"] == true {
		return nil
	}
	method := rustAssertedFieldMethod(g, typ, name)
	if method == nil {
		return nil
	}
	for _, n := range g.FindNodesByNameInRepo(name, caller.RepoPrefix) {
		if n != nil && n.Language == "rust" && n.Kind == graph.KindMethod && n.ID != method.ID {
			return nil
		}
	}
	return method
}

// Names that can select a standard or blanket trait method before a
// receiver proof reaches an inherent method.
func rustMayDispatchViaStandardTrait(name string) bool {
	switch name {
	case "as_ref", "borrow", "borrow_mut", "cause", "clamp", "clone", "clone_from", "clone_into", "cmp", "deref", "description", "eq", "fmt", "ge", "gt", "hash",
		"into", "le", "lt", "max", "min", "ne", "partial_cmp", "poll", "poll_next", "source", "to_owned", "to_string", "try_into", "type_id":
		return true
	}
	return false
}

// A trait imported from a crate outside the repository can have a blanket
// impl whose method is found on the Arc before autoderef reaches the inner
// type, and its methods are not indexed for the competitor check. Accept only
// std, core and alloc (their wrapper methods are denied by name), local paths
// and this package's own library.
func rustArcImportsIndexed(g graph.Store, aliases *rustTypeAliasIndex, caller *graph.Node) bool {
	if aliases == nil {
		return true
	}
	key := rustAliasKey{repo: caller.RepoPrefix, file: caller.FilePath}
	if aliases.opaqueUses[key] {
		return false
	}
	library := ""
	if root, integration := rustIntegrationTestRoot(caller.FilePath); integration {
		if manifest := g.GetNode(path.Join(root, "Cargo.toml")); manifest != nil && manifest.RepoPrefix == caller.RepoPrefix {
			library, _ = manifest.Meta["cargo_library_name"].(string)
		}
	}
	for _, use := range aliases.uses[key] {
		switch head, _, _ := strings.Cut(use.source, "::"); head {
		case "std", "core", "alloc", "crate", "self", "super":
		default:
			if library == "" || head != library {
				return false
			}
		}
	}
	return true
}
