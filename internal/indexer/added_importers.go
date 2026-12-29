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

// importersOfAddedFiles returns the absolute paths of the files with an import that led nowhere
// and that means a file which the batch has added by now, and has them read again whatever their
// fingerprints say. The files that the batch has read already are left out: their imports are
// looked up after it anyway.
func (idx *Indexer) importersOfAddedFiles(read []string) []string {
	added := idx.addedFiles
	idx.addedFiles = nil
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
		return nil
	}
	root := idx.addedGoRootPackage(added)
	var targets []string
	for _, target := range graph.ExternalImportTargets(idx.graph) {
		specifier := externalSpecifier(target)
		if len(names.names) != 0 && names.canMean(specifier) || len(rustModules) != 0 && rustSpecifierMeansModule(rustModules, specifier) || root.canMean(specifier) {
			targets = append(targets, target)
		}
	}
	imports := idx.pythonImports(names) // the files with an import, by what it names
	for target, edges := range idx.graph.GetInEdgesByNodeIDs(targets) {
		for _, e := range edges {
			if e != nil && (e.Kind == graph.EdgeImports || e.Kind == graph.EdgeReExports) {
				imports[externalSpecifier(target)] = append(imports[externalSpecifier(target)], e.FilePath)
			}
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
	importers, guessed := map[string]struct{}{}, map[string]int{}
	for _, name := range slices.SortedFunc(maps.Keys(found), func(a, b string) int {
		return cmp.Or(len(found[a])-len(found[b]), strings.Compare(a, b))
	}) {
		if file := names.names[name]; file != "" {
			if guessed[file] += len(found[name]); guessed[file] > maxGuessedImporters {
				continue
			}
		}
		for abs := range found[name] {
			if !slices.Contains(read, abs) && idx.importerOnDisk(abs) {
				importers[abs] = struct{}{}
			}
		}
	}
	for _, abs := range idx.pythonExternCallersOfAdded(names) {
		if !slices.Contains(read, abs) && idx.importerOnDisk(abs) {
			importers[abs] = struct{}{}
		}
	}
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

// pythonExternCallersOfAdded finds surviving Python files in this repository
// that hold open extern:: or submodule py_attr_path edges into a newly added
// (or restored) Python module. When a submodule file is deleted while its
// parent package remains in the repository (for example
// `django/contrib/admin/checks.py`), its callers' imports stay inside the
// repository (`django/contrib/admin/__init__.py`) and their calls stay on
// `unresolved::extern::` stubs rather than `external::` / `module::pypi:`
// targets, so ExternalImportTargets and pythonImports do not see them.
func (idx *Indexer) pythonExternCallersOfAdded(names addedFileNames) []string {
	type externExpect struct {
		file       string
		tail       string // empty for exact (import-root) readings; non-empty for shorter-tail guesses
		wantAttr   string
		importOnly bool
	}
	expect := map[string][]externExpect{}
	addExpect := func(target string, ex externExpect) {
		for _, cur := range expect[target] {
			if cur == ex {
				return
			}
		}
		expect[target] = append(expect[target], ex)
	}
	prefix := idx.prefixPath("")
	pkgInitCache := map[string]bool{}
	hasPkgInit := func(dir string) bool {
		if dir == "" {
			return false
		}
		if v, ok := pkgInitCache[dir]; ok {
			return v
		}
		v := idx.graph.GetNode(idx.prefixPath(dir+"/__init__.py")) != nil ||
			idx.graph.GetNode(idx.prefixPath(dir+"/__init__.pyi")) != nil
		pkgInitCache[dir] = v
		return v
	}
	for file := range names.files {
		rel, own := strings.CutPrefix(file, prefix)
		if !own || !pythonSourcePath(rel) {
			continue
		}
		rawStem := strings.TrimSuffix(strings.TrimSuffix(rel, ".pyi"), ".py")
		if rawStem == "__init__" || rawStem == "" {
			continue
		}
		stem, isInitFile := strings.CutSuffix(rawStem, "/__init__")
		parts := strings.Split(stem, "/")
		if len(parts) == 0 {
			continue
		}
		symSet := map[string]struct{}{}
		filePrefix := file + "::"
		for _, n := range idx.graph.GetFileNodes(file) {
			if n == nil {
				continue
			}
			if n.Kind == graph.KindFile && n.Meta != nil {
				if reexports, _ := n.Meta[graph.PyReexportsMeta].(map[string]any); len(reexports) > 0 {
					for name := range reexports {
						if name != "" && name != graph.PyReexportStar {
							symSet[name] = struct{}{}
						}
					}
				}
				continue
			}
			switch n.Kind {
			case graph.KindFunction, graph.KindType, graph.KindVariable, graph.KindConstant:
				// Only module-level symbols (no enclosing class) can follow `mod.`.
				if n.Name != "" && !strings.Contains(strings.TrimPrefix(n.ID, filePrefix), ".") {
					symSet[n.Name] = struct{}{}
				}
			}
		}
		last := parts[len(parts)-1]
		for i := range parts {
			mod := strings.Join(parts[i:], ".")
			// Treat the repository root, a non-package `src/`, and any regular package
			// directory whose parent is not a package (Python's import root, e.g. `lib/pkg`)
			// as exact readings; shorter tails remain bounded guesses.
			exact := i == 0 || (i == 1 && parts[0] == "src" && !hasPkgInit("src"))
			if !exact && (i < len(parts)-1 || isInitFile) {
				curDir := strings.Join(parts[:i+1], "/")
				parentDir := strings.Join(parts[:i], "/")
				exact = hasPkgInit(curDir) && !hasPkgInit(parentDir)
			}
			tail := ""
			if !exact {
				if resolver.IsStdlibImport(file, parts[i]) {
					continue
				}
				tail = mod
			}
			addExpect("unresolved::extern::"+mod+"::"+last, externExpect{file: file, tail: tail, importOnly: true})
			for sym := range symSet {
				addExpect("unresolved::extern::"+mod+"::"+sym, externExpect{file: file, tail: tail})
				addExpect("unresolved::extern::"+mod+"."+sym+"::"+sym, externExpect{file: file, tail: tail})
			}
			for j := i + 1; j < len(parts); j++ {
				parentMod := strings.Join(parts[i:j], ".")
				attrPath := strings.Join(parts[j:], ".")
				singleSegment := j == i+1
				addExpect("external-call::dep::"+parentMod, externExpect{file: file, tail: tail, wantAttr: attrPath})
				if singleSegment {
					addExpect("external-call::stdlib::"+parentMod, externExpect{file: file, tail: tail, wantAttr: attrPath})
				}
				for sym := range symSet {
					addExpect("unresolved::extern::"+parentMod+"::"+sym, externExpect{file: file, tail: tail, wantAttr: attrPath})
					addExpect("dep::"+parentMod+"::"+sym, externExpect{file: file, tail: tail, wantAttr: attrPath})
					if singleSegment {
						addExpect(graph.StubID(idx.repoPrefix, graph.StubKindStdlib, parentMod, sym), externExpect{file: file, tail: tail, wantAttr: attrPath})
						if idx.repoPrefix != "" {
							addExpect("stdlib::"+parentMod+"::"+sym, externExpect{file: file, tail: tail, wantAttr: attrPath})
						}
					}
				}
			}
		}
	}
	if len(expect) == 0 {
		return nil
	}
	type guessKey struct {
		file string
		tail string
	}
	exactCallers := map[string]struct{}{}
	guessedFound := map[guessKey]map[string]struct{}{}
	for target, edges := range idx.graph.GetInEdgesByNodeIDs(slices.Collect(maps.Keys(expect))) {
		allowed := expect[target]
		for _, e := range edges {
			if e == nil || !pythonSourcePath(e.FilePath) {
				continue
			}
			relCaller, own := strings.CutPrefix(e.FilePath, prefix)
			if !own {
				continue
			}
			abs := filepath.Clean(filepath.Join(idx.rootPath, filepath.FromSlash(relCaller)))
			for _, ex := range allowed {
				if ex.importOnly {
					if e.Kind != graph.EdgeImports {
						continue
					}
				} else {
					switch e.Kind {
					case graph.EdgeCalls, graph.EdgeImports, graph.EdgeInstantiates, graph.EdgeReferences, graph.EdgeExtends:
					default:
						continue
					}
					if stringMeta(e.Meta, "py_attr_path") != ex.wantAttr {
						continue
					}
				}
				if ex.tail == "" {
					exactCallers[abs] = struct{}{}
					continue
				}
				k := guessKey{file: ex.file, tail: ex.tail}
				if guessedFound[k] == nil {
					guessedFound[k] = map[string]struct{}{}
				}
				guessedFound[k][abs] = struct{}{}
			}
		}
	}
	selected := maps.Clone(exactCallers)
	guessedCount := map[string]int{}
	for _, k := range slices.SortedFunc(maps.Keys(guessedFound), func(a, b guessKey) int {
		return cmp.Or(len(guessedFound[a])-len(guessedFound[b]), strings.Compare(a.file, b.file), strings.Compare(a.tail, b.tail))
	}) {
		var fresh []string
		for abs := range guessedFound[k] {
			if _, ok := selected[abs]; !ok {
				fresh = append(fresh, abs)
			}
		}
		if len(fresh) == 0 {
			continue
		}
		if guessedCount[k.file]+len(fresh) > maxGuessedImporters {
			continue
		}
		guessedCount[k.file] += len(fresh)
		for _, abs := range fresh {
			selected[abs] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(selected))
}
