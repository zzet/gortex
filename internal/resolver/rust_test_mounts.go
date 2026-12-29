package resolver

import (
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A source module can be compiled with several different crate roots. Never
// key its parent, imports or library by the physical path alone.
type rustMountSite struct {
	file, scope string
}

type rustTestModule struct {
	rustMountSite
	parent   *rustTestModule
	children map[string]*rustTestModule
	root     *rustTestModule
	library  *rustTestModule
	libName  string
	// libraryContext: this tree is a library linked by an integration
	// test (built without cfg(test)); read via m.root.
	libraryContext bool
	lazyDir        string // library subtrees are opened only along a lookup path
	dir            string // original module directory, retained after expansion
}

type rustMountIndex struct {
	g       graph.Store
	probed  map[string]bool
	nodes   map[string][]*graph.Node
	targets map[string]*graph.Node // of the calls to reconcile
	imports map[string][]*graph.Edge
	files   map[string]string // indexed Rust file -> repository
	decls   map[rustMountSite]map[string]*graph.Node
	// Ambiguous names are present but undecidable: lookup answers
	// "unknown", never "absent".
	ambiguous    map[rustMountSite]map[string]bool
	modules      map[rustMountSite][]*rustTestModule
	sources      map[rustMountSite]*rustMountSource
	libraries    []*rustTestModule
	libsByDir    map[string][]*rustTestModule // library roots keyed by their file's directory
	libsIndexed  int                          // len(libraries) reflected in libsByDir
	libMiss      map[string]bool              // library tree provably has no module for a site
	rootFiles    map[string]bool              // Cargo test roots of processed packages
	packageDirs  map[string]bool              // package dirs whose root set was fully computed
	packageRoots map[string]int               // processed package dir -> live root count
	methodCache  map[string]rustMethodResult  // owner ID + step -> impl method verdict
	traitImpls   map[string]map[string]bool   // root + trait ID -> implementing owner IDs
	pathSources  map[string]bool              // files containing #[path] and their ancestor directories
	// Paths looked for behind globs, of the search under way.
	globAnswers map[rustGlobPath]rustGlobAnswer
	globTargets map[rustGlob]rustGlobAnswer // final
	globFound   map[rustGlob]rustGlobAnswer // of the rounds under way
	globRound   *rustGlobRound
}

// cfgExcluded reports whether a module decl is compiled out in this
// tree's context. Only the decidable test/not(test) pair is modelled;
// every other cfg stays "unknown" via rust_mount_blocked.
func rustDeclCfgExcluded(n *graph.Node, root *rustTestModule) bool {
	if n == nil || root == nil {
		return false
	}
	if root.libraryContext {
		return n.Meta["rust_cfg_test"] == true
	}
	return n.Meta["rust_cfg_not_test"] == true
}

func (idx *rustMountIndex) markAmbiguous(site rustMountSite, name string) {
	if idx.ambiguous == nil {
		idx.ambiguous = make(map[rustMountSite]map[string]bool)
	}
	if idx.ambiguous[site] == nil {
		idx.ambiguous[site] = make(map[string]bool)
	}
	idx.ambiguous[site][name] = true
}

func (idx *rustMountIndex) isAmbiguous(site rustMountSite, name string) bool {
	return idx.ambiguous[site][name]
}

func rustNodeSite(n *graph.Node) rustMountSite {
	scope, _ := n.Meta["scope_mod"].(string)
	return rustMountSite{n.FilePath, scope}
}

func (idx *rustMountIndex) declare(n *graph.Node) {
	if n.Kind != graph.KindPackage || n.Language != "rust" || n.Meta["type_flavor"] != "module" {
		return
	}
	site := rustNodeSite(n)
	if idx.decls[site] == nil {
		idx.decls[site] = make(map[string]*graph.Node)
	}
	if _, duplicate := idx.decls[site][n.Name]; duplicate {
		// Competing declarations need cfg evidence we do not model in
		// general: keep the first node but flag the name ambiguous so
		// lookup answers "unknown" instead of a false "absent".
		idx.markAmbiguous(site, n.Name)
		if idx.decls[site][n.Name] == nil {
			idx.decls[site][n.Name] = n
		}
		return
	}
	idx.decls[site][n.Name] = n
}

func rustAutoTestManifest(file string) string {
	dir := path.Dir(file)
	if path.Base(dir) != "tests" && path.Base(file) == "main.rs" {
		dir = path.Dir(dir)
	}
	if path.Base(dir) == "tests" && !strings.HasPrefix(path.Base(file), ".") {
		return path.Join(path.Dir(dir), "Cargo.toml")
	}
	return ""
}

func indexRustTestMounts(g graph.Store, files rustMountFiles) *rustMountIndex {
	// The framework wraps the changed-file view in its write batch. Keep
	// both wrappers: exact node, file and adjacency reads pass through them.
	store := g
	if batch, ok := store.(*frameworkEdgeBatchStore); ok {
		store = batch.Store
	}
	scoped, _ := store.(*frameworkScopedStore)
	idx := &rustMountIndex{g: g}
	var prefixes []string
	if scoped != nil {
		prefixes = scoped.scope.repoPrefixes
	} else {
		prefixes = append(g.RepoPrefixes(), "")
	}
	// Each #[path] emits an edge to this single annotation per repository.
	// A previous binding still requires reconciliation after the last removal.
	annotations := make([]string, 0, len(prefixes))
	for _, repo := range prefixes {
		annotations = append(annotations, path.Join(repo, "annotation::rust::path"))
	}
	exact := scoped != nil && len(scoped.scope.filePaths) != 0
	if !exact && len(files) == 0 && len(g.GetNodesByIDs(annotations)) == 0 {
		return idx
	}
	idx.decls = make(map[rustMountSite]map[string]*graph.Node)
	idx.files = make(map[string]string)
	idx.modules = make(map[rustMountSite][]*rustTestModule)
	idx.sources = make(map[rustMountSite]*rustMountSource)
	idx.ambiguous = make(map[rustMountSite]map[string]bool)
	idx.libMiss = make(map[string]bool)
	idx.rootFiles = make(map[string]bool)
	idx.packageDirs = make(map[string]bool)
	idx.packageRoots = make(map[string]int)
	idx.traitImpls = make(map[string]map[string]bool)
	if exact {
		idx.loadScoped(scoped.scope, g.GetInEdgesByNodeIDs(annotations), files)
		return idx
	}
	repos := make(map[string]bool)
	for n := range g.NodesByKind(graph.KindPackage) {
		if n.Meta["rust_module_path"] != nil {
			idx.notePathSource(n.FilePath)
			repos[n.RepoPrefix] = true
		}
		idx.declare(n)
	}
	if len(repos) == 0 {
		return idx
	}
	auto := make(map[string][]string)
	var ids []string
	for file := range graph.FileNodeIdentitiesSeq(g, nil) {
		if !repos[file.RepoPrefix] {
			continue
		}
		if path.Base(file.FilePath) == "Cargo.toml" {
			ids = append(ids, file.ID)
		}
		if file.Language != "rust" {
			continue
		}
		idx.files[file.FilePath] = file.RepoPrefix
		if manifest := rustAutoTestManifest(file.FilePath); manifest != "" {
			auto[manifest] = append(auto[manifest], file.FilePath)
		}
	}
	for _, manifest := range g.GetNodesByIDs(ids) {
		for _, file := range idx.indexPackage(manifest, auto[manifest.FilePath]) {
			files[file] = true
		}
	}
	return idx
}

func (idx *rustMountIndex) indexPackage(manifest *graph.Node, auto []string) []string {
	lib, _ := manifest.Meta["cargo_library_name"].(string)
	if lib == "" && manifest.Meta["rust_test_mount_files"] == nil {
		return nil
	}
	dir := path.Dir(manifest.FilePath)
	roots := make(map[string]bool)
	if lib != "" && manifest.Meta["cargo_autotests"] != false {
		for _, file := range auto {
			roots[file] = true
		}
	}
	if paths, _ := manifest.Meta["cargo_test_paths"].(string); paths != "" {
		for p := range strings.SplitSeq(paths, "\x00") {
			if !path.IsAbs(p) {
				roots[path.Join(dir, p)] = true
			}
		}
	}
	if idx.packageDirs != nil {
		idx.packageDirs[dir] = true
	}
	// Build the library before any root, for all roots: deciding it
	// mid-iteration left plain roots with a nil library ("known, not
	// there"), and gating on #[path] roots loses ordinary-root library
	// evidence after the last #[path] is removed. Lazy, so cheap.
	var library *rustTestModule
	{
		p, _ := manifest.Meta["cargo_library_path"].(string)
		if p == "" {
			p = "src/lib.rs"
		}
		if f := path.Join(dir, p); idx.inRepo(f, manifest.RepoPrefix) {
			library = &rustTestModule{rustMountSite: rustMountSite{file: f}, lazyDir: path.Dir(f), libraryContext: true}
			library.root = library
			seen := false
			for _, existing := range idx.libraries {
				seen = seen || existing.file == f
			}
			if !seen {
				idx.libraries = append(idx.libraries, library)
			}
		}
	}
	var frontier []string
	for _, file := range slices.Sorted(maps.Keys(roots)) {
		if !idx.inRepo(file, manifest.RepoPrefix) {
			continue
		}
		if idx.rootFiles != nil && !idx.rootFiles[file] {
			idx.rootFiles[file] = true
			if idx.packageRoots != nil {
				idx.packageRoots[dir]++
			}
		}
		root := idx.module(rustMountSite{file: file}, path.Dir(file), nil)
		root.libName, root.library = lib, library
		frontier = idx.register(root, frontier)
	}
	// Keep the frontier on the manifest so removing a root's last
	// mod still revisits the fixture (scoped loading reads it back).
	slices.Sort(frontier)
	frontier = slices.Compact(frontier)
	current := strings.Join(frontier, "\x00")
	previous, _ := manifest.Meta["rust_test_mount_files"].(string)
	if current != previous {
		updated := *manifest
		updated.Meta = maps.Clone(manifest.Meta)
		if current == "" {
			delete(updated.Meta, "rust_test_mount_files")
		} else {
			updated.Meta["rust_test_mount_files"] = current
		}
		idx.g.AddNode(&updated)
	}
	return frontier
}

// Only the annotation index is repository-wide. Follow it backwards from the
// save and from both sides of each affected package's mount change. A shared
// fixture has to be reconciled against all its owners, even after an unmount.
func (idx *rustMountIndex) loadScoped(scope frameworkExecutionScope, sites map[string][]*graph.Edge, files rustMountFiles) {
	idx.probed = make(map[string]bool)
	idx.nodes = make(map[string][]*graph.Node)
	auto := make(map[string][]string)
	addRoot := func(file string) {
		if id := rustAutoTestManifest(file); id != "" {
			auto[id] = append(auto[id], file)
		}
	}
	parents := make(map[string][]string)
	var nested map[string]bool
	for _, edges := range sites {
		for _, e := range edges {
			if e.Kind != graph.EdgeAnnotated {
				continue
			}
			idx.notePathSource(e.FilePath)
			if hint, _ := e.Meta["rust_path_hint"].(string); hint != "" {
				target := path.Join(path.Dir(e.FilePath), hint)
				parents[target] = append(parents[target], e.FilePath)
				// An ordinary flat mod foo; uses foo/ as the base for
				// inline children, unlike a crate root or a #[path] mount.
				if e.Meta["rust_path_inline"] == true {
					flat := path.Join(strings.TrimSuffix(e.FilePath, ".rs"), hint)
					parents[flat] = append(parents[flat], e.FilePath)
				}
			}
			if id := rustAutoTestManifest(e.FilePath); id != "" {
				auto[id] = append(auto[id], e.FilePath)
				continue
			}
			// A new #[path] or newly enabled autotests may have no prior
			// root. Probe both shapes, but only for the edited package.
			if root, ok := rustIntegrationTestRoot(e.FilePath); ok {
				id := path.Join(root, "Cargo.toml")
				_, edited := scope.fileSet[e.FilePath]
				if _, changed := scope.fileSet[id]; !edited && !changed {
					continue
				}
				tests := path.Join(root, "tests")
				name, _, _ := strings.Cut(strings.TrimPrefix(e.FilePath, tests+"/"), "/")
				addRoot(path.Join(tests, name, "main.rs"))
				if nested == nil {
					nested = make(map[string]bool)
				}
				nested[name] = true
			}
		}
	}
	if len(nested) != 0 {
		for _, matches := range idx.g.FindNodesByNames(slices.Collect(maps.Keys(nested))) {
			for _, n := range matches {
				if n.Kind == graph.KindPackage && n.Language == "rust" && scope.repos[n.RepoPrefix] && path.Base(path.Dir(n.FilePath)) == "tests" {
					addRoot(n.FilePath)
				}
			}
		}
	}

	pending := make([]string, 0, len(scope.filePaths)+len(files))
	follow := func(file string) {
		pending = append(pending, parents[file]...)
		delete(parents, file)
	}
	for _, file := range scope.filePaths {
		addRoot(file)
		pending = append(pending, file)
	}
	pending = slices.AppendSeq(pending, maps.Keys(files))
	// Stop at the nearest manifest: a workspace root may itself be an
	// unrelated package. Each directory is probed at most once.
	seen := make(map[string]bool)
	for len(pending) > 0 {
		last := len(pending) - 1
		file := pending[last]
		pending = pending[:last]
		follow(file)
		for dir := path.Dir(file); !seen[dir]; dir = path.Dir(dir) {
			seen[dir] = true
			id := path.Join(dir, "Cargo.toml")
			n := idx.g.GetNode(id)
			if n == nil || n.Kind != graph.KindFile || !scope.repos[n.RepoPrefix] {
				continue
			}
			// Stored frontier: regular roots from a previous index are
			// rediscovered here (no file scan), so ordinary sibling
			// roots still expand after the last #[path] is removed.
			if previous, _ := n.Meta["rust_test_mount_files"].(string); previous != "" {
				prior := strings.Split(previous, "\x00")
				idx.loadFiles(prior)
				for _, old := range prior {
					files[old] = true
					follow(old)
					addRoot(old)
				}
			}
			if len(files) != 0 || len(sites) != 0 {
				for _, current := range idx.indexPackage(n, auto[id]) {
					files[current] = true
					follow(current)
				}
			}
			break
		}
	}
}

// A library save can revisit hundreds of test roots. Batch their
// declarations and imports once, including misses for removed files.
func (idx *rustMountIndex) loadFiles(files []string) {
	if idx.nodes == nil {
		idx.nodes = make(map[string][]*graph.Node)
	}
	var missing []string
	for _, file := range files {
		if _, loaded := idx.nodes[file]; !loaded {
			missing = append(missing, file)
		}
	}
	if len(missing) == 0 {
		return
	}
	nodes := idx.g.GetFileNodesByPaths(missing)
	imports := graph.OutEdgesByNodeIDsOfKinds(idx.g, missing, []graph.EdgeKind{graph.EdgeImports})
	if idx.imports == nil {
		idx.imports = make(map[string][]*graph.Edge, len(missing))
	}
	for _, file := range missing {
		idx.nodes[file] = nodes[file]
		idx.imports[file] = imports[file]
		if idx.probed == nil {
			continue // full pass already collected declarations and file identities
		}
		for _, n := range nodes[file] {
			if n.Kind == graph.KindFile && n.Language == "rust" {
				idx.probed[file] = true
				idx.files[file] = n.RepoPrefix
			}
			idx.declare(n)
		}
	}
}

func (idx *rustMountIndex) inRepo(file, repo string) bool {
	if idx.probed != nil && !idx.probed[file] {
		idx.probed[file] = true
		if n := idx.g.GetNode(file); n != nil && n.Kind == graph.KindFile && n.Language == "rust" {
			idx.files[file] = n.RepoPrefix
		}
	}
	owner, exists := idx.files[file]
	return exists && owner == repo
}

func (idx *rustMountIndex) register(m *rustTestModule, files []string) []string {
	idx.modules[m.rustMountSite] = append(idx.modules[m.rustMountSite], m)
	// All roots' files join the frontier (not only #[path] trees):
	// scoped loading re-discovers sibling roots from it after the
	// last #[path] is removed.
	if m.scope == "" {
		files = append(files, m.file)
	}
	for _, child := range m.children {
		files = idx.register(child, files)
	}
	return files
}

// dir is the directory for an ordinary `mod child;`. A #[path] literal
// outside an inline module is relative to the containing file instead.
func (idx *rustMountIndex) module(site rustMountSite, dir string, parent *rustTestModule) *rustTestModule {
	m := &rustTestModule{rustMountSite: site, parent: parent}
	m.root = m
	if parent != nil {
		m.root = parent.root
	}
	idx.expand(m, dir, false)
	return m
}

func (idx *rustMountIndex) expand(m *rustTestModule, dir string, lazy bool) {
	site := m.rustMountSite
	if idx.probed != nil {
		if _, loaded := idx.nodes[site.file]; !loaded {
			nodes := idx.g.GetFileNodes(site.file)
			idx.nodes[site.file] = nodes
			for _, n := range nodes {
				idx.declare(n)
			}
		}
	}
	for name, decl := range idx.decls[site] {
		if decl == nil || idx.isAmbiguous(site, name) || decl.Meta["rust_mount_blocked"] == true || rustDeclCfgExcluded(decl, m.root) {
			continue
		}
		literal, _ := decl.Meta["rust_module_path"].(string)
		childDir := path.Join(dir, name)
		if literal != "" {
			if path.IsAbs(literal) || strings.ContainsAny(literal, ":\\") {
				continue
			}
			base := dir
			if site.scope == "" {
				base = path.Dir(site.file)
			}
			childDir = path.Join(base, literal)
		}
		child := rustMountSite{site.file, joinRustUsePath(site.scope, name)}
		if decl.Meta["declaration_only"] == true {
			repo := idx.files[site.file]
			file := childDir
			if literal == "" {
				flat, nested := childDir+".rs", path.Join(childDir, "mod.rs")
				if idx.inRepo(flat, repo) == idx.inRepo(nested, repo) {
					if idx.inRepo(flat, repo) {
						idx.markAmbiguous(site, name) // both exist: not decidable
					}
					continue // neither or both exist
				}
				file = flat
				if idx.inRepo(nested, repo) {
					file = nested
				}
			} else {
				childDir = path.Dir(file)
			}
			if !idx.inRepo(file, repo) || m.contains(file) {
				continue
			}
			child = rustMountSite{file: file}
		}
		if m.children == nil {
			m.children = make(map[string]*rustTestModule)
		}
		if lazy {
			m.children[name] = &rustTestModule{rustMountSite: child, parent: m, root: m.root, lazyDir: childDir, dir: childDir}
		} else {
			m.children[name] = idx.module(child, childDir, m)
		}
	}
}

func (m *rustTestModule) contains(file string) bool {
	for ; m != nil; m = m.parent {
		if m.file == file {
			return true
		}
	}
	return false
}

// Dual-compiled files get both crate:: roots. Only libraries whose
// directory contains the site are candidates (ancestor-dir lookup).
func (idx *rustMountIndex) ensureLibraryModules(site rustMountSite) {
	if idx.libsIndexed != len(idx.libraries) {
		idx.libsByDir = make(map[string][]*rustTestModule)
		for _, lib := range idx.libraries {
			dir := path.Dir(lib.file)
			idx.libsByDir[dir] = append(idx.libsByDir[dir], lib)
		}
		idx.libsIndexed = len(idx.libraries)
	}
	var candidates []*rustTestModule
	for dir := path.Dir(site.file); ; dir = path.Dir(dir) {
		candidates = append(candidates, idx.libsByDir[dir]...)
		if parent := path.Dir(dir); parent == dir {
			break
		}
	}
	for _, lib := range candidates {
		registered := false
		for _, m := range idx.modules[site] {
			registered = registered || m.root == lib
		}
		if registered {
			continue
		}
		key := lib.file + "\x00" + site.file + "\x00" + site.scope
		if idx.libMiss != nil && idx.libMiss[key] {
			continue
		}
		if ms := idx.libraryModules(lib, site); len(ms) > 0 {
			if idx.modules == nil {
				idx.modules = make(map[rustMountSite][]*rustTestModule)
			}
			idx.modules[site] = append(idx.modules[site], ms...)
		} else {
			if idx.libMiss == nil {
				idx.libMiss = make(map[string]bool)
			}
			idx.libMiss[key] = true
		}
	}
}

// libraryModules returns every module for site reachable from lib. The
// same file can be compiled through several module paths (two #[path]
// declarations pointing at one file): each parent is a proven
// compilation context with its own super:: resolution, so all of them
// are kept for the caller to treat as a set — returning whichever the
// map-ordered walk reached first would silently drop the others.
// Children are visited in name order so the result is also stable.
func (idx *rustMountIndex) libraryModules(lib *rustTestModule, site rustMountSite) []*rustTestModule {
	var found []*rustTestModule
	stack := []*rustTestModule{lib}
	visited := make(map[*rustTestModule]bool)
	for len(stack) > 0 {
		m := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited[m] {
			continue
		}
		visited[m] = true
		if m.rustMountSite == site {
			found = append(found, m)
		}
		if m.lazyDir != "" {
			idx.expand(m, m.lazyDir, true)
			m.lazyDir = ""
		}
		for _, name := range slices.Sorted(maps.Keys(m.children)) {
			child := m.children[name]
			// A path attribute can jump sideways, outside the ordinary
			// module hierarchy. Visit its ancestors, not the whole library.
			if child.file == m.file || child.file == site.file || strings.HasPrefix(site.file, child.dir+"/") ||
				idx.pathSources[child.file] || idx.pathSources[child.dir] {
				stack = append(stack, child)
			}
		}
	}
	return found
}

func (idx *rustMountIndex) notePathSource(file string) {
	if idx.pathSources == nil {
		idx.pathSources = make(map[string]bool)
	}
	for ; !idx.pathSources[file]; file = path.Dir(file) {
		idx.pathSources[file] = true
	}
}

// hasActivePackageAncestor: the nearest processed package containing
// file still has at least one live test root. Files outside every
// processed package (shared fixtures at repo root) return false.
func (idx *rustMountIndex) hasActivePackageAncestor(file string) bool {
	for dir := path.Dir(file); ; dir = path.Dir(dir) {
		if idx.packageDirs[dir] {
			return idx.packageRoots[dir] > 0
		}
		if parent := path.Dir(dir); parent == dir {
			return false
		}
	}
}

// provenNotRoot reports whether a fully processed package's root set
// excludes this file (e.g. autotests = false without an explicit
// [[test]]): a positive proof the caller is not compiled as a test
// root, as opposed to a package scoped loading never visited.
func (idx *rustMountIndex) provenNotRoot(site rustMountSite) bool {
	for dir := path.Dir(site.file); ; dir = path.Dir(dir) {
		if idx.packageDirs[dir] {
			return !idx.rootFiles[site.file]
		}
		parent := path.Dir(dir)
		if parent == dir {
			return false
		}
	}
}
