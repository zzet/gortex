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
	mounted  bool
	lazyDir  string // library subtrees are opened only along a lookup path
}

type rustMountIndex struct {
	g       graph.Store
	probed  map[string]bool
	nodes   map[string][]*graph.Node
	files   map[string]string // indexed Rust file -> repository
	decls   map[rustMountSite]map[string]*graph.Node
	modules map[rustMountSite][]*rustTestModule
	sources map[rustMountSite]*rustMountSource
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
	if _, duplicate := idx.decls[site][n.Name]; duplicate || n.Meta["rust_mount_blocked"] == true {
		idx.decls[site][n.Name] = nil // competing declarations need cfg evidence
	} else {
		idx.decls[site][n.Name] = n
	}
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
	auto := make(map[string][]string)
	var manifests map[string]*graph.Node
	if exact {
		manifests = idx.loadScoped(scoped.scope, g.GetInEdgesByNodeIDs(annotations), files, auto)
	} else {
		repos := make(map[string]bool)
		for n := range g.NodesByKind(graph.KindPackage) {
			if n.Meta["rust_module_path"] != nil {
				repos[n.RepoPrefix] = true
			}
			idx.declare(n)
		}
		if len(repos) == 0 {
			return idx
		}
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
		manifests = g.GetNodesByIDs(ids)
	}
	for _, manifest := range manifests {
		idx.indexPackage(manifest, auto[manifest.FilePath], files)
	}
	return idx
}

func (idx *rustMountIndex) indexPackage(manifest *graph.Node, auto []string, files rustMountFiles) {
	lib, _ := manifest.Meta["cargo_library_name"].(string)
	if lib == "" {
		return
	}
	dir := path.Dir(manifest.FilePath)
	roots := make(map[string]bool)
	if manifest.Meta["cargo_autotests"] != false {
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
	var library *rustTestModule
	var mounted []string
	for file := range roots {
		if !idx.inRepo(file, manifest.RepoPrefix) {
			continue
		}
		root := idx.module(rustMountSite{file: file}, path.Dir(file), nil)
		if root.mounted && library == nil {
			p, _ := manifest.Meta["cargo_library_path"].(string)
			if p == "" {
				p = "src/lib.rs"
			}
			if f := path.Join(dir, p); idx.inRepo(f, manifest.RepoPrefix) {
				library = &rustTestModule{rustMountSite: rustMountSite{file: f}, lazyDir: path.Dir(f)}
				library.root = library
			}
		}
		root.libName, root.library = lib, library
		mounted = idx.register(root, mounted)
	}
	// Unlike a call into the fixture, a call from it into the library
	// is not incident to the root. Keep the prior file frontier on the
	// owning manifest so removing a root's last mod still revisits it.
	slices.Sort(mounted)
	mounted = slices.Compact(mounted)
	current := strings.Join(mounted, "\x00")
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
	for _, file := range mounted {
		files[file] = true
	}
}

// A save's package/file scans see only its seed. Discover current declarations
// via the annotation's reverse index, then follow exact Cargo and module paths.
// A prior source list is a worklist, never evidence that a module still exists.
func (idx *rustMountIndex) loadScoped(scope frameworkExecutionScope, sites map[string][]*graph.Edge, files rustMountFiles, auto map[string][]string) map[string]*graph.Node {
	idx.probed = make(map[string]bool)
	idx.nodes = make(map[string][]*graph.Node)
	candidates := make(map[string]bool)
	add := func(file string) {
		if manifest := rustAutoTestManifest(file); manifest != "" {
			auto[manifest] = append(auto[manifest], file)
		}
		for dir := path.Dir(file); ; dir = path.Dir(dir) {
			id := path.Join(dir, "Cargo.toml")
			if candidates[id] {
				break
			}
			candidates[id] = true
			if dir == "." || dir == "/" {
				break
			}
		}
	}
	for _, file := range scope.filePaths {
		add(file)
	}
	var nested map[string]bool
	for _, edges := range sites {
		for _, e := range edges {
			if e.Kind != graph.EdgeAnnotated {
				continue
			}
			add(e.FilePath)
			// A new #[path] can first appear in a child of an ordinary
			// test root. No previous mount then names the root. Probe the
			// enclosing test directory's two possible root shapes; module
			// traversal below still has to prove an actual declaration.
			if _, edited := scope.fileSet[e.FilePath]; !edited || rustAutoTestManifest(e.FilePath) != "" {
				continue
			}
			if root, ok := rustIntegrationTestRoot(e.FilePath); ok {
				tests := path.Join(root, "tests")
				name, _, _ := strings.Cut(strings.TrimPrefix(e.FilePath, tests+"/"), "/")
				add(path.Join(tests, name, "main.rs"))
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
					add(n.FilePath)
				}
			}
		}
	}
	for file := range files {
		add(file)
	}
	manifests := idx.g.GetNodesByIDs(slices.Collect(maps.Keys(candidates)))
	for id, n := range manifests {
		if !scope.repos[n.RepoPrefix] || n.Kind != graph.KindFile {
			delete(manifests, id)
			continue
		}
		if previous, _ := n.Meta["rust_test_mount_files"].(string); previous != "" {
			for file := range strings.SplitSeq(previous, "\x00") {
				files[file] = true
				if rustAutoTestManifest(file) == id {
					auto[id] = append(auto[id], file)
				}
			}
		}
	}
	if len(files) == 0 && len(sites) == 0 {
		return nil // no current or previously mounted source, even for explicit tests
	}
	return manifests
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
	if m.root.mounted && m.scope == "" {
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
	if idx.nodes != nil {
		if _, loaded := idx.nodes[site.file]; !loaded {
			nodes := idx.g.GetFileNodes(site.file)
			idx.nodes[site.file] = nodes
			for _, n := range nodes {
				idx.declare(n)
			}
		}
	}
	for name, decl := range idx.decls[site] {
		if decl == nil {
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
			m.root.mounted = true
		}
		child := rustMountSite{site.file, joinRustUsePath(site.scope, name)}
		if decl.Meta["declaration_only"] == true {
			repo := idx.files[site.file]
			file := childDir
			if literal == "" {
				flat, nested := childDir+".rs", path.Join(childDir, "mod.rs")
				if idx.inRepo(flat, repo) == idx.inRepo(nested, repo) {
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
			m.children[name] = &rustTestModule{rustMountSite: child, parent: m, root: m.root, lazyDir: childDir}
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
