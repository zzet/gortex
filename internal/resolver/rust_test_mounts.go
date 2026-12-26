package resolver

import (
	"path"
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
}

type rustMountIndex struct {
	g       graph.Store
	files   map[string]string // indexed Rust file -> repository
	decls   map[rustMountSite]map[string]*graph.Node
	modules map[rustMountSite][]*rustTestModule
	sources map[rustMountSite]*rustMountSource
}

func rustNodeSite(n *graph.Node) rustMountSite {
	scope, _ := n.Meta["scope_mod"].(string)
	return rustMountSite{n.FilePath, scope}
}

func indexRustTestMounts(g graph.Store) *rustMountIndex {
	idx := &rustMountIndex{g: g, decls: make(map[rustMountSite]map[string]*graph.Node)}
	repos := make(map[string]bool)
	for n := range g.NodesByKind(graph.KindPackage) {
		if n.Language != "rust" || n.Meta["type_flavor"] != "module" {
			continue
		}
		if n.Meta["rust_module_path"] != nil {
			repos[n.RepoPrefix] = true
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
	if len(repos) == 0 {
		return idx
	}
	idx.files = make(map[string]string)
	idx.modules = make(map[rustMountSite][]*rustTestModule)
	idx.sources = make(map[rustMountSite]*rustMountSource)
	var manifests []string
	auto := make(map[string][]string)
	for file := range graph.FileNodeIdentitiesSeq(g, nil) {
		if !repos[file.RepoPrefix] {
			continue
		}
		if path.Base(file.FilePath) == "Cargo.toml" {
			manifests = append(manifests, file.ID)
		}
		if file.Language != "rust" {
			continue
		}
		idx.files[file.FilePath] = file.RepoPrefix
		dir := path.Dir(file.FilePath)
		if path.Base(dir) != "tests" && path.Base(file.FilePath) == "main.rs" {
			dir = path.Dir(dir)
		}
		if path.Base(dir) == "tests" && !strings.HasPrefix(path.Base(file.FilePath), ".") {
			manifest := path.Join(path.Dir(dir), "Cargo.toml")
			auto[manifest] = append(auto[manifest], file.FilePath)
		}
	}
	for _, manifest := range g.GetNodesByIDs(manifests) {
		lib, _ := manifest.Meta["cargo_library_name"].(string)
		if lib == "" {
			continue
		}
		dir := path.Dir(manifest.FilePath)
		roots := make(map[string]bool)
		if manifest.Meta["cargo_autotests"] != false {
			for _, file := range auto[manifest.FilePath] {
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
					library = idx.module(rustMountSite{file: f}, path.Dir(f), nil)
				}
			}
			root.libName, root.library = lib, library
			idx.register(root)
		}
	}
	return idx
}

func (idx *rustMountIndex) inRepo(file, repo string) bool {
	owner, exists := idx.files[file]
	return exists && owner == repo
}

func (idx *rustMountIndex) register(m *rustTestModule) {
	idx.modules[m.rustMountSite] = append(idx.modules[m.rustMountSite], m)
	for _, child := range m.children {
		idx.register(child)
	}
}

// dir is the directory for an ordinary `mod child;`. A #[path] literal
// outside an inline module is relative to the containing file instead.
func (idx *rustMountIndex) module(site rustMountSite, dir string, parent *rustTestModule) *rustTestModule {
	m := &rustTestModule{rustMountSite: site, parent: parent}
	m.root = m
	if parent != nil {
		m.root = parent.root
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
		m.children[name] = idx.module(child, childDir, m)
	}
	return m
}

func (m *rustTestModule) contains(file string) bool {
	for ; m != nil; m = m.parent {
		if m.file == file {
			return true
		}
	}
	return false
}
