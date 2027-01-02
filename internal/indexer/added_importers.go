package indexer

import (
	"cmp"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// Files that are added, and the imports that led nowhere before.
//
// When a file is deleted, its importers are read again (deletion_importers.go). Their imports
// then end at `external::<specifier>`, and in some languages their calls end outside the
// repository too. When the file comes back, or somebody writes the import first and the file
// later, a whole index links all of it. A save has to read these importers again for that:
// nothing in the added file leads to them.

// maxGuessedImporters is how many files are read again for one added file because their
// imports end with the same names. Names like "errors" or "types" can be in hundreds of files,
// and none of them has to mean the added one. The imports beyond that stay as they are.
const maxGuessedImporters = 5

// addedFileNames are the names under which an import can mean one of the added files.
type addedFileNames struct {
	files map[string]struct{} // their graph paths
	names map[string]string   // names of paths (see add) and an added file with each
}

// Keep the old package nodes until all manifest writes in the pass land.
// A previously absent package is evidence too.
func (idx *Indexer) cargoPackagesBefore(changed, deleted []string) map[string]*graph.Node {
	var before map[string]*graph.Node
	for _, files := range [][]string{changed, deleted} {
		for _, file := range files {
			if filepath.Base(file) != "Cargo.toml" {
				continue
			}
			if before == nil {
				before = make(map[string]*graph.Node)
			}
			id := idx.prefixPath(idx.relKey(file)) + "::[package]"
			before[id] = idx.graph.GetNode(id)
		}
	}
	return before
}

func (idx *Indexer) cargoExampleImporters(before map[string]*graph.Node) []string {
	importers := make(map[string]struct{})
	for file := range resolver.RustExampleDependents(idx.graph, idx.repoPrefix, before) {
		rel, own := strings.CutPrefix(file, idx.prefixPath(""))
		if !own {
			continue
		}
		abs := filepath.Join(idx.rootPath, filepath.FromSlash(rel))
		if idx.importerOnDisk(abs) {
			importers[abs] = struct{}{}
		}
	}
	if len(importers) == 0 {
		return nil
	}
	return idx.forceImporterReads(importers)
}

// pathIncluders returns the files with an include or require of a path that can lead elsewhere now
// that the batch has added and deleted files. An added file can be nearer than the one that an
// include has led to, or make it ambiguous. A deleted one can leave a single file to choose. The
// graph has the spelling of an include only while it is external. A linked one is read again if its
// file has the name of an added file.
func (idx *Indexer) pathIncluders(added, deleted []string) map[string]struct{} {
	names, rivals := map[string]struct{}{}, map[string]struct{}{}
	for i, file := range slices.Concat(added, deleted) {
		included, others := resolver.IncludeNames(file)
		for _, name := range included {
			names[name] = struct{}{}
		}
		// An include that a deleted file did not have goes on leading to the same one.
		if i < len(added) {
			for _, name := range others {
				rivals[name] = struct{}{}
			}
		}
	}
	if len(names) == 0 {
		return nil
	}
	named := map[string][]string{} // the files of the repository by their base name
	for _, file := range graph.ReadRepoFilePaths(idx.graph, idx.repoPrefix, "", []string{"c", "cpp", "objc", "php"}, nil) {
		named[path.Base(file)] = append(named[path.Base(file)], file)
	}
	var targets []string
	for name := range rivals {
		for _, file := range named[name] {
			if !slices.Contains(added, file) {
				targets = append(targets, file)
			}
		}
	}
	for _, target := range graph.ExternalImportTargets(idx.graph) {
		if _, ok := names[path.Base(externalSpecifier(target))]; ok {
			targets = append(targets, target)
		}
	}
	out := map[string]struct{}{}
	for target, edges := range idx.graph.GetInEdgesByNodeIDs(targets) {
		specifier, external := "", strings.HasPrefix(target, "external::")
		var files []string
		if external {
			specifier = externalSpecifier(target)
			for _, base := range []string{"", ".h", ".hpp", ".hh", ".hxx", ".php"} {
				files = append(files, named[path.Base(specifier)+base]...)
			}
		}
		for _, e := range edges {
			if e == nil || e.Kind != graph.EdgeImports || !strings.HasPrefix(e.FilePath, idx.prefixPath("")) {
				continue
			}
			if external && idx.resolver.IncludedNow(files, idx.repoPrefix, e.FilePath, specifier, e.Meta["include_kind"] != "system") == "" ||
				!external && idx.resolver.IncludeLanguageOf(e.FilePath) != idx.resolver.IncludeLanguageOf(target) {
				continue
			}
			out[e.FilePath] = struct{}{}
		}
	}
	return out
}

// rubyRelativeAddedFiles indexes the exact target spellings emitted by Ruby's
// require_relative extractor, not names that a generic import might mean.
type rubyRelativeAddedFilesIndex struct {
	paths map[string]struct{}
	bases map[string]struct{}
}

func rubyRelativeAddedFiles(added []string) rubyRelativeAddedFilesIndex {
	var result rubyRelativeAddedFilesIndex
	for _, file := range added {
		switch path.Ext(file) {
		case ".rb", ".so", ".o", ".dll", ".bundle":
			if result.paths == nil {
				result.paths, result.bases = map[string]struct{}{}, map[string]struct{}{}
			}
			result.paths[file] = struct{}{}
			result.bases[path.Base(file)] = struct{}{}
		}
	}
	return result
}

func (n rubyRelativeAddedFilesIndex) canMean(target string) bool {
	if len(n.bases) == 0 {
		return false
	}
	_, ok := n.bases[path.Base(strings.TrimPrefix(target, "external::"))]
	return ok
}

// matchesRequire reports whether an ordinary Ruby require's load-path
// spelling can name one of the added files: any suffix at a directory
// boundary of a Ruby file's graph path matches, as Ruby resolves a require
// against each load-path root.
func (n rubyRelativeAddedFilesIndex) matchesRequire(requirePath string) bool {
	if len(n.paths) == 0 || requirePath == "" || strings.HasPrefix(requirePath, "/") ||
		strings.Contains(requirePath, "\\") {
		return false
	}
	for _, part := range strings.Split(requirePath, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	for file := range n.paths {
		if file == requirePath || strings.HasSuffix(file, "/"+requirePath) {
			return true
		}
	}
	return false
}

func (n rubyRelativeAddedFilesIndex) matches(repoPrefix, importer, link string) bool {
	rel, own := builderRelPath(repoPrefix, importer)
	if !own || strings.HasPrefix(link, "/") {
		return false
	}
	joined := closureJoinRelative(path.Dir(rel), link)
	if joined == "" {
		return false
	}
	_, ok := n.paths[builderGraphPath(repoPrefix, joined)]
	return ok
}

// importersOfAddedFiles returns the absolute paths of the files with an import that led nowhere
// and that means a file which the batch has added by now, and has them read again whatever their
// fingerprints say. So are those of pathIncluders. The files that the batch has read already are
// left out: their imports are looked up after it anyway.
func (idx *Indexer) importersOfAddedFiles(read []string) []string {
	added, deleted := idx.addedFiles, idx.deletedFiles
	idx.addedFiles, idx.deletedFiles = nil, nil
	importers := map[string]struct{}{}
	take := func(abs string) {
		if !slices.Contains(read, abs) && idx.importerOnDisk(abs) {
			importers[abs] = struct{}{}
		}
	}
	for file := range idx.pathIncluders(added, deleted) {
		take(filepath.Clean(filepath.Join(idx.rootPath, filepath.FromSlash(strings.TrimPrefix(file, idx.prefixPath(""))))))
	}
	names := addedFileNames{map[string]struct{}{}, map[string]string{}}
	rustModules := make(map[string]struct{})
	for _, file := range added {
		if strings.HasSuffix(file, ".rs") {
			// Revisit explicit module imports only, never a guess by file name.
			names.files[file] = struct{}{}
			module := strings.TrimPrefix(file, rustCrateRoot(file)+"/")
			rustModules[strings.TrimSuffix(strings.TrimSuffix(module, ".rs"), "/mod")] = struct{}{}
			continue
		}
		names.add(file, strings.TrimPrefix(file, idx.prefixPath("")))
	}
	if len(names.files) == 0 {
		if len(importers) == 0 {
			return nil
		}
		idx.markAddedImporters(importers, nil)
		return idx.forceImporterReads(importers)
	}
	root := idx.addedGoRootPackage(added)
	exact := rubyRelativeAddedFiles(added)
	var targets []string
	for _, target := range graph.ExternalImportTargets(idx.graph) {
		specifier := externalSpecifier(target)
		if exact.canMean(target) || len(names.names) != 0 && names.canMean(specifier) || len(rustModules) != 0 && rustSpecifierMeansModule(rustModules, specifier) || root.canMean(specifier) {
			targets = append(targets, target)
		}
	}
	imports := idx.pythonImports(names) // the files with an import, by what it names
	for target, edges := range idx.graph.GetInEdgesByNodeIDs(targets) {
		for _, e := range edges {
			if e == nil || (e.Kind != graph.EdgeImports && e.Kind != graph.EdgeReExports) {
				continue
			}
			if link, _ := e.Meta[graph.RelativeFileLinkMeta].(string); link != "" {
				// An exact file link is neither a dotted module nor a guess by basename.
				if exact.matches(idx.repoPrefix, e.FilePath, link) {
					rel, _ := builderRelPath(idx.repoPrefix, e.FilePath)
					abs := filepath.Join(idx.rootPath, filepath.FromSlash(rel))
					take(abs)
				}
				continue
			}
			if requirePath, _ := e.Meta[graph.RubyRequirePathMeta].(string); requirePath != "" {
				// A literal Ruby require naming one of the added files is exact
				// evidence too, and must not be capped as a basename guess.
				if exact.matchesRequire(requirePath) {
					rel, _ := builderRelPath(idx.repoPrefix, e.FilePath)
					abs := filepath.Join(idx.rootPath, filepath.FromSlash(rel))
					take(abs)
				}
				continue
			}
			imports[externalSpecifier(target)] = append(imports[externalSpecifier(target)], e.FilePath)
		}
	}
	if len(exact.paths) > 0 {
		// An ordinary Ruby require can already point at a project file that
		// is not one of the added files (for example, a fixture the fallback
		// resolver picked after the required file disappeared). Scan the
		// repository's import edges by their literal load-path specifier,
		// not only incoming edges of external targets, so such callers are
		// read again when the required file returns.
		for _, row := range graph.ReadRepoEdgesByKinds(idx.graph, []string{idx.repoPrefix}, []graph.EdgeKind{graph.EdgeImports}) {
			e := row.Edge
			if e == nil {
				continue
			}
			requirePath, _ := e.Meta[graph.RubyRequirePathMeta].(string)
			if requirePath == "" || !exact.matchesRequire(requirePath) {
				continue
			}
			rel, own := builderRelPath(idx.repoPrefix, e.FilePath)
			if !own {
				continue
			}
			abs := filepath.Join(idx.rootPath, filepath.FromSlash(rel))
			take(abs)
		}
	}
	found := map[string]map[string]struct{}{} // by the name that importMeans returns
	for specifier, files := range imports {
		meansRoot := root.canMean(specifier) && idx.showsGoRootPath(specifier)
		for _, file := range files {
			rel, own := strings.CutPrefix(file, idx.prefixPath(""))
			abs := filepath.Clean(filepath.Join(idx.rootPath, filepath.FromSlash(rel)))
			if !own {
				continue
			}
			name, ok := "", meansRoot && strings.HasSuffix(file, ".go")
			if !ok {
				name, ok = idx.importMeans(names, file, specifier)
			}
			if ok {
				if found[name] == nil {
					found[name] = map[string]struct{}{}
				}
				found[name][abs] = struct{}{}
			}
		}
	}
	guessed := map[string]int{}
	for _, name := range slices.SortedFunc(maps.Keys(found), func(a, b string) int {
		return cmp.Or(len(found[a])-len(found[b]), strings.Compare(a, b))
	}) {
		if file := names.names[name]; file != "" {
			if guessed[file] += len(found[name]); guessed[file] > maxGuessedImporters {
				continue
			}
		}
		for abs := range found[name] {
			take(abs)
		}
	}
	idx.markAddedImporters(importers, names.files)
	return idx.forceImporterReads(importers)
}

func (idx *Indexer) forceImporterReads(importers map[string]struct{}) []string {
	forced := maps.Clone(importers)
	maps.Copy(forced, idx.forcedReparse)
	idx.forcedReparse = forced
	// Their content is as it was, so after a stop they would count as read.
	required := maps.Clone(importers)
	maps.Copy(required, idx.passMustRead)
	idx.passMustRead = required
	return slices.Sorted(maps.Keys(importers))
}

// Filter before reading importer edges. Only an added module or an
// item below it can match; crate/net must not select crate/network.
func rustSpecifierMeansModule(modules map[string]struct{}, specifier string) bool {
	name, ok := strings.CutPrefix(specifier, "crate/")
	if !ok {
		return false
	}
	for {
		if _, added := modules[name]; added {
			return true
		}
		i := strings.LastIndexByte(name, '/')
		if i < 0 {
			return false
		}
		name = name[:i]
	}
}

// markAddedImporters notes the importers of the added files that the batch reads for no other
// reason. Rust has rules of its own for calls whose target was away.
func (idx *Indexer) markAddedImporters(importers, added map[string]struct{}) {
	for abs := range importers {
		if _, other := idx.forcedReparse[abs]; other || strings.HasSuffix(abs, ".rs") {
			continue
		}
		if idx.addedImporters == nil {
			idx.addedImporters, idx.addedNodes = map[string]struct{}{}, map[string][]*graph.Node{}
		}
		idx.addedImporters[abs] = struct{}{}
	}
	if len(idx.addedImporters) > 0 {
		maps.Copy(idx.addedNodes, idx.graph.GetFileNodesByPaths(slices.Collect(maps.Keys(added))))
	}
}

func (idx *Indexer) isAddedImporter(filePath string) bool {
	_, ok := idx.addedImporters[filepath.Clean(filePath)]
	return ok
}

// poisonAddedImporterReuse makes the resolver decide the references of an importer that the
// added files can move, besides the names that they declare (addedDeclarations.dropReuse): those
// on a type of theirs, and those that only a rule for names has linked, because it did not know
// the type or had other declarations to choose from. A JavaScript or TypeScript import binds its
// names again anyway.
func (idx *Indexer) poisonAddedImporterReuse(filePath string, reuse map[reuseKey]*reuseVal, added *addedDeclarations) {
	if !idx.isAddedImporter(filePath) {
		return
	}
	for key, val := range reuse {
		if val == nil {
			continue
		}
		_, ofAdded := added.owners[goReceiverBaseName(key.recv)]
		if ofAdded || key.jsScope != jsScopeNone || val.origin == graph.OriginLSPDispatch ||
			graph.OriginRank(val.origin) < graph.OriginRank(graph.OriginASTResolved) {
			poisonReuse(reuse, key)
		}
	}
}

// pythonImports returns the files with an import that leads to a module outside the repository and
// that can mean an added Python file, by what the import names. Its target has the first name only
// (`module::pypi:shop` for `import shop.area`), the node of the statement has all of them.
func (idx *Indexer) pythonImports(names addedFileNames) map[string][]string {
	means := map[string][]string{} // what the imports of a module can name
	for file := range names.files {
		stem, ok := strings.CutSuffix(strings.TrimPrefix(file, idx.prefixPath("")), ".py")
		if !ok {
			continue
		}
		parts := strings.Split(stem, "/")
		for i, first := range parts {
			for end := i + 1; end <= len(parts); end++ {
				for _, module := range []string{"module::pypi:" + first, "module::python:stdlib::" + first} {
					means[module] = append(means[module], strings.Join(parts[i:end], "."))
				}
			}
		}
	}
	var statements []string
	for module, edges := range idx.graph.GetInEdgesByNodeIDs(slices.Collect(maps.Keys(means))) {
		for _, e := range edges {
			if e == nil || e.Kind != graph.EdgeImports {
				continue
			}
			for _, specifier := range means[module] {
				statements = append(statements, e.FilePath+"::import::"+specifier)
			}
		}
	}
	imports := map[string][]string{}
	for id := range idx.graph.GetNodesByIDs(statements) {
		file, specifier, _ := strings.Cut(id, "::import::")
		imports[specifier] = append(imports[specifier], file)
	}
	return imports
}

// importMeans reports whether an import in the file importer can mean an added file. For
// JavaScript and TypeScript the resolver's rules say that. For other languages the last two
// names have to be the same, or the only one if the standard library has no such module, and
// these names are returned too. That is a guess: a file read again without need gets the links
// that a save of it gives.
func (idx *Indexer) importMeans(names addedFileNames, importer, specifier string) (string, bool) {
	if closureJSTSPath(importer) {
		means := resolver.MatchesJSTSFileSet(names.files, idx.resolvePathAliasImport, idx.resolveNpmAliasImport, importer, specifier)
		if means && idx.declaresExternalNpmDep(importer, specifier) {
			// The package comes from node_modules, unless an alias leads into the repository.
			means = resolver.ProbeJSTSFileInSet(names.files, idx.resolvePathAliasImport(importer, specifier)) != ""
		}
		return "", means
	}
	ext := path.Ext(importer)
	if ext == ".rs" {
		// The method can predate the save that restores its receiver's field.
		// Match the longest module prefix of crate::module::item, in this crate.
		module, ok := strings.CutPrefix(specifier, "crate/")
		if !ok {
			return "", false
		}
		root := rustCrateRoot(importer)
		for ; module != "." && module != "/" && module != ""; module = path.Dir(module) {
			stem := path.Join(root, module)
			_, file := names.files[stem+".rs"]
			_, dir := names.files[stem+"/mod.rs"]
			if file || dir {
				return "", file != dir
			}
		}
		return "", false
	}
	if idx.resolver.IsPathInclude(importer, specifier) {
		return "", false // pathIncluders has it
	}
	if ext == ".py" && strings.Contains(specifier, "/") {
		// A relative import: the resolver has made it the path of the module in the repository.
		_, module := names.files[idx.prefixPath(specifier)+".py"]
		_, folder := names.files[idx.prefixPath(specifier)+"/__init__.py"]
		return "", module || folder
	}
	specifier = strings.ReplaceAll(specifier, `\`, "/")
	if !strings.Contains(specifier, "/") {
		specifier = strings.ReplaceAll(specifier, ".", "/")
	}
	folder, last := lastTwoNames(specifier)
	if folder == "" {
		if resolver.IsStdlibImport(importer, last) {
			return "", false
		}
		folder = "*"
	}
	name := ext + ":" + folder + "/" + last
	if names.names[name] == "" {
		name = ext + ":/" + last
	}
	return name, names.names[name] != ""
}

// goRootPackage is the name in the package clause of a package at the root of the repository.
// No file or folder there has that name.
type goRootPackage string

// addedGoRootPackage returns the package at the root of a repository without a go.mod if the
// batch has added a file of it. A repository with a go.mod links its root by the module path.
func (idx *Indexer) addedGoRootPackage(added []string) goRootPackage {
	for _, file := range added {
		rel := strings.TrimPrefix(file, idx.prefixPath(""))
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") || strings.Contains(rel, "/") {
			continue
		}
		if len(idx.ownGoModules()) > 0 {
			return ""
		}
		if node := idx.graph.GetNode(file); node != nil {
			if name, _ := node.Meta[graph.MetaGoPackage].(string); name != "" && name != "main" {
				return goRootPackage(name)
			}
		}
	}
	return ""
}

func (p goRootPackage) canMean(specifier string) bool {
	return p != "" && strings.HasSuffix(specifier, "/"+string(p))
}

// showsGoRootPath reports whether the repository imports a folder of its own below the import
// path, which is what the resolver asks for before it links the path to the root. Every import
// that means the root is read again then, as when a file of it is deleted: this is no guess.
func (idx *Indexer) showsGoRootPath(importPath string) bool {
	folders := map[string]struct{}{}
	for _, n := range graph.ReadRepoNodesByKindsWithMetaKey(idx.graph, idx.repoPrefix, "", []graph.NodeKind{graph.KindImport}, "path") {
		imported, _ := n.Meta["path"].(string)
		if folder, below := strings.CutPrefix(imported, importPath+"/"); below && n.Language == "go" {
			folders[idx.prefixPath(folder)] = struct{}{}
		}
	}
	if len(folders) == 0 {
		return false
	}
	return slices.ContainsFunc(graph.ReadRepoFilePaths(idx.graph, idx.repoPrefix, "", []string{"go"}, nil), func(file string) bool {
		_, ok := folders[path.Dir(file)]
		return ok
	})
}

// add takes the file with the given graph path, which is rel in its repository. The names are
// the last ones of its path and, if an import can mean that, of its folder. For languages other
// than JavaScript and TypeScript also the last two behind the extension, where "*" is any name.
func (n addedFileNames) add(file, rel string) {
	n.files[file] = struct{}{}
	dir, base, ext := path.Dir(rel), path.Base(rel), path.Ext(rel)
	stem, _, _ := strings.Cut(base, ".")
	means := []string{rel, strings.TrimSuffix(rel, ext), dir + "/" + stem}
	if !closureJSTSPath(file) || stem == "index" {
		means = append(means, dir)
	}
	for _, name := range means {
		folder, last := lastTwoNames(name)
		for _, key := range []string{last, ext + ":" + folder + "/" + last, ext + ":*/" + last} {
			if n.names[key] == "" {
				n.names[key] = file
			}
		}
	}
}

// canMean is the first look at a specifier, without the file that has the import. The imports
// through an alias of tsconfig.json aren't needed here: their links come back without this.
func (n addedFileNames) canMean(specifier string) bool {
	_, last := lastTwoNames(strings.TrimSuffix(strings.ReplaceAll(specifier, `\`, "/"), "/"))
	dot := strings.LastIndexByte(last, '.')
	return slices.ContainsFunc([]string{last, last[dot+1:], last[:max(dot, 0)]}, func(name string) bool {
		return name != "" && n.names[name] != ""
	})
}

// lastTwoNames returns the last two names of a path in lower case. folder is empty if there is
// only one.
func lastTwoNames(name string) (folder, last string) {
	dir, last := path.Split(strings.ToLower(name))
	return strings.TrimPrefix(path.Base(dir), "."), last
}

// externalSpecifier is what the import statement of an `external::` target names.
func externalSpecifier(target string) string {
	specifier, _, _ := strings.Cut(strings.TrimPrefix(target, "external::"), "::")
	return specifier
}
