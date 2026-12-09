package resolver

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const rustLibraryResultVia = "rust_library_result"

func rustLibraryResultCandidate(edge graph.FrameworkCensusEdge) bool {
	return edge.Via == rustLibraryResultVia
}

// Re-evaluate the proof even if the caller did not change: a manifest,
// re-export, or method signature may have changed independently.
func resolveRustLibraryResultReceivers(g graph.Store, cands *frameworkPassCandidates, aliases func() *rustTypeAliasIndex) int {
	stream := g.EdgesByKind(graph.EdgeCalls)
	if cands != nil {
		stream = frameworkEdgeSeq(cands.calls)
	}
	var batch []graph.EdgeReindex
	for e := range stream {
		if e == nil || e.Meta["via"] != rustLibraryResultVia {
			continue
		}
		owner, _ := e.Meta["rust_library_owner"].(string)
		factory, _ := e.Meta["rust_library_factory"].(string)
		method, _ := e.Meta["rust_library_method"].(string)
		stub := graph.UnresolvedMarker + "rust_library_result/" + owner + "/" + factory + "/" + method
		if owner == "" || factory == "" || method == "" {
			continue
		}
		to, origin, resolution, conf := stub, "", "", 0.0
		if e.Meta["rust_library_lexical"] == true {
			caller := g.GetNode(e.From)
			if typ := rustLibraryResultOwner(g, aliases(), caller, owner); typ != nil {
				if target := rustLibraryResultMethod(g, caller, typ, factory, method); target != "" {
					to, origin, resolution, conf = target, graph.OriginASTInferred, "rust_library_result_receiver", 0.88
				}
			}
		}
		if to == stub {
			// The library proof failed (for example a manifest with no
			// [lib] path, or a receiver we cannot tie to the library type).
			// Revert to the ordinary method-call path so the call resolves
			// exactly as it did before library-result interception.
			to = graph.UnresolvedMarker + "*." + method
			origin, resolution, conf = "", "", 0.0
			delete(e.Meta, "via")
			delete(e.Meta, "rust_library_owner")
			delete(e.Meta, "rust_library_factory")
			delete(e.Meta, "rust_library_method")
			delete(e.Meta, "rust_library_lexical")
		}
		if e.To == to && e.Origin == origin && e.Meta["resolution"] == resolution && e.Confidence == conf {
			continue
		}
		if to == stub && e.To == stub && e.Origin == "" && e.Meta["resolution"] == nil && e.Confidence == 0 {
			continue
		}
		oldTo := e.To
		e.To, e.Origin, e.Confidence = to, origin, conf
		e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, conf)
		if resolution == "" {
			delete(e.Meta, "resolution")
		} else {
			e.Meta["resolution"] = resolution
		}
		batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
	}
	if len(batch) != 0 {
		g.ReindexEdges(batch)
	}
	return len(batch)
}

// Match one explicit import from this package's Cargo library, and one
// public re-export from a declared default-layout child module.
func rustLibraryResultOwner(g graph.Store, aliases *rustTypeAliasIndex, caller *graph.Node, name string) *graph.Node {
	if aliases == nil || caller == nil || caller.Language != "rust" {
		return nil
	}
	crate, integration := rustNamedTypeIntegrationRoot(caller.FilePath)
	if !integration {
		return nil
	}
	libDecl := g.GetNode(path.Join(crate, "Cargo.toml") + "::[lib]")
	if libDecl == nil || libDecl.RepoPrefix != caller.RepoPrefix {
		return nil
	}
	library, _ := libDecl.Meta["cargo_default_library_name"].(string)
	use, ok := aliases.local[rustAliasKey{repo: caller.RepoPrefix, file: caller.FilePath, name: name}]
	if library == "" || !ok || use.ambiguous || !use.libraryEligible {
		return nil
	}
	export, ok := strings.CutPrefix(use.source, library+"::")
	if !ok || export == "" || strings.Contains(export, "::") {
		return nil
	}
	rootFile := path.Join(crate, "src/lib.rs")
	root := g.GetNode(rootFile)
	if root == nil || root.RepoPrefix != caller.RepoPrefix {
		return nil
	}
	var source string
	for _, edge := range g.GetOutEdges(rootFile) {
		if edge.Kind != graph.EdgeImports || edge.Meta["rust_library_use"] != "public" {
			continue
		}
		for _, b := range parseRustUseBindings(rustNamedTypeUseEvidence(edge)) {
			if b.local == export {
				if source != "" {
					return nil
				}
				source = b.source
			}
		}
	}
	module, typeName, ok := strings.Cut(strings.TrimPrefix(source, "self::"), "::")
	mods, _ := root.Meta["rust_default_library_modules"].(string)
	if !ok || typeName == "" || strings.ContainsAny(typeName, ":/") || !slices.Contains(strings.Fields(mods), module) {
		return nil
	}
	file := path.Join(crate, "src", module+".rs")
	if g.GetNode(path.Join(crate, "src", module, "mod.rs")) != nil {
		return nil
	}
	var typ *graph.Node
	for _, n := range g.FindNodesByNameInRepo(typeName, caller.RepoPrefix) {
		if n.FilePath != file || n.Kind != graph.KindType || n.Language != "rust" {
			continue
		}
		if typ != nil || n.Meta["rust_library_owner"] != true {
			return nil
		}
		typ = n
	}
	return typ
}

func rustLibraryResultMethod(g graph.Store, caller, owner *graph.Node, factory, selector string) string {
	// The test can implement a local trait on an imported type. Such a
	// method need not have a member_of edge to the library type. Refuse a
	// test-local by-value candidate before using the shared receiver proof.
	for _, n := range g.FindNodesByNameInRepo(selector, caller.RepoPrefix) {
		if n.FilePath == caller.FilePath && n.Language == "rust" && n.Kind == graph.KindMethod && n.Meta["rust_library_by_value_self"] == true {
			return ""
		}
	}
	var ctor, method *graph.Node
	for _, edge := range graph.InEdgesByNodeIDsOfKinds(g, []string{owner.ID}, []graph.EdgeKind{graph.EdgeMemberOf})[owner.ID] {
		member := g.GetNode(edge.From)
		if member == nil || member.Language != "rust" || member.Kind != graph.KindMethod {
			continue
		}
		switch member.Name {
		case factory:
			// An additional same-owner constructor is not a unique signature.
			if ctor != nil || member.FilePath != owner.FilePath || member.Meta["rust_library_result_self"] != true {
				return ""
			}
			ctor = member
		case selector:
			if member.FilePath != owner.FilePath || member.Meta["rust_library_shared_self"] != true {
				return "" // by-value or alternate receivers can win the lookup
			}
			if member.Meta["rust_library_inherent_method"] == true {
				if method != nil {
					return ""
				}
				method = member
			}
		}
	}
	if ctor == nil || method == nil {
		return ""
	}
	return method.ID
}
