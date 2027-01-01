package indexer

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/nuxtimports"
	"github.com/zzet/gortex/internal/parser/tsalias"
	"github.com/zzet/gortex/internal/resolver"
)

// isValueForwardingEdge reports an edge through which a module forwards
// another module's values: a named or star re-export that is not type-only
// and not a namespace object, or a CommonJS import the module re-exports.
// An export added beside such an edge can shadow or conflict with a
// forwarded binding a caller already resolved through this module.
func isValueForwardingEdge(e *graph.Edge) bool {
	if e == nil {
		return false
	}
	if e.Meta != nil && e.Meta[graph.JSForwardsImportMeta] == true {
		return true
	}
	return e.Kind == graph.EdgeReExports && !isNamespaceReExportEdge(e) && (e.Meta == nil || e.Meta["type_only"] != true)
}

// jsExportEntry is what one exported name of a module binds to.
type jsExportEntry struct {
	// localName is the local identifier the export list names; it tells a
	// forwarded import apart even when no local node backs it.
	localName string
	// targetID is the local node the export resolves to, or "" when the
	// export forwards an import or names nothing declared here.
	targetID     string
	importable   bool
	reexport     bool
	reexportOrig string
	cjsReexport  bool
}

// jsInteropSurface is the CommonJS interop part of a module's exports.
type jsInteropSurface struct {
	hasMarker bool
	defEntry  jsExportEntry
	hasDef    bool
}

// jsModuleDelta is how a reparse changed what a JS/TS module exports.
type jsModuleDelta struct {
	file string
	// createdOrDeleted: the module appeared or vanished, so module and
	// alias fallback choices can change.
	createdOrDeleted bool
	// allExportsChanged: forwarding or a non-local export changed, so any
	// binding through this module may now resolve differently.
	allExportsChanged bool
	// addedNames are exported names that appeared, became importable or
	// were repointed.
	addedNames map[string]struct{}
	// changedPriorIDs are the prior local implementations whose export was
	// removed or repointed.
	changedPriorIDs map[string]struct{}
}

func (d jsModuleDelta) empty() bool {
	return !d.createdOrDeleted && !d.allExportsChanged && len(d.addedNames) == 0 && len(d.changedPriorIDs) == 0
}

// jsModuleExportSurface reads one parse of a module's export surface, with
// the first-wins lookup graph.JSBinding gives the resolver.
func jsModuleExportSurface(nodes []*graph.Node) (*graph.Node, map[string]jsExportEntry, string, jsInteropSurface) {
	var file *graph.Node
	byID := make(map[string]*graph.Node, len(nodes))
	for _, n := range nodes {
		if n == nil || n.ID == "" {
			continue
		}
		if file == nil && n.Kind == graph.KindFile {
			file = n
		}
		byID[n.ID] = n
	}
	var interop jsInteropSurface
	if file == nil {
		return nil, nil, "", interop
	}
	scope := stringMeta(file.Meta, graph.JSExportScopeMeta)
	entryForLocal := func(local string) jsExportEntry {
		n := byID[graph.JSExportID(file, local)]
		if n == nil {
			return jsExportEntry{localName: local}
		}
		return jsExportEntry{
			localName:    local,
			targetID:     n.ID,
			importable:   !graph.IsReExportNode(n) && resolver.IsImportableValueKind(n.Kind),
			reexport:     graph.IsReExportNode(n),
			reexportOrig: stringMeta(n.Meta, "reexport_original"),
			cjsReexport:  n.Meta["js_cjs_reexport_binding"] == true,
		}
	}
	exports := make(map[string]jsExportEntry)
	for pub, local := range graph.JSBindingPairs(stringMeta(file.Meta, graph.JSLocalExportsMeta)) {
		switch pub {
		case graph.JSInteropMarkerBinding:
			interop.hasMarker = true
		case graph.JSInteropDefaultBinding:
			if !interop.hasDef {
				interop.hasDef = true
				interop.defEntry = entryForLocal(local)
			}
		default:
			if _, exists := exports[pub]; !exists {
				exports[pub] = entryForLocal(local)
			}
		}
	}
	if def := stringMeta(file.Meta, graph.DefaultExportMeta); def != "" {
		if _, exists := exports[graph.JSDefaultBinding]; !exists {
			exports[graph.JSDefaultBinding] = entryForLocal(def)
		}
	}
	for _, n := range nodes {
		// The resolver finds a re-export binding by its exported name in the
		// module's normal script (exportedCalleeWalk).
		if n == nil || !graph.IsReExportNode(n) || n.ID != graph.JSExportID(file, n.Name) {
			continue
		}
		if _, exists := exports[n.Name]; !exists {
			exports[n.Name] = jsExportEntry{localName: n.Name, targetID: n.ID, reexport: true, reexportOrig: stringMeta(n.Meta, "reexport_original")}
		}
	}
	return file, exports, scope, interop
}

// jsModuleExportDelta is the exact change a reparse made to a JS/TS module's
// exports. Body, private-helper and signature edits change none of them.
func jsModuleExportDelta(file string, prior, fresh []*graph.Node, freshEdges []*graph.Edge, resolutionStale bool) jsModuleDelta {
	if !closureJSTSPath(file) || parseSkipped(fresh) {
		return jsModuleDelta{}
	}
	if len(prior) == 0 || len(fresh) == 0 {
		return jsModuleDelta{file: file, createdOrDeleted: true, allExportsChanged: true}
	}
	// A policy edit can move a forwarded value without changing the source
	// spelling. Its callers bind past the barrel, even in a different scope.
	if resolutionStale && slices.ContainsFunc(freshEdges, isValueForwardingEdge) ||
		importSurfaceChanged(storedDerivedFingerprints(prior), storedDerivedFingerprints(fresh)) {
		return jsModuleDelta{file: file, allExportsChanged: true}
	}
	priorFile, priorMap, priorScope, priorInterop := jsModuleExportSurface(prior)
	freshFile, freshMap, freshScope, freshInterop := jsModuleExportSurface(fresh)
	if priorFile == nil || freshFile == nil || priorScope != freshScope {
		return jsModuleDelta{file: file, allExportsChanged: true}
	}
	delta := jsModuleDelta{file: file}
	addAddedName := func(pub string) {
		if delta.addedNames == nil {
			delta.addedNames = make(map[string]struct{})
		}
		delta.addedNames[pub] = struct{}{}
	}
	recordRemovedOrChangedPrior := func(p jsExportEntry) {
		// A forwarded, re-exported or CommonJS re-export binding resolved its
		// callers past this module, so no local ID names them all.
		if p.targetID == "" || p.reexport || p.cjsReexport || !p.importable {
			delta.allExportsChanged = true
			return
		}
		if delta.changedPriorIDs == nil {
			delta.changedPriorIDs = make(map[string]struct{})
		}
		delta.changedPriorIDs[p.targetID] = struct{}{}
	}
	if priorInterop != freshInterop {
		// Dropping __esModule, or aligning exports.default with
		// module.exports, can settle a previously ambiguous default call.
		addAddedName(graph.JSDefaultBinding)
		if priorInterop.hasDef {
			recordRemovedOrChangedPrior(priorInterop.defEntry)
		}
		if pDef, ok := priorMap[graph.JSDefaultBinding]; ok {
			recordRemovedOrChangedPrior(pDef)
		}
	}
	for pub, pEntry := range priorMap {
		fEntry, ok := freshMap[pub]
		if ok && pEntry == fEntry {
			continue
		}
		recordRemovedOrChangedPrior(pEntry)
		if ok && (fEntry.targetID != "" || fEntry.localName != "") &&
			((!pEntry.importable && fEntry.importable) || pEntry.targetID == "" || fEntry.targetID != pEntry.targetID) {
			addAddedName(pub)
		}
	}
	for pub := range freshMap {
		if _, existed := priorMap[pub]; !existed {
			addAddedName(pub)
		}
	}
	if len(delta.addedNames) > 0 && !delta.allExportsChanged && slices.ContainsFunc(freshEdges, isValueForwardingEdge) {
		// A local export added to a barrel can shadow a binding its callers
		// resolved through the forwarded module.
		delta.allExportsChanged = true
	}
	return delta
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
	graph.RecordParkedPrevTo(e)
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
	id, target := fresh.importTarget(symbol)
	// Compare id, not target.ID: on the indexFile path the fresh node's
	// own ID is not yet repository-prefixed while node.ID is.
	return target != nil && id == node.ID
}

// importTarget is the node a named import of symbol binds to in this parse,
// or nil when the import falls back to the file.
func (fresh jsFreshImportIndex) importTarget(symbol string) (string, *graph.Node) {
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
	id := graph.JSExportID(fresh.file, local)
	if fresh.prefixID != nil {
		id = fresh.prefixID(id)
	}
	target := fresh.byID[id]
	if target == nil || scope != "" && !explicit && target.Meta["visibility"] != "public" && !graph.IsReExportNode(target) {
		return "", nil
	}
	return id, target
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

// stemChange is the export change a module stem propagates to the
// dependents found under it.
type stemChange struct {
	allExports       bool
	createdOrDeleted bool
	// wakesUnresolved: a removed export under a forwarding module may settle
	// a conflict that left callers unresolved.
	wakesUnresolved bool
	addedNames      map[string]struct{}
	changedPriorIDs map[string]struct{}
}

// mergeStemChange widens dst by src, copying keys into dst's own maps, and
// reports whether dst widened.
func mergeStemChange(dst *stemChange, src stemChange) bool {
	widened := false
	widen := func(have *bool, want bool) {
		if want && !*have {
			*have = true
			widened = true
		}
	}
	widen(&dst.allExports, src.allExports)
	widen(&dst.createdOrDeleted, src.createdOrDeleted)
	widen(&dst.wakesUnresolved, src.wakesUnresolved)
	copyKeys := func(dst *map[string]struct{}, src map[string]struct{}) {
		for k := range src {
			if _, ok := (*dst)[k]; ok {
				continue
			}
			if *dst == nil {
				*dst = make(map[string]struct{}, len(src))
			}
			(*dst)[k] = struct{}{}
			widened = true
		}
	}
	copyKeys(&dst.addedNames, src.addedNames)
	copyKeys(&dst.changedPriorIDs, src.changedPriorIDs)
	return widened
}

// forwardChange is the change a module forwards through edge e to the
// module that holds e. The forwarding module itself already exists.
func forwardChange(ch stemChange, e *graph.Edge) stemChange {
	next := stemChange{
		allExports:      ch.allExports,
		wakesUnresolved: ch.wakesUnresolved,
		addedNames:      ch.addedNames,
		changedPriorIDs: ch.changedPriorIDs,
	}
	if isValueForwardingEdge(e) {
		// An added name can shadow or conflict under star re-exports and
		// CommonJS fallbacks; a removed one can settle such a conflict.
		if len(ch.addedNames) > 0 {
			next.allExports = true
		}
		if len(ch.changedPriorIDs) > 0 {
			next.wakesUnresolved = true
		}
	}
	return next
}

// Walk reverse module dependencies, not a name-only call graph. Two unrelated
// modules may expose the same export. Only forwarding imports propagate edits.
// Each module's exact export delta decides which dependents it parks or
// wakes: an edit that leaves the exports alone touches none of them.
// priorForwarders are forwarding edges evicted earlier in this mutation,
// keyed by the module they forwarded, whose fresh copies are not yet bound.
func (idx *Indexer) parkModuleDependents(deltas []jsModuleDelta, priorForwarders map[string][]*graph.Edge, batch *reparsePendingEnrichmentBatch) []string {
	changed := deltas[:0:0]
	needAliases := false
	for _, d := range deltas {
		if d.empty() || !closureJSTSPath(d.file) {
			continue
		}
		changed = append(changed, d)
		needAliases = needAliases || d.createdOrDeleted
	}
	if len(changed) == 0 {
		return nil
	}
	batch.recordExportsChanged()
	var aliases *tsalias.Collection
	if needAliases {
		aliases = idx.tsAliasCollection()
	}
	stemState := make(map[string]*stemChange)
	inQueue := make(map[string]bool)
	var queue []string
	enqueue := func(stem string, ch stemChange) {
		st := stemState[stem]
		if st == nil {
			st = &stemChange{}
			stemState[stem] = st
			mergeStemChange(st, ch)
		} else if !mergeStemChange(st, ch) {
			return
		}
		if !inQueue[stem] {
			inQueue[stem] = true
			queue = append(queue, stem)
		}
	}
	var aliasChoices map[string]bool
	addStem := func(stem string, ch stemChange) {
		enqueue(stem, ch)
		if !ch.createdOrDeleted || !needAliases {
			return
		}
		rel := stem
		if idx.repoPrefix != "" {
			rel = strings.TrimPrefix(stem, idx.repoPrefix+"/")
		}
		aliases.VisitAlternateStems(rel, func(alt string) {
			alt = prefixTSAliasTarget(idx.repoPrefix, alt)
			if aliasChoices == nil {
				aliasChoices = make(map[string]bool)
			}
			aliasChoices[stem], aliasChoices[alt] = true, true
			enqueue(alt, ch)
		})
	}
	addFile := func(file string, ch stemChange) {
		if closureJSTSPath(file) {
			stem := graph.JSModuleStem(file)
			addStem(stem, ch)
			if path.Base(stem) == "index" {
				addStem(path.Dir(stem), ch)
			}
		}
	}
	for _, d := range changed {
		addFile(d.file, stemChange{
			allExports:       d.allExportsChanged,
			createdOrDeleted: d.createdOrDeleted,
			addedNames:       d.addedNames,
			changedPriorIDs:  d.changedPriorIDs,
		})
	}
	var consumerOutEdges map[string][]*graph.Edge
	unresolvedCallMatchesAdded := func(e *graph.Edge, added map[string]struct{}) bool {
		local := stringMeta(e.Meta, graph.JSBindingNameMeta)
		if local == "" {
			return true
		}
		if stringMeta(e.Meta, graph.JSPendingBindingMeta) == graph.JSPendingGenerated {
			_, exp := idx.resolveNuxtAutoImport(e.FilePath, local)
			if exp == "" {
				return true
			}
			_, ok := added[exp]
			return ok
		}
		out, cached := consumerOutEdges[e.FilePath]
		if !cached {
			out = idx.graph.GetOutEdges(e.FilePath)
			if consumerOutEdges == nil {
				consumerOutEdges = make(map[string][]*graph.Edge)
			}
			consumerOutEdges[e.FilePath] = out
		}
		foundAny := false
		for _, imp := range out {
			if imp == nil || imp.Kind != graph.EdgeImports || imp.Meta == nil {
				continue
			}
			if exp := graph.JSBinding(stringMeta(imp.Meta, graph.ImportBindingsMeta), local); exp != "" {
				foundAny = true
				if _, ok := added[exp]; ok {
					return true
				}
			}
		}
		return !foundAny
	}
	// Keyed by the edge's identity before parking mutates its target, so a
	// stem re-walked after widening never re-keys the same row twice.
	parkedSeen := make(map[graph.EdgeIdentity]struct{})
	var callers []string
	var moves []graph.EdgeReindex
	lookup := graph.JSModuleDependencyLookup(idx.graph)
	for len(queue) > 0 {
		stem := queue[0]
		queue = queue[1:]
		inQueue[stem] = false
		ch := *stemState[stem]
		for _, pe := range priorForwarders[stem] {
			// Already evicted: follow it, never park it.
			addFile(pe.FilePath, forwardChange(ch, pe))
		}
		for _, e := range lookup(stem) {
			if e == nil {
				continue
			}
			if e.Kind != graph.EdgeCalls {
				if e.Kind == graph.EdgeReExports || e.Meta[graph.JSForwardsImportMeta] == true {
					addFile(e.FilePath, forwardChange(ch, e))
				}
				raw, _ := e.Meta[graph.JSImportSourceMeta].(string)
				if ch.createdOrDeleted && (aliasChoices[stem] || strings.HasPrefix(e.To, "external::")) &&
					raw != "" && !closureRelativeSpecifier(raw) && e.Meta[resolver.NpmImportSpecifierMeta] == nil {
					callers = append(callers, e.FilePath)
					if !graph.IsUnresolvedTarget(e.To) {
						id := graph.EdgeIdentityFor(e)
						if _, done := parkedSeen[id]; !done {
							parkedSeen[id] = struct{}{}
							moves = append(moves, parkJSImport(e, raw))
						}
					}
				}
				continue
			}
			if graph.IsUnresolvedTarget(e.To) {
				if ch.allExports || ch.createdOrDeleted || ch.wakesUnresolved ||
					(len(ch.addedNames) > 0 && unresolvedCallMatchesAdded(e, ch.addedNames)) {
					callers = append(callers, e.FilePath)
				}
				continue
			}
			shouldPark := ch.allExports || ch.createdOrDeleted
			if !shouldPark && len(ch.changedPriorIDs) > 0 {
				_, shouldPark = ch.changedPriorIDs[e.To]
			}
			if !shouldPark {
				continue
			}
			id := graph.EdgeIdentityFor(e)
			if _, done := parkedSeen[id]; done {
				continue
			}
			old := e.To
			if parkExactCall(e) {
				parkedSeen[id] = struct{}{}
				moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: old})
				callers = append(callers, e.FilePath)
			}
		}
	}
	batch.recordDropped(idx.applyParkingReindexes(moves))
	return appendUniqueSorted(nil, callers...)
}

// isJSForwardingEdge reports an edge through which its module forwards
// another module, the edges parkModuleDependents follows.
func isJSForwardingEdge(e *graph.Edge) bool {
	return e != nil && (e.Kind == graph.EdgeReExports || e.Meta[graph.JSForwardsImportMeta] == true)
}

// recordPriorJSForwarders adds a module's forwarding edges, keyed by the
// module each forwards, so a later delta in the same mutation can still
// reach the module's dependents after its reparse evicted them.
func recordPriorJSForwarders(dst map[string][]*graph.Edge, edges []*graph.Edge) map[string][]*graph.Edge {
	for _, e := range edges {
		if !isJSForwardingEdge(e) {
			continue
		}
		stem := stringMeta(e.Meta, graph.JSBindingModuleMeta)
		if stem == "" {
			continue
		}
		if dst == nil {
			dst = make(map[string][]*graph.Edge)
		}
		dst[stem] = append(dst[stem], e)
	}
	return dst
}

// collectPriorJSForwardersFromView records the forwarding edges the JS/TS
// stages held before their eviction.
func collectPriorJSForwardersFromView(dst map[string][]*graph.Edge, stages []*incrementalBatchStage, view incrementalPriorView) map[string][]*graph.Edge {
	for _, stage := range stages {
		if stage == nil || !closureJSTSPath(stage.graphPath) {
			continue
		}
		for _, node := range stage.priorNodes {
			if node != nil {
				dst = recordPriorJSForwarders(dst, view.outByNode[node.ID])
			}
		}
	}
	return dst
}

// deletionJSModuleDeltas are the deltas of deleted JS/TS modules.
func deletionJSModuleDeltas(graphPaths []string) []jsModuleDelta {
	var deltas []jsModuleDelta
	for _, p := range graphPaths {
		if closureJSTSPath(p) {
			deltas = append(deltas, jsModuleDelta{file: p, createdOrDeleted: true, allExportsChanged: true})
		}
	}
	return deltas
}

// priorJSForwardersOf returns the batch's carried forwarders, nil-safe.
func (b *reparsePendingEnrichmentBatch) priorJSForwardersOf() map[string][]*graph.Edge {
	if b == nil {
		return nil
	}
	return b.priorJSForwarders
}

// recordExportsChanged is nil-safe.
func (b *reparsePendingEnrichmentBatch) recordExportsChanged() {
	if b != nil {
		b.exportsChanged = true
	}
}

// dropPriorJSForwarders releases the evicted forwarding edges once the
// mutation's reparses are done, so no later batch re-parks through them.
func (b *reparsePendingEnrichmentBatch) dropPriorJSForwarders() {
	if b != nil {
		b.priorJSForwarders = nil
	}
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
	if idx.contentSrc.Load() == nil {
		if pinned := idx.activeResolution.Load(); pinned != nil {
			if !pinned.nuxt.HasBindings() {
				return "", ""
			}
			return resolveNuxtBinding(pinned.nuxt, idx.repoPrefix, caller, name)
		}
	}
	return resolveNuxtBinding(idx.lookupResolutionInputs().nuxt, idx.repoPrefix, caller, name)
}

// anyRepoMayHaveNuxtAutoImports reports whether any tracked repository may
// bind a generated Nuxt auto-import. A repository whose resolution state is
// unknown counts as possibly Nuxt; only a known non-Nuxt or warm inert one
// is ruled out.
func (mi *MultiIndexer) anyRepoMayHaveNuxtAutoImports() bool {
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	for prefix := range mi.repos {
		idx := mi.indexers[prefix]
		if idx == nil || idx.contentSrc.Load() != nil {
			return true
		}
		in := idx.activeResolution.Load()
		if in == nil {
			in = idx.appliedResolution.Load()
		}
		if in == nil {
			if idx.warmInertResolution.Load() {
				continue
			}
			return true
		}
		if in.nuxt.HasBindings() {
			return true
		}
	}
	return false
}

// nuxtBindingChecker returns a predicate for "the caller's spelling is a
// Nuxt auto-import", or nil when the repository is known to have none. An
// unknown resolution state (no active or applied inputs) is treated as
// possibly Nuxt.
func (idx *Indexer) nuxtBindingChecker() func(caller, name string) bool {
	if idx == nil {
		return nil
	}
	viaLookup := func(caller, name string) bool {
		target, _ := idx.resolveNuxtAutoImport(caller, name)
		return target != ""
	}
	if idx.contentSrc.Load() != nil {
		return viaLookup
	}
	in := idx.activeResolution.Load()
	if in == nil {
		in = idx.appliedResolution.Load()
	}
	if in == nil {
		return viaLookup
	}
	if !in.nuxt.HasBindings() {
		return nil
	}
	coll, prefix := in.nuxt, idx.repoPrefix
	return func(caller, name string) bool {
		target, _ := resolveNuxtBinding(coll, prefix, caller, name)
		return target != ""
	}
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

// jsNodeSig is what the resolver's same-file pick reads of a declaration.
type jsNodeSig struct {
	kind     graph.NodeKind
	reexport bool
}

func jsDeclarationsByName(nodes []*graph.Node) map[string]map[string]jsNodeSig {
	out := make(map[string]map[string]jsNodeSig)
	for _, n := range nodes {
		if n == nil || n.Kind == graph.KindFile || n.Name == "" {
			continue
		}
		byID := out[n.Name]
		if byID == nil {
			byID = make(map[string]jsNodeSig, 1)
			out[n.Name] = byID
		}
		byID[n.ID] = jsNodeSig{kind: n.Kind, reexport: graph.IsReExportNode(n)}
	}
	return out
}

func sameJSDeclarations(a, b map[string]jsNodeSig) bool {
	if len(a) != len(b) {
		return false
	}
	for id, sig := range a {
		if other, ok := b[id]; !ok || other != sig {
			return false
		}
	}
	return true
}

// pruneJSReuseForStage drops the scoped JS/TS reuse the reparse invalidated.
// A scoped key is reusable only while every declaration of its name in the
// file keeps its ID, kind and re-export shape: a new local, a kind swap or a
// removed declaration changes what the resolver's scope and same-file tiers
// pick. A plain key of a name the file now imports, or that Nuxt
// auto-imports, gets a poisoned exact key, so a new bare call of that name
// never falls through to a same-named member call's target.
//
// Repointing an import statement is not detected here (import nodes are
// named after the specifier); the callers drop the whole reuse first when
// the import fingerprint changed (resolutionStale, changedImports).
func pruneJSReuseForStage(graphPath string, reuse map[reuseKey]*reuseVal, priorNodes, freshNodes []*graph.Node, freshEdges []*graph.Edge, hasNuxtBinding func(caller, name string) bool) {
	if len(reuse) == 0 || !closureJSTSPath(graphPath) {
		return
	}
	priorByName := jsDeclarationsByName(priorNodes)
	freshByName := jsDeclarationsByName(freshNodes)
	freshByID := make(map[string]*graph.Node, len(freshNodes))
	for _, n := range freshNodes {
		if n != nil && n.ID != "" {
			freshByID[n.ID] = n
		}
	}
	var importedLocals map[string]struct{}
	for _, e := range freshEdges {
		if e == nil || e.Kind != graph.EdgeImports {
			continue
		}
		for local := range graph.JSBindingPairs(stringMeta(e.Meta, graph.ImportBindingsMeta)) {
			if importedLocals == nil {
				importedLocals = make(map[string]struct{})
			}
			importedLocals[local] = struct{}{}
		}
	}
	var poisonExact []reuseKey
	for k, v := range reuse {
		switch k.jsScope {
		case jsScopeExact:
			if !sameJSDeclarations(priorByName[k.name], freshByName[k.name]) {
				reuse[k] = nil
			}
		case jsScopeModuleShadow:
			if v == nil {
				continue
			}
			fresh := freshByID[v.to]
			if !sameJSDeclarations(priorByName[k.name], freshByName[k.name]) || fresh == nil ||
				graph.IsReExportNode(fresh) || (fresh.Kind != graph.KindFunction && fresh.Kind != graph.KindMethod) {
				reuse[k] = nil
			}
		case jsScopeNone:
			if k.kind != graph.EdgeCalls || k.recv != "" {
				continue
			}
			_, imported := importedLocals[k.name]
			if imported || (hasNuxtBinding != nil && hasNuxtBinding(graphPath, k.name)) {
				poisonExact = append(poisonExact, reuseKey{from: k.from, kind: graph.EdgeCalls, name: k.name, jsScope: jsScopeExact})
			}
		}
	}
	for _, ek := range poisonExact {
		if _, exists := reuse[ek]; !exists {
			reuse[ek] = nil
		}
	}
}
