package indexer

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/nuxtimports"
	"github.com/zzet/gortex/internal/resolver"
)

// Body-only edits cannot change which implementation a module exports. The
// import fingerprint covers forwarded modules; the file anchor covers local
// export lists (including changes between two already declared defaults).
func jsModuleSurfaceChanged(file string, prior, fresh []*graph.Node) bool {
	if !closureJSTSPath(file) || parseSkipped(fresh) {
		return false
	}
	a, b := storedDerivedFingerprints(prior), storedDerivedFingerprints(fresh)
	if importSurfaceChanged(a, b) || a.declarations == "" || a.declarations != b.declarations {
		return true
	}
	surface := func(nodes []*graph.Node) (string, string) {
		for _, n := range nodes {
			if n != nil && n.Kind == graph.KindFile {
				return stringMeta(n.Meta, graph.DefaultExportMeta), stringMeta(n.Meta, graph.JSLocalExportsMeta)
			}
		}
		return "", ""
	}
	ad, al := surface(prior)
	bd, bl := surface(fresh)
	return ad != bd || al != bl
}

// A skipped parse (minified, binary, timeout, size) says nothing about the
// exports. Keep the callers' bindings and facts until a clean reparse.
func parseSkipped(nodes []*graph.Node) bool {
	for _, n := range nodes {
		if n != nil && n.Kind == graph.KindFile {
			_, skipped := n.Meta["skip_reason"]
			return skipped
		}
	}
	return false
}

// Resolve the caller's spelling again, not the old implementation name.
func parkExactCall(e *graph.Edge) bool {
	local, _ := e.Meta[graph.JSBindingNameMeta].(string)
	if local == "" {
		return false
	}
	e.CrossRepo = false
	delete(e.Meta, "resolution")
	e.Origin, e.Tier, e.ConfidenceLabel, e.Confidence = "", "", "", 0
	e.To = graph.UnresolvedMarker + local
	return true
}

// jsFreshImportIndex is the fresh parse of a re-indexed JS/TS module, keyed
// for the export lookup an importer's per-binding edge needs.
type jsFreshImportIndex struct {
	file *graph.Node
	byID map[string]*graph.Node
	// prefixID repository-prefixes fresh IDs that are not yet prefixed
	// (the indexFile path); nil when they already are.
	prefixID func(string) string
}

func newJSFreshImportIndex(nodes []*graph.Node, prefixID func(string) string) jsFreshImportIndex {
	idx := jsFreshImportIndex{prefixID: prefixID}
	for _, n := range nodes {
		if n == nil || n.ID == "" {
			continue
		}
		if n.Kind == graph.KindFile && idx.file == nil {
			idx.file = n
		}
		if idx.byID == nil {
			idx.byID = make(map[string]*graph.Node, len(nodes))
		}
		id := n.ID
		if prefixID != nil {
			id = prefixID(id)
		}
		idx.byID[id] = n
	}
	return idx
}

// canCarryJSImportEdge reports whether an importer's per-binding import of
// node still binds to node after the reparse. It mirrors the resolver's
// jstsImportTargetAndAliasStem export lookup. An import binds to export
// identity, scope and visibility only, never to a signature, so the
// signature frontier that governs incoming calls does not apply here.
func canCarryJSImportEdge(fresh jsFreshImportIndex, node *graph.Node, edge *graph.Edge) bool {
	if fresh.file == nil || node == nil || edge == nil || edge.Kind != graph.EdgeImports || edge.To != node.ID {
		return false
	}
	spec, _ := edge.Meta[graph.JSImportSourceMeta].(string)
	if spec == "" {
		return false
	}
	_, symbol := resolver.SplitImportSpecSymbol(spec)
	if symbol == "" {
		// A module-level import naming a symbol node must re-resolve.
		return false
	}
	local := symbol
	scope, _ := fresh.file.Meta[graph.JSExportScopeMeta].(string)
	explicit := false
	if scope != "" {
		locals, _ := fresh.file.Meta[graph.JSLocalExportsMeta].(string)
		if exported := graph.JSBinding(locals, symbol); exported != "" {
			local = exported
			explicit = true
		}
	}
	wantID := graph.JSExportID(fresh.file, local)
	if fresh.prefixID != nil {
		wantID = fresh.prefixID(wantID)
	}
	target := fresh.byID[wantID]
	// Compare wantID, not target.ID: on the indexFile path the fresh node's
	// own ID is not yet repository-prefixed while node.ID is.
	return target != nil && wantID == node.ID &&
		(scope == "" || explicit || target.Meta["visibility"] == "public" || graph.IsReExportNode(target))
}

// partitionJSImports decides the importers' edges into a node of a re-indexed
// module. Eviction removes edges by destination, even though the import
// syntax is owned by the consumer. An import whose export survives is
// carried as is; any other is parked on its raw specifier for resolution
// after the edit, and its file joins the binding callers. Re-exports of a
// surviving module are carried by the caller, so only a deletion parks them.
func partitionJSImports(
	edges []*graph.Edge,
	evicted map[string]struct{},
	fresh jsFreshImportIndex,
	node *graph.Node,
	fileSurvives bool,
	carriedSeen map[*graph.Edge]struct{},
	carried []*graph.Edge,
	moves []graph.EdgeReindex,
	callers []string,
) ([]*graph.Edge, []graph.EdgeReindex, []string) {
	for _, e := range edges {
		if e == nil || graph.IsUnresolvedTarget(e.To) || strings.HasPrefix(e.To, "external::") {
			continue
		}
		if e.Kind != graph.EdgeImports && (fileSurvives || e.Kind != graph.EdgeReExports) {
			continue
		}
		if _, gone := evicted[e.From]; gone {
			continue
		}
		if e.Kind == graph.EdgeImports && fileSurvives && node != nil && node.Kind != graph.KindFile && canCarryJSImportEdge(fresh, node, e) {
			if _, dup := carriedSeen[e]; !dup {
				carriedSeen[e] = struct{}{}
				carried = append(carried, e)
			}
			continue
		}
		spec, _ := e.Meta[graph.JSImportSourceMeta].(string)
		if spec == "" {
			continue
		}
		moves = append(moves, parkJSImport(e, spec))
		callers = append(callers, e.FilePath)
	}
	return carried, moves, callers
}

func parkJSImport(e *graph.Edge, spec string) graph.EdgeReindex {
	old := e.To
	graph.StashRestubProvenance(e)
	e.To = graph.UnresolvedMarker + "import::" + spec
	return graph.EdgeReindex{Edge: e, OldTo: old}
}

// Walk reverse module dependencies, not a name-only call graph. Two unrelated
// modules may expose the same export. Only forwarding imports propagate edits.
func (idx *Indexer) parkModuleDependents(files []string, batch *reparsePendingEnrichmentBatch) []string {
	if !slices.ContainsFunc(files, closureJSTSPath) {
		return nil
	}
	var queue []string
	seen := map[string]bool{}
	push := func(stem string) {
		if !seen[stem] {
			seen[stem] = true
			queue = append(queue, stem)
		}
	}
	aliases := idx.tsAliasCollection()
	var aliasChoices map[string]bool
	addStem := func(stem string) {
		push(stem)
		rel := strings.TrimPrefix(stem, idx.repoPrefix+"/")
		aliases.VisitAlternateStems(rel, func(alt string) {
			alt = prefixTSAliasTarget(idx.repoPrefix, alt)
			if aliasChoices == nil {
				aliasChoices = make(map[string]bool)
			}
			aliasChoices[stem], aliasChoices[alt] = true, true
			push(alt)
		})
	}
	addFile := func(file string) {
		if closureJSTSPath(file) {
			stem := graph.JSModuleStem(file)
			addStem(stem)
			if path.Base(stem) == "index" {
				addStem(path.Dir(stem))
			}
		}
	}
	for _, file := range files {
		addFile(file)
	}
	var callers []string
	var moves []graph.EdgeReindex
	lookup := graph.JSModuleDependencyLookup(idx.graph)
	for len(queue) > 0 {
		stem := queue[0]
		queue = queue[1:]
		for _, e := range lookup(stem) {
			if e.Kind != graph.EdgeCalls {
				if e.Kind == graph.EdgeReExports || e.Meta[graph.JSForwardsImportMeta] == true {
					addFile(e.FilePath)
				}
				raw, _ := e.Meta[graph.JSImportSourceMeta].(string)
				if (aliasChoices[stem] || strings.HasPrefix(e.To, "external::")) &&
					raw != "" && !closureRelativeSpecifier(raw) && e.Meta[resolver.NpmImportSpecifierMeta] == nil {
					callers = append(callers, e.FilePath)
					if !graph.IsUnresolvedTarget(e.To) {
						moves = append(moves, parkJSImport(e, raw))
					}
				}
				continue
			}
			callers = append(callers, e.FilePath)
			if !graph.IsUnresolvedTarget(e.To) {
				old := e.To
				if parkExactCall(e) {
					moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: old})
				}
			}
		}
	}
	batch.recordDropped(graph.ApplyEdgeReindexes(idx.graph, moves))
	return appendUniqueSorted(nil, callers...)
}

func resolveNuxtBinding(coll *nuxtimports.Collection, prefix, caller, name string) (string, string) {
	if prefix != "" {
		if !strings.HasPrefix(caller, prefix+"/") {
			return "", ""
		}
		caller = strings.TrimPrefix(caller, prefix+"/")
	}
	binding := coll.Resolve(caller, name)
	if binding.File == "" {
		return "", ""
	}
	return prefixTSAliasTarget(prefix, binding.File), binding.Name
}

func (idx *Indexer) resolveNuxtAutoImport(caller, name string) (string, string) {
	return resolveNuxtBinding(idx.lookupResolutionInputs().nuxt, idx.repoPrefix, caller, name)
}

func (mi *MultiIndexer) nuxtAutoImportResolver() resolver.NuxtAutoImportResolver {
	return func(caller, name string) (string, string) {
		in, prefix, _ := mi.resolutionInputsForFile(caller)
		if in == nil {
			return "", ""
		}
		return resolveNuxtBinding(in.nuxt, prefix, caller, name)
	}
}

func (idx *Indexer) rebindParkedCalls(files []string, batch *reparsePendingEnrichmentBatch) {
	if len(files) == 0 {
		return
	}
	if batch != nil && batch.deferResolverCatchup {
		batch.bindingCallers = appendUniqueSorted(batch.bindingCallers, files...)
		return
	}
	batch.recordResolveStats(idx.resolver.ResolveFilesOutgoing(files))
}
