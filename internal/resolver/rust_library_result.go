package resolver

import (
	"iter"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

const rustLibraryResultVia = "rust_library_result"

func rustLibraryResultCandidate(edge graph.FrameworkCensusEdge) bool {
	return edge.Via == rustLibraryResultVia
}

const rustLibraryResultResolution = "rust_library_result_receiver"

// The ordinary method edge is resolved first. Revisit this proof even if the
// caller did not change: a manifest, re-export, or method may have changed.
func resolveRustLibraryResultReceivers(g graph.Store, cands *frameworkPassCandidates) int {
	stream := g.EdgesByKind(graph.EdgeCalls)
	if cands != nil {
		stream = frameworkEdgeSeq(cands.calls)
	}
	return resolveRustLibraryResultEdges(g, stream, g.EdgesByKind(graph.EdgeImports), nil)
}

// A manifest edit reaches its own integration tests even when neither the
// test nor the old call target changed. A Rust edit can also introduce a
// blanket trait anywhere in the same repository, so it admits all library
// candidates in that repository. Do not widen unrelated language edits.
func resolveRustLibraryResultsForChanges(g graph.Store, scope map[string]bool, files []string) int {
	cargo := make(map[string]bool)
	rustChanged := false
	for _, file := range files {
		if path.Base(file) == "Cargo.toml" {
			cargo[path.Dir(file)] = true
		} else if path.Ext(file) == ".rs" {
			rustChanged = true
		}
	}
	if len(cargo) == 0 && !rustChanged {
		return 0
	}
	prefixes := frameworkScopePrefixes(scope)
	stream := func(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
		return func(yield func(*graph.Edge) bool) {
			for row := range graph.EdgesInScopeSeq(g, prefixes, nil, kind) {
				if row.Edge != nil && !yield(row.Edge) {
					return
				}
			}
		}
	}
	var eligible func(*graph.Edge) bool
	if !rustChanged {
		eligible = func(e *graph.Edge) bool {
			root, ok := rustIntegrationTestRoot(e.FilePath)
			return ok && cargo[path.Clean(root)]
		}
	}
	return resolveRustLibraryResultEdges(g, stream(graph.EdgeCalls), stream(graph.EdgeImports), eligible)
}

func resolveRustLibraryResultEdges(g graph.Store, calls, imports iter.Seq[*graph.Edge], eligible func(*graph.Edge) bool) int {
	aliases := sync.OnceValue(func() *rustTypeAliasIndex {
		return newRustTypeAliasIndexFromEdges(g, rustVariantImportEvidence, imports)
	})
	var batch []graph.EdgeReindex
	var reopen []*graph.Edge
	for e := range calls {
		if e == nil || e.Meta["via"] != rustLibraryResultVia || (eligible != nil && !eligible(e)) {
			continue
		}
		owner, _ := e.Meta["rust_library_owner"].(string)
		factory, _ := e.Meta["rust_library_factory"].(string)
		method, _ := e.Meta["rust_library_method"].(string)
		if owner == "" || factory == "" || method == "" {
			continue
		}
		var to string
		caller := g.GetNode(e.From)
		if typ := rustLibraryResultOwner(g, aliases(), caller, owner); typ != nil {
			to = rustLibraryResultMethod(g, caller, typ, factory, method)
		}
		if to == "" {
			if e.Meta["resolution"] == rustLibraryResultResolution {
				reopen = append(reopen, e)
			}
			continue // a failed new proof never replaces the ordinary edge
		}
		if e.To == to && e.Meta["resolution"] == rustLibraryResultResolution && e.Origin == graph.OriginASTInferred && e.Confidence == 0.88 {
			continue
		}
		oldTo := e.To
		e.To, e.Origin, e.Confidence = to, graph.OriginASTInferred, 0.88
		e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
		e.Meta["resolution"] = rustLibraryResultResolution
		batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
	}
	if len(reopen) > 0 {
		// Use current candidates rather than restoring a cached generic target.
		// An edit can invalidate that target as well as the stronger proof.
		r := New(g)
		r.buildReachabilityIndexForPending(reopen, nil)
		for _, e := range reopen {
			oldTo := e.To
			method, _ := e.Meta["rust_library_method"].(string)
			delete(e.Meta, "resolution")
			e.To, e.Origin, e.Confidence = graph.UnresolvedMarker+"*."+method, "", 0
			r.resolveEdge(e, &ResolveStats{})
			e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
			batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
		}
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
	crate, integration := rustIntegrationTestRoot(caller.FilePath)
	if !integration {
		return nil
	}
	manifest := g.GetNode(path.Join(crate, "Cargo.toml"))
	if manifest == nil || manifest.RepoPrefix != caller.RepoPrefix || manifest.Meta["cargo_default_library_root"] != true ||
		!rustArcImportsIndexed(g, aliases, caller) {
		return nil
	}
	library, _ := manifest.Meta["cargo_library_name"].(string)
	use, ok := aliases.rootUses[rustAliasKey{repo: caller.RepoPrefix, file: caller.FilePath, name: name}]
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
		for _, b := range parseRustUseBindings(rustVariantImportEvidence(edge)) {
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
	if rustMayDispatchViaStandardTrait(selector) {
		return ""
	}
	// A by-value trait method (including a blanket impl in another file)
	// can win before the inherent shared receiver and need not have a
	// member_of edge to the library type.
	for _, n := range g.FindNodesByNameInRepo(selector, caller.RepoPrefix) {
		if n != nil && n.Language == "rust" && n.Kind == graph.KindMethod && n.Meta["rust_library_by_value_self"] == true {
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
