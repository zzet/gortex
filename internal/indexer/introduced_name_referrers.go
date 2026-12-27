package indexer

import (
	"slices"
	"sort"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// declarationKey is a declaration's kind, receiver and name: what
// addedDeclarations counts per file.
type declarationKey struct {
	kind           graph.NodeKind
	receiver, name string
}

// addedDeclarations returns every (kind, receiver, name) fresh declares more
// often than prior does. It does not compare IDs, because some contain a line
// and change when the declaration only moves. Of several declarations with one
// ID, such as a field and a method of the same name in Rust, the store has
// only the last one, so only that one counts in fresh.
func addedDeclarations(prior, fresh []*graph.Node) []declarationKey {
	fresh, _ = storedExtractionIdentities(fresh, nil)
	counts := make(map[declarationKey]int)
	count := func(nodes []*graph.Node, step int) {
		for _, n := range nodes {
			if n != nil && n.Name != "" && graph.IsReferenceableSymbol(n.Kind) {
				counts[declarationKey{n.Kind, stringMeta(n.Meta, "receiver"), n.Name}] += step
			}
		}
	}
	count(prior, -1)
	count(fresh, 1)
	var added []declarationKey
	for d, n := range counts {
		if n > 0 {
			added = append(added, d)
		}
	}
	return added
}

// introducedName is one method name a batch added a declaration of, with the
// calls elsewhere that are bound to another method of that name: the ones the
// new method may take over (#2948).
type introducedName struct {
	name    string
	files   []string               // the referrer files, sorted
	edges   []*graph.Edge          // the bound references to park and decide again
	targets map[string]*graph.Node // the declarations they are bound to, by ID
}

// introducedNameReferrers looks up, for every added method name, the other
// methods of that name outside the batch's files and in this repository, and
// the calls on an object bound to them from files outside the batch. A save
// that adds a method changes the candidates of every `x.name()` whose receiver
// type is not known, but a call another file already bound keeps its target:
// the save re-resolves only open references.
//
// Only such calls are looked up. A type, a field or a function is reached by
// an import, a path or a type, which a declaration elsewhere doesn't change;
// deciding those again in the catch-up, without the passes that bound them,
// would move them where a fresh index doesn't.
//
// It runs as the first step of the catch-up, not in the save: the other
// declarations and their references are untouched by the save, so the save
// only records the added declarations. A link a language server confirmed is
// never returned: a new declaration elsewhere doesn't make it doubtful, and
// once parked it could come back only as a guess (#3029).
//
// The lookup is one batched name read and one batched in-edge read. The
// result is sorted by name.
func (idx *Indexer) introducedNameReferrers(added []declarationKey, batchFiles map[string]struct{}) []introducedName {
	// The receivers of the added methods, by name.
	receivers := make(map[string]map[string]struct{})
	for _, d := range added {
		if d.name == "" || d.kind != graph.KindMethod {
			continue
		}
		if receivers[d.name] == nil {
			receivers[d.name] = make(map[string]struct{})
		}
		receivers[d.name][d.receiver] = struct{}{}
	}
	if len(receivers) == 0 || idx.graph == nil {
		return nil
	}
	names := make([]string, 0, len(receivers))
	for name := range receivers {
		names = append(names, name)
	}
	sort.Strings(names)
	nameOf := make(map[string]string)
	targetNode := make(map[string]*graph.Node)
	var targetIDs []string
	for name, nodes := range idx.graph.FindNodesByNames(names) {
		for _, n := range nodes {
			if n == nil || n.ID == "" || n.FilePath == "" || n.RepoPrefix != idx.repoPrefix {
				continue
			}
			if n.Kind != graph.KindMethod || !otherReceiverAdded(receivers[name], stringMeta(n.Meta, "receiver")) {
				continue
			}
			if _, inBatch := batchFiles[n.FilePath]; inBatch {
				continue
			}
			nameOf[n.ID] = name
			targetNode[n.ID] = n
			targetIDs = append(targetIDs, n.ID)
		}
	}
	if len(targetIDs) == 0 {
		return nil
	}
	sort.Strings(targetIDs)
	byName := make(map[string]*introducedName)
	files := make(map[string]map[string]struct{})
	for targetID, edges := range idx.graph.GetInEdgesByNodeIDs(targetIDs) {
		name := nameOf[targetID]
		for _, e := range edges {
			if e == nil || e.To != targetID || e.FilePath == "" || e.Kind != graph.EdgeCalls || confirmedLink(e) || !callOnObject(e, targetNode[targetID]) {
				continue
			}
			if _, inBatch := batchFiles[e.FilePath]; inBatch {
				continue
			}
			group := byName[name]
			if group == nil {
				group = &introducedName{name: name, targets: make(map[string]*graph.Node)}
				byName[name] = group
				files[name] = make(map[string]struct{})
			}
			group.edges = append(group.edges, e)
			group.targets[targetID] = targetNode[targetID]
			files[name][e.FilePath] = struct{}{}
		}
	}
	out := make([]introducedName, 0, len(byName))
	for _, name := range names {
		if group := byName[name]; group != nil {
			group.files = sortedStringKeys(files[name])
			sort.Slice(group.edges, func(i, j int) bool { return edgeOrderKey(group.edges[i]) < edgeOrderKey(group.edges[j]) })
			out = append(out, *group)
		}
	}
	return out
}

// otherReceiverAdded reports whether a method of another receiver than the
// target's was added. A method added with the target's own receiver is the same
// method moved or copied to another file: the calls follow it as they follow
// any moved declaration (FormerTargets), and deciding them here first would
// cut across that.
func otherReceiverAdded(added map[string]struct{}, receiver string) bool {
	for r := range added {
		if r != receiver {
			return true
		}
	}
	return false
}

// callOnObject reports a call parsed as `x.name()`: the stub a restub parks it
// on is `*.name` (restubStubForEdge).
func callOnObject(e *graph.Edge, target *graph.Node) bool {
	stub, _ := restubStubForEdge(e, target, graph.UnresolvedMarker+target.Name)
	return stub == graph.UnresolvedMarker+"*."+target.Name
}

// confirmedLink reports a link a language server resolved: the catch-up never
// parks it.
func confirmedLink(e *graph.Edge) bool {
	return e.Origin == graph.OriginLSPResolved || e.Origin == graph.OriginLSPDispatch
}

func edgeOrderKey(e *graph.Edge) string {
	return e.FilePath + "\x00" + e.From + "\x00" + string(e.Kind) + "\x00" + e.To
}

// boundIntroducedNames keeps whole names while the files they add to the
// catch-up, beyond those already in it (taken), fit in maxFiles. A name whose
// files don't fit is left alone entirely, never cut part way: moving the
// first callers of a common name and not the rest would leave the name's
// callers split between two targets. It returns the kept names, in the order
// given, and the names left alone. maxFiles <= 0 keeps everything.
func boundIntroducedNames(groups []introducedName, taken map[string]struct{}, maxFiles int) (kept []introducedName, cut []string) {
	if maxFiles <= 0 {
		return groups, nil
	}
	used := make(map[string]struct{})
	for _, group := range groups {
		var fresh []string
		for _, f := range group.files {
			if _, already := taken[f]; already {
				continue
			}
			if _, already := used[f]; already {
				continue
			}
			fresh = append(fresh, f)
		}
		if len(used)+len(fresh) > maxFiles {
			cut = append(cut, group.name)
			continue
		}
		for _, f := range fresh {
			used[f] = struct{}{}
		}
		kept = append(kept, group)
	}
	return kept, cut
}

// rebindIntroducedNames is the catch-up step for the declarations a mutation
// added (#2948). It looks up the references other files bound to another
// declaration of the same kind and name, keeps whole names within its own cap
// (after the files the catch-up already decides, taken), parks the kept
// references on the stub a fresh extraction gives them, and resolves their
// files' open references: each is decided again among all its candidates, the
// new declaration included, as a fresh index decides it, and stays open where
// a fresh index leaves it open. It returns the files whose references it
// decided, for the ref facts, and the resolver's stats.
//
// Parking and deciding happen in this one call, so no reader sees the
// references open. If the resolver's write is refused, the references stay
// parked in files the caller hands to the retry, which resolves them.
func (idx *Indexer) rebindIntroducedNames(
	added []declarationKey,
	batchFiles []string,
	taken map[string]struct{},
	markerBatch *reparsePendingEnrichmentBatch,
) ([]string, *resolver.ResolveStats) {
	if len(added) == 0 || idx.resolver == nil || idx.graph == nil {
		return nil, nil
	}
	saved := make(map[string]struct{}, len(batchFiles))
	for _, f := range batchFiles {
		saved[f] = struct{}{}
	}
	groups := idx.introducedNameReferrers(added, saved)
	if len(groups) == 0 {
		return nil, nil
	}
	maxFiles := idx.affectedByMaxFiles()
	kept, cut := boundIntroducedNames(groups, taken, maxFiles)
	if len(cut) > 0 {
		idx.reportIntroducedNamesCut(groups, kept, taken, maxFiles)
	}
	if len(kept) == 0 {
		return nil, nil
	}
	var moves []graph.EdgeReindex
	var files []string
	for _, group := range kept {
		for _, e := range group.edges {
			if move, ok := parkIntroducedReference(e, group.targets[e.To]); ok {
				moves = append(moves, move)
			}
		}
		files = appendUniqueSorted(files, group.files...)
	}
	if len(moves) == 0 {
		return nil, nil
	}
	idx.observeIncrementalCatchup("introduced_names", files)
	applyRestubMoves(idx.graph, moves, markerBatch)
	stats := idx.resolver.ResolveFilesOutgoing(files)
	idx.materializeDataflowParamsForFiles(files)
	idx.synthesizeAffectedExternalCalls(files)
	return files, stats
}

// rebindIntroducedNamesNow runs rebindIntroducedNames where the save resolves
// in place, with no catch-up after it, and writes the decided files' facts.
func (idx *Indexer) rebindIntroducedNamesNow(
	added []declarationKey,
	batchFiles []string,
	markerBatch *reparsePendingEnrichmentBatch,
) *resolver.ResolveStats {
	files, stats := idx.rebindIntroducedNames(added, batchFiles, nil, markerBatch)
	if len(files) == 0 {
		return stats
	}
	if markerBatch != nil && stats != nil && (stats.WriteRefused || len(stats.DroppedFiles) > 0) {
		// The references stay parked: the retry resolves their files.
		markerBatch.resolution.retryResolveFiles = append(markerBatch.resolution.retryResolveFiles, files...)
	}
	idx.observeIncrementalCatchup("ref_facts", files)
	idx.persistRefFactsForFiles(files)
	return stats
}

// parkIntroducedReference moves e off its target onto the stub a fresh
// extraction gives it, without the target's provenance: the reference is new
// to the resolver, which decides it from scratch. The stub follows the rules
// of a restub (restubStubForEdge, goModuleRestubTarget).
func parkIntroducedReference(e *graph.Edge, target *graph.Node) (graph.EdgeReindex, bool) {
	if e == nil || target == nil || graph.IsUnresolvedTarget(e.To) {
		return graph.EdgeReindex{}, false
	}
	oldTo := e.To
	stub, _ := restubStubForEdge(e, target, graph.UnresolvedMarker+target.Name)
	e.To = goModuleRestubTarget(e, stub)
	e.CrossRepo = false
	e.Origin, e.Tier, e.Confidence, e.ConfidenceLabel = "", "", 0, ""
	delete(e.Meta, "resolution")
	delete(e.Meta, graph.EdgeMetaResolveTerminal)
	delete(e.Meta, graph.EdgeMetaResolveTerminalReason)
	return graph.EdgeReindex{Edge: e, OldTo: oldTo}, true
}

// reportIntroducedNamesCut reports the files of the names left alone the way
// the affected-by bound reports its cut.
func (idx *Indexer) reportIntroducedNamesCut(groups, kept []introducedName, taken map[string]struct{}, maxFiles int) {
	considered := make(map[string]struct{})
	keptFiles := make(map[string]struct{})
	for _, group := range kept {
		for _, f := range group.files {
			keptFiles[f] = struct{}{}
		}
	}
	var dropped []string
	for _, group := range groups {
		for _, f := range group.files {
			if _, already := taken[f]; already {
				continue
			}
			considered[f] = struct{}{}
			if _, ok := keptFiles[f]; !ok && !slices.Contains(dropped, f) {
				dropped = append(dropped, f)
			}
		}
	}
	sort.Strings(dropped)
	idx.reportAffectedByTruncation("introduced_names", affectedByTruncation{
		Truncated: true, Cap: maxFiles, Considered: len(considered), Dropped: dropped,
	})
}

// stageAddedDeclarations gathers the stages' added declarations and the
// stages' files.
func stageAddedDeclarations(stages []*incrementalBatchStage) ([]declarationKey, []string) {
	var added []declarationKey
	files := make([]string, 0, len(stages))
	for _, stage := range stages {
		if stage == nil {
			continue
		}
		added = append(added, stage.addedDeclarations...)
		files = append(files, stage.graphPath)
	}
	return added, files
}

// recordAddedDeclarations files a save's added declarations for the deferred
// catch-up.
func (b *reparsePendingEnrichmentBatch) recordAddedDeclarations(added []declarationKey) {
	if b == nil || len(added) == 0 {
		return
	}
	if b.deferredAddedDeclarations == nil {
		b.deferredAddedDeclarations = make(map[declarationKey]struct{}, len(added))
	}
	for _, d := range added {
		b.deferredAddedDeclarations[d] = struct{}{}
	}
}

// takeAddedDeclarations hands the recorded declarations to one catch-up and
// forgets them.
func (b *reparsePendingEnrichmentBatch) takeAddedDeclarations() []declarationKey {
	if b == nil || len(b.deferredAddedDeclarations) == 0 {
		return nil
	}
	added := make([]declarationKey, 0, len(b.deferredAddedDeclarations))
	for d := range b.deferredAddedDeclarations {
		added = append(added, d)
	}
	b.deferredAddedDeclarations = nil
	sort.Slice(added, func(i, j int) bool {
		if added[i].name != added[j].name {
			return added[i].name < added[j].name
		}
		if added[i].kind != added[j].kind {
			return added[i].kind < added[j].kind
		}
		return added[i].receiver < added[j].receiver
	})
	return added
}
