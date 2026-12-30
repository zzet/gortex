package indexer

import (
	"context"
	"maps"
	"sort"

	"github.com/zzet/gortex/internal/graph"
)

// editDeltaDependents lists, repository-relative and sorted, the unchanged
// files that may bind a name the change now defines, and which the delta
// therefore re-derives from source beside the changed files:
//
//   - the files whose references park on a placeholder of a name the change
//     defines (the sparse closure walk's introduced-name arm);
//   - the importers of a changed file that introduces an importable name, as
//     far as they spell it (editDeltaImporters) — a caller written against a
//     function the edit adds, bound until now to the package's external
//     placeholder (the walk's reverse arm, restricted to the present changed
//     files' own file nodes; a deleted file's importers the engine re-derives
//     itself, deletion_importers.go).
//
// The resolver's incoming leg re-binds such a reference without re-deriving
// its file, but a whole index derives the file's type-resolved facts against
// the new declaration, and the go/types pass enriches only what the
// generation carries. A body or comment edit defines no new name, so it has no
// such dependent. Both arms are bounded by the walk's cap.
//
// The reverse dependents of a declaration whose shape changed (the callers of
// a function whose signature changed) are deliberately not re-derived: the
// per-save engine re-derives a file's own rows but not every derived family
// recorded at it (an inferred implements edge of a type in the file is lost),
// so re-deriving those callers costs rows the incoming leg keeps.
//
// Both arms need a name the change introduces, and the pass has already
// written the changed files' rows: current reads them. When nothing was
// deleted, the introduced names come from those rows (a referenceable
// (kind, name) a changed file now defines that its rows below lacked) and
// nothing is parsed: no name, no dependent; otherwise the placeholder arm is
// asked for exactly those names and the importer arm for the files among
// them that introduce an importable one (introducesNothingImportable). A
// deletion runs the closure walk as before (walked reports it).
func (b *SparseGenerationBuilder) editDeltaDependents(ctx context.Context, req BuildRequest, plan buildPlan, current graph.Store, goPackage func(dir string) []string) (out editDeltaDependentsPlan, err error) {
	if current == nil || len(plan.deleted) > 0 {
		out.walked = true
		out.files, err = b.editDeltaDependentsWalk(ctx, req, plan, current, goPackage, &out)
		return out, err
	}
	names, importable := editDeltaIntroducedNames(req, plan, current)
	if len(names) == 0 {
		if editDeltaDependentsCheck != nil {
			walked, err := b.editDeltaDependentsWalk(ctx, req, plan, current, goPackage, &editDeltaDependentsPlan{})
			editDeltaDependentsCheck(nil, walked, err)
		}
		return out, nil
	}
	limit, _ := b.builderClosureCap(req)
	walk := &closureWalk{
		b:       b,
		ctx:     ctx,
		req:     req,
		limit:   limit,
		deleted: map[string]struct{}{},
		seeds:   make(map[string]struct{}, len(plan.indexed)),
		chosen:  make(map[string]struct{}),
	}
	for _, rel := range plan.indexed {
		walk.seeds[builderGraphPath(req.RepoPrefix, rel)] = struct{}{}
	}
	found := make(map[string]struct{})
	walk.collectPlaceholderReferrers(names, found)
	if walk.err != nil {
		return out, walk.err
	}
	named := editDeltaImporters{b: b, req: req, current: current, goPackage: goPackage}
	if err := named.collect(ctx, importable); err != nil {
		return out, err
	}
	out.admit(walk, found, &named)
	if editDeltaDependentsCheck != nil {
		walked, err := b.editDeltaDependentsWalk(ctx, req, plan, current, goPackage, &editDeltaDependentsPlan{})
		editDeltaDependentsCheck(out.files, walked, err)
	}
	return out, nil
}

// editDeltaDependentsPlan is what editDeltaDependents decided.
type editDeltaDependentsPlan struct {
	files []string
	// walked reports that the closure walk planned them.
	walked bool
	// importersRead is how many times a file was read to see whether it
	// spells a name the change moved, the changed files among them.
	importersRead int
	// truncated reports that the cap left dependents out, incomplete that some
	// of them are known to use what the change moved. The difference is a file
	// whose importers were all taken because nothing tells which ones use it.
	truncated, incomplete bool
	cap                   int
	capSource             string
}

// admit takes the files waiting for a new name and the importers under the
// walk's cap. The importers that get a name through another one come last.
func (p *editDeltaDependentsPlan) admit(walk *closureWalk, waiting map[string]struct{}, named *editDeltaImporters) {
	p.importersRead = named.read
	maps.Copy(waiting, named.direct)
	for _, round := range []map[string]struct{}{waiting, named.through} {
		for _, graphPath := range walk.admitAll(round, closureDependent) {
			if rel, owned := builderRelPath(walk.req.RepoPrefix, graphPath); owned {
				p.files = append(p.files, rel)
			}
		}
	}
	sort.Strings(p.files)
	p.truncated = walk.dependentsTruncated
	p.incomplete = p.truncated && !named.everyone
	p.cap, p.capSource = walk.b.builderClosureCap(walk.req)
}

// editDeltaDependentsCheck, when set (tests), is handed every plan read from
// the pass's rows beside the closure walk's plan for the same change.
var editDeltaDependentsCheck func(rows, walked []string, err error)

// editDeltaIntroducedNames reads, for every present changed file, the
// referenceable symbol keys (stableSymbolKey) the pass's rows (current) carry
// and its rows in the view below do not. It returns their names and the
// graph paths of the files that introduce an importable one. It parses
// nothing.
func editDeltaIntroducedNames(req BuildRequest, plan buildPlan, current graph.Reader) (names map[string]struct{}, importable []string) {
	names = map[string]struct{}{}
	if len(plan.indexed) == 0 {
		return names, nil
	}
	paths := make([]string, 0, len(plan.indexed))
	for _, rel := range plan.indexed {
		paths = append(paths, builderGraphPath(req.RepoPrefix, rel))
	}
	sort.Strings(paths)
	below := req.Base.GetFileNodesByPaths(paths)
	for i, graphPath := range paths {
		before := make(map[string]symbolShape, len(below[graphPath]))
		for _, node := range semanticShapeNodes(below[graphPath]) {
			before[stableSymbolKey(node)] = symbolShape{}
		}
		after := make(map[string]symbolShape)
		for _, node := range semanticShapeNodes(current.GetFileNodes(graphPath)) {
			key := stableSymbolKey(node)
			after[key] = symbolShape{}
			if _, existed := before[key]; !existed {
				names[node.Name] = struct{}{}
			}
		}
		rel, _ := builderRelPath(req.RepoPrefix, paths[i])
		if !introducesNothingImportable(rel, before, after) {
			importable = append(importable, graphPath)
		}
	}
	return names, importable
}

// editDeltaDependentsWalk is the closure walk behind editDeltaDependents: it
// extracts the changed files again and places both arms.
func (b *SparseGenerationBuilder) editDeltaDependentsWalk(ctx context.Context, req BuildRequest, plan buildPlan, current graph.Store, goPackage func(dir string) []string, report *editDeltaDependentsPlan) ([]string, error) {
	present := make(map[string]struct{}, len(plan.indexed))
	for _, rel := range plan.indexed {
		present[rel] = struct{}{}
	}
	deleted := make(map[string]struct{}, len(plan.deleted))
	for _, rel := range plan.deleted {
		deleted[rel] = struct{}{}
	}
	if len(present)+len(deleted) == 0 {
		return nil, nil
	}
	limit, _ := b.builderClosureCap(req)
	walk := &closureWalk{
		b:       b,
		ctx:     ctx,
		req:     req,
		limit:   limit,
		deleted: deleted,
		seeds:   make(map[string]struct{}, len(present)+len(deleted)),
		chosen:  make(map[string]struct{}),
	}
	seeds := make([]string, 0, len(present)+len(deleted))
	for rel := range present {
		seeds = append(seeds, builderGraphPath(req.RepoPrefix, rel))
	}
	for rel := range deleted {
		seeds = append(seeds, builderGraphPath(req.RepoPrefix, rel))
	}
	sort.Strings(seeds)
	for _, graphPath := range seeds {
		walk.seeds[graphPath] = struct{}{}
	}
	dependents := make(map[string]struct{})
	declared := make(map[string]struct{})
	target := walk.collectIntroduced(present, dependents, declared)
	if walk.err != nil {
		return nil, walk.err
	}
	seedNodeIDs, err := builderSemanticSeedNodeIDs(ctx, req, seeds, deleted, target)
	if err != nil {
		return nil, err
	}
	// A present changed file's own node is a reverse seed exactly when the
	// change introduces a name an importer can reach
	// (builderSemanticSeedNodeIDs). A deleted file's importers are the
	// engine's own (deletion_importers.go): it re-derives them in the pass.
	var fileSeeds []string
	for _, id := range seedNodeIDs.reverse {
		rel, owned := builderRelPath(req.RepoPrefix, id)
		if !owned {
			continue
		}
		if _, isPresent := present[rel]; isPresent {
			fileSeeds = append(fileSeeds, id)
		}
	}
	// An added file has no node below to be a reverse seed, but the importers
	// of its Go package can wait for what it introduces.
	for rel, file := range target.files {
		id := builderGraphPath(req.RepoPrefix, rel)
		if file.complete && !introducesNothingImportable(rel, nil, file.shapes) && len(req.Base.GetFileNodes(id)) == 0 {
			fileSeeds = append(fileSeeds, id)
		}
	}
	sort.Strings(fileSeeds)
	named := editDeltaImporters{b: b, req: req, current: current, goPackage: goPackage}
	if current == nil {
		if err := b.collectDependents(ctx, req, fileSeeds, dependents); err != nil {
			return nil, err
		}
	} else {
		if err := named.collect(ctx, fileSeeds); err != nil {
			return nil, err
		}
	}
	report.admit(walk, dependents, &named)
	return report.files, nil
}
