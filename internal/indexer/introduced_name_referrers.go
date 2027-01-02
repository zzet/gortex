package indexer

import (
	"slices"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// introducedName is one method name a batch added a declaration of, with the
// calls elsewhere that are bound to another method of that name: the ones the
// new method may take over (#2948).
type introducedName struct {
	name    string
	files   []string               // the referrer files, sorted
	edges   []*graph.Edge          // the bound references to park and decide again
	targets map[string]*graph.Node // the declarations they are bound to, by ID
	unread  bool                   // left alone by the row budget with calls unread
}

// introducedNameReferrers looks up, for every added method name, the other
// methods of that name in this repository, in the added method's language and
// outside the batch's files, and the calls on an object bound to them from
// this repository's files outside the batch. A save that adds a method changes
// the candidates of every `x.name()` whose receiver type is not known, but a
// call another file already bound keeps its target: the save re-resolves only
// open references.
//
// Only such calls are looked up. A type, a field or a function is reached by
// an import, a path or a type, which a declaration elsewhere doesn't change;
// deciding those again in the catch-up, without the passes that bound them,
// would move them where a fresh index doesn't.
//
// It runs in the catch-up, not in the save: the other declarations and their
// references are untouched by the save, so the save only records the added
// declarations. A link a language server confirmed is never returned: a new
// declaration elsewhere doesn't make it doubtful, and once parked it could
// come back only as a guess (#3029).
//
// The lookup applies the step's own cap while it reads, taking the names in
// name order. It keeps whole names while the files they add, beyond those
// already in the catch-up (taken), fit in maxFiles; a name whose files don't
// fit is left alone entirely, never cut part way, since moving the first
// callers of a common name and not the rest would leave them split between
// two targets. A name's calls are read a chunk of declarations at a time, and
// the reading stops once its files pass what is left of the cap, so a common
// name costs at most about the cap to drop.
//
// The calls the filters drop (typed ones, ones a language server confirmed)
// add no files, so the reading is also bounded in rows: every call row read,
// kept or not, counts against introducedNameRowBudget(maxFiles), shared by
// all the names. Once the rows read reach it, a name with declarations left
// unread is left alone whole the same way, and every later name is left
// alone unread; a name read to its end is decided as usual. Only when the
// budget leaves a name unread are the names read again by ascending
// declaration count, then by name, so a name with many declarations can't
// leave a cheap one unread by sorting before it. The file cap still takes
// the names read in name order, and the calls already read are not read
// from the store again. Under the budget, the result is the lookup without
// it.
//
// It returns the kept names and the names left alone, both sorted by name;
// a name left alone holds only the files read before it stopped. maxFiles
// <= 0 keeps everything.
func (idx *Indexer) introducedNameReferrers(added []declarationKey, batchFiles, taken map[string]struct{}, maxFiles int) (kept, cut []introducedName) {
	// The receivers and languages of the added methods, by name.
	byName := make(map[string]*introducedAdded)
	languages := make(map[string]struct{})
	for _, d := range added {
		if d.name == "" || d.kind != graph.KindMethod {
			continue
		}
		a := byName[d.name]
		if a == nil {
			a = &introducedAdded{receivers: make(map[string]struct{}), languages: make(map[string]struct{})}
			byName[d.name] = a
		}
		a.receivers[d.receiver] = struct{}{}
		a.languages[d.language] = struct{}{}
		languages[d.language] = struct{}{}
	}
	if len(byName) == 0 || idx.graph == nil {
		return nil, nil
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	var langs []string // none: any language, for a declaration without one
	if _, unknown := languages[""]; !unknown {
		langs = sortedStringKeys(languages)
	}
	nodes := graph.FindNodesByNamesInRepoLanguages(idx.graph, names, idx.repoPrefix, langs)
	// Each name's declarations: methods of the name that a call bound to
	// them may now mean the added one instead.
	declared := make(map[string]introducedDeclared, len(names))
	for _, name := range names {
		a := byName[name]
		_, anyLanguage := a.languages[""]
		targets := make(map[string]*graph.Node)
		var ids []string
		for _, n := range nodes[name] {
			if n == nil || n.ID == "" || n.FilePath == "" || n.RepoPrefix != idx.repoPrefix || n.Kind != graph.KindMethod {
				continue
			}
			if _, ok := a.languages[n.Language]; !ok && !anyLanguage {
				continue
			}
			if !otherReceiverAdded(a.receivers, stringMeta(n.Meta, "receiver")) {
				continue
			}
			if _, inBatch := batchFiles[n.FilePath]; inBatch {
				continue
			}
			if _, seen := targets[n.ID]; !seen {
				targets[n.ID] = n
				ids = append(ids, n.ID)
			}
		}
		sort.Strings(ids)
		declared[name] = introducedDeclared{targets: targets, ids: ids}
	}
	// A declaration's calls are read from the store once: the second order
	// below reuses what the first one read.
	read := make(map[string][]*graph.Edge)
	callsOf := func(chunk []string) map[string][]*graph.Edge {
		var missing []string
		for _, id := range chunk {
			if _, ok := read[id]; !ok {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			calls := graph.InEdgesByNodeIDsOfKinds(idx.graph, missing, []graph.EdgeKind{graph.EdgeCalls})
			for _, id := range missing {
				read[id] = calls[id]
			}
		}
		return read
	}
	maxRows := introducedNameRowBudget(maxFiles)
	// The names are read in name order first, applying the cap as they are
	// read. Unless the row budget left a name unread, that is the whole result.
	kept, cut = idx.introducedNamesInNameOrder(names, byName, declared, callsOf, batchFiles, taken, maxFiles, maxRows)
	if !anyUnread(cut) {
		return kept, cut
	}
	// The budget ran out. The names with the fewest declarations are read
	// first then, so a name with many declarations can't leave a cheap one
	// unread just by sorting before it; the file cap still takes the names
	// read in name order.
	order := slices.Clone(names)
	sort.SliceStable(order, func(i, j int) bool {
		return len(declared[order[i]].ids) < len(declared[order[j]].ids)
	})
	groups := make(map[string]*introducedName, len(names))
	// A name whose own files beyond taken pass the cap is left alone whatever
	// the names before it keep, so its reading stops there.
	tooMany := make(map[string]bool)
	rows := 0 // call rows read in this order, kept or not
	for _, name := range order {
		a := byName[name]
		targets, ids := declared[name].targets, declared[name].ids
		group := &introducedName{name: name, targets: make(map[string]*graph.Node)}
		groups[name] = group
		if len(ids) > 0 && maxRows > 0 && rows >= maxRows {
			group.unread = true // the budget ran out before this name
			continue
		}
		files := make(map[string]struct{})
		fresh := 0 // files beyond taken
		for start := 0; start < len(ids); start += introducedNameReadChunk {
			chunk := ids[start:min(start+introducedNameReadChunk, len(ids))]
			calls := callsOf(chunk)
			for _, id := range chunk {
				rows += len(calls[id])
				for _, e := range calls[id] {
					if !idx.introducedNameCall(e, targets[id], a.receivers, batchFiles) {
						continue
					}
					group.edges = append(group.edges, e)
					group.targets[id] = targets[id]
					if _, seen := files[e.FilePath]; seen {
						continue
					}
					files[e.FilePath] = struct{}{}
					if _, already := taken[e.FilePath]; !already {
						fresh++
					}
				}
			}
			if maxFiles > 0 && fresh > maxFiles {
				tooMany[name] = true
				break
			}
			// At the row budget, a name with chunks left unread is left alone;
			// one read to its end is decided as usual.
			if maxRows > 0 && rows >= maxRows && start+introducedNameReadChunk < len(ids) {
				group.unread = true
				break
			}
		}
		group.files = sortedStringKeys(files)
	}
	kept, cut = nil, nil
	used := make(map[string]struct{})
	for _, name := range names {
		group := groups[name]
		if group.unread || tooMany[name] {
			group.edges = nil
			cut = append(cut, *group)
			continue
		}
		if len(group.edges) == 0 {
			continue
		}
		fresh := 0 // files beyond taken and the names kept so far
		for _, f := range group.files {
			_, already := taken[f]
			_, kept := used[f]
			if !already && !kept {
				fresh++
			}
		}
		if maxFiles > 0 && len(used)+fresh > maxFiles {
			group.edges = nil
			cut = append(cut, *group)
			continue
		}
		for _, f := range group.files {
			if _, already := taken[f]; !already {
				used[f] = struct{}{}
			}
		}
		sort.Slice(group.edges, func(i, j int) bool { return edgeOrderKey(group.edges[i]) < edgeOrderKey(group.edges[j]) })
		kept = append(kept, *group)
	}
	return kept, cut
}

// introducedAdded holds the receivers and languages of the methods a save
// added under one name.
type introducedAdded struct{ receivers, languages map[string]struct{} }

// introducedDeclared holds a name's declarations whose calls the lookup reads:
// methods of the name that a call bound to them may now mean the added one
// instead, by ID and sorted.
type introducedDeclared struct {
	targets map[string]*graph.Node
	ids     []string
}

// introducedNamesInNameOrder reads the names in name order and applies the
// cap as it reads: a name is read a chunk of declarations at a time until its
// files beyond taken and the names kept before it pass maxFiles, and a name
// with chunks left once maxRows rows are read is left alone unread, as is
// every name after it. Without the row budget this is the whole lookup.
func (idx *Indexer) introducedNamesInNameOrder(names []string, byName map[string]*introducedAdded, declared map[string]introducedDeclared, callsOf func([]string) map[string][]*graph.Edge, batchFiles, taken map[string]struct{}, maxFiles, maxRows int) (kept, cut []introducedName) {
	used := make(map[string]struct{})
	rows := 0 // call rows read so far, kept or not
	for _, name := range names {
		a := byName[name]
		targets, ids := declared[name].targets, declared[name].ids
		group := introducedName{name: name, targets: make(map[string]*graph.Node)}
		if len(ids) > 0 && maxRows > 0 && rows >= maxRows {
			group.unread = true // the budget ran out before this name
			cut = append(cut, group)
			continue
		}
		files := make(map[string]struct{})
		fresh := 0 // files beyond taken and the names kept so far
		over, unread := false, false
		for start := 0; start < len(ids) && !over; start += introducedNameReadChunk {
			chunk := ids[start:min(start+introducedNameReadChunk, len(ids))]
			calls := callsOf(chunk)
			for _, id := range chunk {
				rows += len(calls[id])
				for _, e := range calls[id] {
					if !idx.introducedNameCall(e, targets[id], a.receivers, batchFiles) {
						continue
					}
					group.edges = append(group.edges, e)
					group.targets[id] = targets[id]
					if _, seen := files[e.FilePath]; seen {
						continue
					}
					files[e.FilePath] = struct{}{}
					_, already := taken[e.FilePath]
					_, kept := used[e.FilePath]
					if !already && !kept {
						fresh++
					}
				}
			}
			over = maxFiles > 0 && len(used)+fresh > maxFiles
			// At the row budget, a name with chunks left unread is left alone;
			// one read to its end is decided as usual.
			unread = maxRows > 0 && rows >= maxRows && start+introducedNameReadChunk < len(ids)
			over = over || unread
		}
		if len(group.edges) == 0 && !over {
			continue
		}
		group.files = sortedStringKeys(files)
		if over {
			group.edges, group.unread = nil, unread
			cut = append(cut, group)
			continue
		}
		for _, f := range group.files {
			if _, already := taken[f]; !already {
				used[f] = struct{}{}
			}
		}
		sort.Slice(group.edges, func(i, j int) bool { return edgeOrderKey(group.edges[i]) < edgeOrderKey(group.edges[j]) })
		kept = append(kept, group)
	}
	return kept, cut
}

// anyUnread reports whether the row budget left one of the names unread.
func anyUnread(cut []introducedName) bool {
	for _, g := range cut {
		if g.unread {
			return true
		}
	}
	return false
}

// introducedNameRowsPerFile sets the lookup's row budget from its file cap:
// the call rows read, kept or filtered out, may come to this many per file of
// the cap.
const introducedNameRowsPerFile = 20

// introducedNameRowBudget is how many call rows the lookup reads, across all
// the names, before it leaves the rest alone. maxFiles <= 0 reads everything.
func introducedNameRowBudget(maxFiles int) int {
	if maxFiles <= 0 {
		return 0
	}
	return maxFiles * introducedNameRowsPerFile
}

// introducedNameReadChunk is how many declarations of a name one in-edge read
// covers, between the checks against the cap.
const introducedNameReadChunk = 64

// introducedNameCall reports whether e is a call the step decides again: a
// call on an object bound to target, from a file of this repository outside
// the batch, not marked cross-repo, not confirmed by a language server and
// not decided from types (typedLink). A call from another repository is that
// repository's to decide, with the cross-repo pass after it.
//
// A call whose receiver is a known class, by its recorded type or a class name
// it is called through, is decided again only when that class gained a method
// of the name (added) and isn't target's own. Otherwise target may be the
// method the class inherits, and the catch-up can't walk the inheritance chain
// to find it again: `Index.as_view()` bound to `View.as_view` would end open.
func (idx *Indexer) introducedNameCall(e *graph.Edge, target *graph.Node, added, batchFiles map[string]struct{}) bool {
	if e == nil || target == nil || e.To != target.ID || e.FilePath == "" || e.Kind != graph.EdgeCalls || e.CrossRepo || confirmedLink(e) || typedLink(e) {
		return false
	}
	if _, own := builderRelPath(idx.repoPrefix, e.FilePath); !own {
		return false
	}
	if _, inBatch := batchFiles[e.FilePath]; inBatch {
		return false
	}
	if !callOnObject(e, target) {
		return false
	}
	class, known := receiverClass(e)
	if sameTypeName(class, stringMeta(target.Meta, "receiver")) {
		return false
	}
	if !known {
		return true
	}
	for receiver := range added {
		if sameTypeName(class, receiver) {
			return true
		}
	}
	return false
}

// receiverClass returns the class a call's receiver is known to be: its
// recorded type, or the class it is called through (`Index.as_view()`,
// `Index::asView()`). A PHP `parent::` or `self::` call is known too, under
// that word: the class is the caller's own or its parent's. JavaScript and
// TypeScript record any bare receiver's spelling, so there only a capitalised
// one counts as a class, as the Python and Java readers decide before they
// record it. A PHP property whose type the reader took from a doc comment
// (`$this->io->writeError()`) is known with no name: the resolver follows the
// property's type in a full index, which the catch-up can't. In Go a type
// other than the target's own is an interface or an embedding, not a class the
// target is inherited by, so a Go receiver type keeps the rule of the same
// type only.
func receiverClass(e *graph.Edge) (string, bool) {
	if t := stringMeta(e.Meta, "receiver_type"); t != "" {
		return t, !strings.HasSuffix(e.FilePath, ".go")
	}
	if stringMeta(e.Meta, "php_property_root") != "" || stringMeta(e.Meta, "php_property_path") != "" {
		return "", true
	}
	if closureJSTSPath(e.FilePath) {
		name := stringMeta(e.Meta, "receiver_name")
		return name, name != "" && name[0] >= 'A' && name[0] <= 'Z'
	}
	name := staticReceiver(e)
	return name, name != ""
}

// sameTypeName reports whether two type spellings name the same bare type,
// ignoring a pointer or reference mark, type arguments and any qualifier: a
// recorded receiver type and a method's receiver are spelled differently by
// different parsers (`*State`, `pkg.State`, `\App\State`, `State<T>`).
func sameTypeName(a, b string) bool {
	a, b = bareReceiverType(a), bareReceiverType(b)
	return a != "" && a == b
}

func bareReceiverType(t string) string {
	t = strings.TrimLeft(strings.TrimSpace(t), "*&")
	if i := strings.IndexAny(t, "<[("); i >= 0 {
		t = t[:i]
	}
	if i := strings.LastIndexAny(t, "\\/"); i >= 0 {
		t = t[i+1:]
	}
	return bareTypeName(t)
}

// otherReceiverAdded reports whether a method of another receiver than the
// target's was added. A method added with the target's own receiver name may
// be the first half of a move, whose calls follow it as they follow any moved
// declaration (FormerTargets); deciding them here first would cut across that.
// At the save that adds it, a move can't be told from an unrelated class of
// the same name in another module, so both are left alone (#2948).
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

// typedLink reports a link a type check decided in the full index
// (`semantic_source`, such as `php-types`), whatever the receiver recorded: the
// catch-up has no type check to decide it again with.
func typedLink(e *graph.Edge) bool {
	return stringMeta(e.Meta, "semantic_source") != ""
}

func edgeOrderKey(e *graph.Edge) string {
	return e.FilePath + "\x00" + e.From + "\x00" + string(e.Kind) + "\x00" + e.To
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
	maxFiles := idx.affectedByMaxFiles()
	kept, cut := idx.introducedNameReferrers(added, saved, taken, maxFiles)
	if len(cut) > 0 {
		idx.reportIntroducedNamesCut(kept, cut, taken, maxFiles)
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
	var stats *resolver.ResolveStats
	if idx.incrementalResolveFilesHook != nil {
		stats = idx.incrementalResolveFilesHook(files)
	} else {
		stats = idx.resolver.ResolveFilesOutgoing(files)
	}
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
	if e.Meta == nil {
		e.Meta = make(map[string]any)
	}
	e.Meta[graph.TakenFromMeta] = oldTo // for the save that removes the new one again
	e.To = goModuleRestubTarget(e, stub)
	e.CrossRepo = false
	e.Origin, e.Tier, e.Confidence, e.ConfidenceLabel = "", "", 0, ""
	delete(e.Meta, "resolution")
	delete(e.Meta, graph.EdgeMetaResolveTerminal)
	delete(e.Meta, graph.EdgeMetaResolveTerminalReason)
	return graph.EdgeReindex{Edge: e, OldTo: oldTo}, true
}

// reportIntroducedNamesCut reports the files of the names left alone the way
// the affected-by bound reports its cut. A name left alone holds only the files
// read before the lookup stopped, so Considered is a lower bound. A name the
// row budget left with calls unread may name no file at all (its calls read so
// far were all typed or confirmed); it counts as one dropped file without a
// name, so the cut still marks the derived fan-out incomplete.
func (idx *Indexer) reportIntroducedNamesCut(kept, cut []introducedName, taken map[string]struct{}, maxFiles int) {
	considered := make(map[string]struct{})
	keptFiles := make(map[string]struct{})
	for _, group := range kept {
		for _, f := range group.files {
			if _, already := taken[f]; !already {
				keptFiles[f] = struct{}{}
				considered[f] = struct{}{}
			}
		}
	}
	dropped := make(map[string]struct{})
	unnamed := 0
	for _, group := range cut {
		named := false
		for _, f := range group.files {
			if _, already := taken[f]; already {
				continue
			}
			considered[f] = struct{}{}
			if _, ok := keptFiles[f]; !ok {
				dropped[f] = struct{}{}
				named = true
			}
		}
		if group.unread && !named {
			unnamed++
		}
	}
	idx.reportAffectedByTruncation("introduced_names", affectedByTruncation{
		Truncated: true, Cap: maxFiles, Considered: len(considered), Dropped: sortedStringKeys(dropped), Unnamed: unnamed,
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
		if added[i].receiver != added[j].receiver {
			return added[i].receiver < added[j].receiver
		}
		return added[i].language < added[j].language
	})
	return added
}

// noteRemovedMethods notes the names of which fresh, the file's nodes after the
// save, has fewer methods than prior.
func (b *reparsePendingEnrichmentBatch) noteRemovedMethods(prior, fresh []*graph.Node) {
	if b == nil {
		return
	}
	left := make(map[string]int)
	for _, n := range prior {
		if n != nil && n.Kind == graph.KindMethod && n.Name != "" {
			left[n.Name]++
		}
	}
	for _, n := range fresh {
		if n != nil && n.Kind == graph.KindMethod && left[n.Name] > 0 {
			left[n.Name]--
		}
	}
	for name, n := range left {
		if n > 0 {
			b.removedMethods = appendUniqueSorted(b.removedMethods, name)
		}
	}
}

// relinkTakenCalls links the calls again that were open because they could mean one
// of the removed methods or another one that is left. It is nil if there are none.
func (idx *Indexer) relinkTakenCalls(b *reparsePendingEnrichmentBatch) *resolver.ResolveStats {
	if b == nil || len(b.removedMethods) == 0 || idx.graph == nil || idx.resolver == nil {
		return nil
	}
	var names []string
	found := graph.FindNodesByNamesInRepoLanguages(idx.graph, b.removedMethods, idx.repoPrefix, nil)
	for _, name := range b.removedMethods {
		if slices.ContainsFunc(found[name], func(n *graph.Node) bool { return n != nil && n.Kind == graph.KindMethod }) {
			names = append(names, name)
		}
	}
	b.removedMethods = nil
	if len(names) == 0 {
		return nil
	}
	stats := idx.resolver.ResolveTakenCallsForNames(names, []string{idx.repoPrefix})
	b.recordResolveStats(stats)
	return stats
}
