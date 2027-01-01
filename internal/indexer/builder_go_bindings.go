package indexer

import (
	"context"
	"maps"
	"path"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// Which folder provides a Go import is decided by the go.mod and go.work files
// alone: module paths, replace directives and the modules a workspace uses. An
// edit of one of them can therefore move what an unchanged file's import binds
// to, and nothing in the graph leads from the manifest to that file, nor to the
// folder the import now means.

// goBindingReadBatch is how many files' stored imports one read asks for.
const goBindingReadBatch = 4096

// goBindingManifestsMoved reports whether the change set edits a go.mod or
// go.work in a way that can move the folder an import binds to. A requirement,
// a go version or a comment can't. A manifest whose old content is not at hand
// counts as moved.
func goBindingManifestsMoved(ctx context.Context, req BuildRequest) (bool, error) {
	target := newGoManifests(req.Target)
	for _, change := range req.Changes {
		base := path.Base(change.Path)
		if base != goModPath && base != goWorkPath {
			continue
		}
		if change.Kind != LayerPathModified || req.readBaseFile == nil {
			return true, nil
		}
		before, err := req.readBaseFile(ctx, change.Path)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		if err != nil || len(before) > goManifestMaxBytes {
			return true, nil //nolint:nilerr // the old content is unknown then, not failed
		}
		after, refused, err := target.read(ctx, change.Path)
		if err != nil {
			return false, err
		}
		if refused != nil {
			return true, nil
		}
		dir := goParentDir(change.Path)
		if base == goModPath && !reflect.DeepEqual(parseGoModuleManifest(dir, before), parseGoModuleManifest(dir, after)) ||
			base == goWorkPath && !reflect.DeepEqual(parseGoWorkspaceManifest(dir, before), parseGoWorkspaceManifest(dir, after)) {
			return true, nil
		}
	}
	return false, nil
}

// goBindings answers, for the target state, which folders an import can bind
// to. It asks the ownership rule the resolver asks, over the same candidates:
// the folders that share the import's last path segment.
type goBindings struct {
	repoPrefix string
	owner      resolver.GoPackageOwnershipLookup
	// files holds the target's files by graph path, folders the folders
	// (graph paths) by their last segment.
	files   map[string]struct{}
	folders map[string][]string
	// probes holds one Go file and one file of another language per folder:
	// the rule reads nothing else of a candidate.
	probes map[string][2]string
	// answers keeps what providers found, per folder of the importing file.
	answers map[[2]string]goBindingProviders
}

// goBindingProviders is the folders an import can bind to. certain is false
// when none is known to provide the package and the resolver picks one of them
// by name.
type goBindingProviders struct {
	folders []string
	certain bool
}

func (w *closureWalk) newGoBindings() (*goBindings, error) {
	w.buildDirIndexes()
	b := &goBindings{
		repoPrefix: w.req.RepoPrefix,
		files:      make(map[string]struct{}, len(w.fileIndex)),
		folders:    make(map[string][]string),
		probes:     make(map[string][2]string),
		answers:    make(map[[2]string]goBindingProviders),
	}
	goFiles := make(map[string]string)
	add := func(file string, isGo bool) {
		if _, known := b.files[file]; known {
			return
		}
		b.files[file] = struct{}{}
		dir := path.Dir(file)
		probes, known := b.probes[dir]
		if !known {
			b.folders[path.Base(dir)] = append(b.folders[path.Base(dir)], dir)
		}
		if isGo {
			probes[0] = file
		} else {
			probes[1] = file
		}
		b.probes[dir] = probes
		if rel, owned := builderRelPath(w.req.RepoPrefix, file); owned && isGo {
			goFiles[file] = goParentDir(rel)
		}
	}
	for file := range w.fileIndex {
		if rel, owned := builderRelPath(w.req.RepoPrefix, file); owned {
			if _, gone := w.deleted[rel]; gone {
				continue
			}
		}
		add(file, w.fileLanguage[file] == "go")
	}
	for _, change := range w.req.Changes {
		if change.Kind == LayerPathAdded && strings.HasSuffix(change.Path, ".go") {
			add(builderGraphPath(w.req.RepoPrefix, change.Path), true)
		}
	}
	owner, err := goPackageOwnershipFromFiles(w.ctx, w.req.Target, w.req.RepoPrefix, goFiles)
	b.owner = owner
	return b, err
}

// providers returns the folders an import of importPath in file can bind to.
func (b *goBindings) providers(file, importPath string) goBindingProviders {
	key := [2]string{path.Dir(file), importPath}
	if known, ok := b.answers[key]; ok {
		return known
	}
	var exact, guesses []string
	for _, dir := range b.folders[path.Base(importPath)] {
		verdict := resolver.GoPackageOwnershipDifferent
		for _, probe := range b.probes[dir] {
			if probe == "" {
				continue
			}
			switch b.owner(resolver.GoImportCandidate{
				ImporterRepoPrefix: b.repoPrefix, ImporterFilePath: file, ImportPath: importPath,
				CandidateRepoPrefix: b.repoPrefix, CandidateFilePath: probe,
			}) {
			case resolver.GoPackageOwnershipExact:
				verdict = resolver.GoPackageOwnershipExact
			case resolver.GoPackageOwnershipUnknown:
				if verdict == resolver.GoPackageOwnershipDifferent {
					verdict = resolver.GoPackageOwnershipUnknown
				}
			}
		}
		switch verdict {
		case resolver.GoPackageOwnershipExact:
			exact = append(exact, dir)
		case resolver.GoPackageOwnershipUnknown:
			guesses = append(guesses, dir)
		}
	}
	answer := goBindingProviders{folders: guesses}
	if len(exact) > 0 {
		answer = goBindingProviders{folders: exact, certain: true}
	}
	b.answers[key] = answer
	return answer
}

// moved reports whether the files a Go file's imports are bound to in the layer
// below are other than the target's manifests say, the folders its imports bind
// to in the target, and the folders they no longer bind to.
//
// The stored bindings are compared, not the manifests' two contents: a layer is
// right when its links are the target's, whatever moved them.
func (b *goBindings) moved(file string, importPaths []string, stored []*graph.Edge) (folders map[string]struct{}, left []string, moved bool) {
	bound := make(map[string]struct{}) // the folders bound to
	for _, edge := range stored {
		if edge == nil || edge.Kind != graph.EdgeImports {
			continue
		}
		if _, here := b.files[edge.To]; here {
			bound[path.Dir(edge.To)] = struct{}{}
		} else if _, owned := builderRelPath(b.repoPrefix, edge.To); owned && strings.HasSuffix(edge.To, ".go") {
			moved = true // a file the target no longer has
		}
	}
	folders = make(map[string]struct{})
	for _, importPath := range importPaths {
		providers := b.providers(file, importPath)
		if len(providers.folders) == 0 {
			continue
		}
		if !slices.ContainsFunc(providers.folders, func(dir string) bool { _, ok := bound[dir]; return ok }) ||
			!providers.certain && len(providers.folders) > 1 {
			moved = true
		}
		for _, dir := range providers.folders {
			folders[dir] = struct{}{}
		}
	}
	for dir := range bound {
		if _, provides := folders[dir]; !provides {
			left = append(left, dir)
			moved = true
		}
	}
	return folders, left, moved
}

// goReboundFiles is what a change set's go.mod and go.work edits move.
type goReboundFiles struct {
	// folders holds, per moved file, the folders (graph paths) it binds to now.
	folders map[string]map[string]struct{}
	// left holds the folders, with the ones below them, that an import moved
	// away from: the whole module that provided the package, since its other
	// packages come along with it.
	left goLeftFolders
}

// goLeftFolders are folders (graph paths) whose packages some importer got
// before a go.mod or go.work edit and no longer gets. Each maps to the folders
// of the modules nested below it, which the edit leaves where they are.
type goLeftFolders map[string]map[string]struct{}

// holding returns the left folder whose module a file belongs to.
func (l goLeftFolders) holding(file string) (string, bool) {
	if len(l) == 0 {
		return "", false
	}
	var passed []string
	for dir := path.Dir(file); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if nested, left := l[dir]; left {
			own := !slices.ContainsFunc(passed, func(below string) bool { _, module := nested[below]; return module })
			return dir, own
		}
		passed = append(passed, dir)
	}
	return "", false
}

// imported reports whether one of a file's edges imports from a left folder's
// module.
func (l goLeftFolders) imported(folder string, edges []*graph.Edge) bool {
	return slices.ContainsFunc(edges, func(edge *graph.Edge) bool {
		if edge == nil || edge.Kind != graph.EdgeImports {
			return false
		}
		from, left := l.holding(edge.To)
		return left && from == folder
	})
}

// staleFrom reports whether an edge that a compiler recorded in the layer below
// leads from a file into a left folder that the file has no import into now.
// Only the compiler knows such a target when the file reached it through a
// package in between, so nothing the pass derives contradicts it.
func (l goLeftFolders) staleFrom(edge *graph.Edge, edgesNow []*graph.Edge) bool {
	if edge == nil {
		return false
	}
	target, _, _ := strings.Cut(edge.To, "::")
	folder, left := l.holding(target)
	if !left || strings.HasPrefix(edge.FilePath, folder+"/") {
		return false
	}
	return !l.imported(folder, edgesNow)
}

// collectRebound finds the Go files with an import that the change set's go.mod
// and go.work edits bind to another folder, and the ones that reach a package
// of the module left behind without importing it. It adds the unchanged ones to
// dependents.
func (w *closureWalk) collectRebound(dependents map[string]struct{}) (goReboundFiles, error) {
	var none goReboundFiles
	if moved, err := goBindingManifestsMoved(w.ctx, w.req); err != nil || !moved {
		return none, err
	}
	bindings, err := w.newGoBindings()
	if err != nil || bindings.owner == nil {
		return none, err
	}
	manifests := newGoManifests(w.req.Target)
	// The scoped read collectGoModDependents makes, for the same reason: every
	// repository of the corpus has import nodes.
	scoped := graph.NewDeltaWriter(w.req.Base, nil)
	importPaths := make(map[string][]string)
	for node := range scoped.NodesInScopeSeq([]string{w.req.RepoPrefix}, nil, graph.KindImport) {
		if err := w.ctx.Err(); err != nil {
			return none, err
		}
		if _, here := bindings.files[node.FilePath]; !here || !strings.HasSuffix(node.FilePath, ".go") {
			continue
		}
		// An import no folder here shares a name with is bound outside the
		// repository on both sides.
		if spec, _ := node.Meta["path"].(string); len(bindings.folders[path.Base(spec)]) > 0 {
			importPaths[node.FilePath] = append(importPaths[node.FilePath], spec)
		}
	}
	files := make([]string, 0, len(importPaths))
	for file := range importPaths {
		files = append(files, file)
	}
	sort.Strings(files)
	rebound := goReboundFiles{folders: make(map[string]map[string]struct{}), left: make(goLeftFolders)}
	gained := make(map[string]map[string]struct{}) // per left folder, what its importers got instead
	for batch := range slices.Chunk(files, goBindingReadBatch) {
		if err := w.ctx.Err(); err != nil {
			return none, err
		}
		stored := w.req.Base.GetOutEdgesByNodeIDs(batch)
		for _, file := range batch {
			folders, left, moved := bindings.moved(file, importPaths[file], stored[file])
			if !moved {
				continue
			}
			rebound.folders[file] = folders
			if _, seed := w.seeds[file]; !seed {
				dependents[file] = struct{}{}
			}
			for _, dir := range left {
				module, whole, err := w.goModuleFolder(manifests, dir, file)
				if err != nil {
					return none, err
				}
				if whole {
					dir = module
				}
				rebound.left[dir] = nil
				if gained[dir] == nil {
					gained[dir] = make(map[string]struct{})
				}
				maps.Copy(gained[dir], folders)
			}
		}
	}
	if err := w.findNestedInLeft(manifests, bindings, rebound.left); err != nil {
		return none, err
	}
	if err := w.collectReachingLeft(bindings, rebound, gained, dependents); err != nil {
		return none, err
	}
	return rebound, w.ctx.Err()
}

// findNestedInLeft fills in the modules nested below each left folder.
func (w *closureWalk) findNestedInLeft(manifests *goManifests, bindings *goBindings, left goLeftFolders) error {
	if len(left) == 0 {
		return nil
	}
	for dir := range bindings.probes {
		folder, held := left.holding(dir + "/")
		rel, owned := builderRelPath(w.req.RepoPrefix, dir)
		if !held || !owned || dir == folder {
			continue
		}
		module, _, err := manifests.owner(w.ctx, rel)
		if err != nil {
			return err
		}
		if nested := builderGraphPath(w.req.RepoPrefix, module); module != "" && strings.HasPrefix(nested, folder+"/") {
			if left[folder] == nil {
				left[folder] = make(map[string]struct{})
			}
			left[folder][nested] = struct{}{}
		}
	}
	return nil
}

// goModuleFolder returns the folder (graph path) of the module that dir belongs
// to. ok is false when that module is the importing file's own, or not in a
// folder of its own.
func (w *closureWalk) goModuleFolder(manifests *goManifests, dir, importer string) (folder string, ok bool, err error) {
	rel, owned := builderRelPath(w.req.RepoPrefix, dir)
	if !owned {
		return "", false, nil
	}
	module, _, err := manifests.owner(w.ctx, rel)
	if err != nil || module == "" {
		return "", false, err
	}
	folder = builderGraphPath(w.req.RepoPrefix, module)
	return folder, !strings.HasPrefix(importer, folder+"/"), nil
}

// collectReachingLeft adds the Go files that the layer below links into a left
// folder without an import of it: they use the package's types through another
// one, whose own import moved.
func (w *closureWalk) collectReachingLeft(
	bindings *goBindings, rebound goReboundFiles, gained map[string]map[string]struct{}, dependents map[string]struct{},
) error {
	var files []string
	for file := range bindings.files {
		if _, left := rebound.left.holding(file); left {
			files = append(files, file)
		}
	}
	sort.Strings(files)
	reaching := make(map[string]map[string]struct{}) // the left folders per file
	for batch := range slices.Chunk(files, closureReadChunk) {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		var ids []string
		for _, nodes := range w.req.Base.GetFileNodesByPaths(batch) {
			for _, node := range nodes {
				if node != nil {
					ids = append(ids, node.ID)
				}
			}
		}
		for chunk := range slices.Chunk(ids, goBindingReadBatch) {
			if err := w.ctx.Err(); err != nil {
				return err
			}
			for id, edges := range w.req.Base.GetInEdgesByNodeIDs(chunk) {
				target, _, _ := strings.Cut(id, "::")
				folder, left := rebound.left.holding(target)
				if !left {
					continue
				}
				for _, edge := range edges {
					if edge == nil || strings.HasPrefix(edge.FilePath, folder+"/") || !strings.HasSuffix(edge.FilePath, ".go") {
						continue
					}
					_, here := bindings.files[edge.FilePath]
					if _, known := rebound.folders[edge.FilePath]; !here || known {
						continue
					}
					if reaching[edge.FilePath] == nil {
						reaching[edge.FilePath] = make(map[string]struct{})
					}
					reaching[edge.FilePath][folder] = struct{}{}
				}
			}
		}
	}
	callers := slices.Sorted(maps.Keys(reaching))
	for batch := range slices.Chunk(callers, goBindingReadBatch) {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		stored := w.req.Base.GetOutEdgesByNodeIDs(batch)
		for _, file := range batch {
			for folder := range reaching[file] {
				if rebound.left.imported(folder, stored[file]) {
					continue // its own import still provides the package
				}
				if rebound.folders[file] == nil {
					rebound.folders[file] = make(map[string]struct{})
				}
				maps.Copy(rebound.folders[file], gained[folder])
				if _, seed := w.seeds[file]; !seed {
					dependents[file] = struct{}{}
				}
			}
		}
	}
	return nil
}

// placeRebound offers what the files collectRebound found bind to in the
// folders their imports now mean. The layer below links none of them there, so
// nothing else in the walk leads to those folders. Files the cap left out are
// skipped.
func (w *closureWalk) placeRebound(rebound map[string]map[string]struct{}, out map[string]struct{}) error {
	semantic := newBuilderSemanticTarget(nil)
	refs := closureRefs{
		names:         make(map[string]closureNameUse),
		imports:       make(map[string]map[string]struct{}),
		defines:       make(map[string]struct{}),
		semantic:      &semantic,
		markdownLinks: make(map[string]struct{}),
	}
	dirsByCaller := make(map[string]map[string]struct{}, len(rebound))
	files := make([]string, 0, len(rebound))
	for file := range rebound {
		files = append(files, file)
	}
	sort.Strings(files)
	for _, file := range files {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		rel, owned := builderRelPath(w.req.RepoPrefix, file)
		_, admitted := w.chosen[file]
		_, seed := w.seeds[file]
		if !owned || !admitted && !seed || len(rebound[file]) == 0 {
			continue
		}
		w.extractInto(rel, &refs)
		dirsByCaller[rel] = rebound[file]
		for dir := range rebound[file] {
			for _, representative := range w.goImportRepresentatives(w.dirIndex[dir]) {
				out[representative] = struct{}{}
			}
		}
	}
	w.goImportDefiners(dirsByCaller, refs.goNames, out)
	return w.err
}
