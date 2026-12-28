package indexer

import (
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/module"
)

// goNestedModules lists the folders below a repository's root that have a
// go.mod, relative to it. The repository is searched once for each full index;
// a save only looks at the folders of its own files.
type goNestedModules struct {
	indexed time.Time
	checked map[string]bool
	folders []string
}

func newGoNestedModules() *goNestedModules {
	return &goNestedModules{checked: make(map[string]bool)}
}

// add looks for a go.mod in the folder of file and above it, and reports
// whether it found a new one. Only a go.mod itself has its folder checked again.
func (n *goNestedModules) add(root, file string) bool {
	known := len(n.folders)
	dir := path.Dir(file)
	if path.Base(file) == "go.mod" {
		delete(n.checked, dir)
	} else if !strings.HasSuffix(file, ".go") {
		return false
	}
	for ; dir != "." && dir != "/" && !n.checked[dir]; dir = path.Dir(dir) {
		n.checked[dir] = true
		if !goIgnoresFolder(dir) && !slices.Contains(n.folders, dir) &&
			goModuleRootStamp(filepath.Join(root, filepath.FromSlash(dir))).modified != 0 {
			n.folders = append(n.folders, dir)
		}
	}
	return len(n.folders) > known
}

// nestedGoModulesLocked returns the nested modules of an indexed repository. A
// removed go.mod stays listed; its stamp shows that it is gone. The caller holds
// goModuleMu.
func (mi *MultiIndexer) nestedGoModulesLocked(prefix string, meta *RepoMetadata) *goNestedModules {
	if found := mi.goModuleNested[prefix]; found != nil && found.indexed.Equal(meta.fullIndexTime()) {
		return found
	}
	found := newGoNestedModules()
	found.indexed = meta.fullIndexTime()
	for file := range meta.FileMtimes {
		if strings.HasSuffix(file, ".go") {
			found.add(meta.RootPath, file)
		}
	}
	if mi.goModuleNested == nil {
		mi.goModuleNested = make(map[string]*goNestedModules)
	}
	mi.goModuleNested[prefix] = found
	return found
}

// goModuleFoldersLocked maps the folder of each go.mod in the graph to its
// directory on disk: the roots, and the nested modules of the repositories that
// are indexed. The caller holds goModuleMu.
func (mi *MultiIndexer) goModuleFoldersLocked(roots map[string]string, metadata map[string]*RepoMetadata) map[string]string {
	folders := make(map[string]string, len(roots))
	maps.DeleteFunc(mi.goModuleNested, func(prefix string, _ *goNestedModules) bool { return metadata[prefix] == nil })
	for prefix, root := range roots {
		folders[prefix] = root
		meta := metadata[prefix]
		if meta == nil || prefix == "" {
			continue
		}
		for _, folder := range mi.nestedGoModulesLocked(prefix, meta).folders {
			folders[prefix+"/"+folder] = filepath.Join(root, filepath.FromSlash(folder))
		}
	}
	return folders
}

// noteSavedGoModules looks for nested modules around the files of a save, which
// resolves before they are part of the repository's metadata.
func (mi *MultiIndexer) noteSavedGoModules(idx *Indexer, prefix string, meta *RepoMetadata, paths []string) {
	mi.goModuleMu.Lock()
	defer mi.goModuleMu.Unlock()
	changed := touchesGoModule(paths)
	for _, file := range paths {
		file = idx.relKey(file)
		if prefix != "" && filepath.IsLocal(file) && mi.nestedGoModulesLocked(prefix, meta).add(meta.RootPath, file) {
			changed = true
		}
	}
	if changed {
		mi.goModuleChecked = time.Time{}
	}
}

// withUnpublishedGoModules adds the nested modules of the repository that idx
// indexes for the first time. Without them its imports would end at another
// checkout's copy, or outside.
func (mi *MultiIndexer) withUnpublishedGoModules(idx *Indexer, modules map[string]string) map[string]string {
	prefix, root := idx.repoPrefix, idx.rootPath
	if prefix == "" || root == "" || mi.GetMetadata(prefix) != nil {
		return modules
	}
	nested := idx.walkedGoModules.Load()
	if nested == nil || len(nested.folders) == 0 {
		return modules
	}
	merged := maps.Clone(modules)
	if merged == nil {
		merged = make(map[string]string)
	}
	for _, folder := range nested.folders {
		if name := readGoModModule(filepath.Join(root, filepath.FromSlash(folder))); name != "" {
			merged[prefix+"/"+folder] = name
		}
	}
	dropUnusableGoModules(merged)
	return merged
}

// dropUnusableGoModules removes the nested modules that no import can mean:
// those with an invalid path, or with the path of the root module.
func dropUnusableGoModules(modules map[string]string) {
	maps.DeleteFunc(modules, func(folder, name string) bool {
		repo, _, nested := strings.Cut(folder, "/")
		return nested && (name == modules[repo] || module.CheckPath(name) != nil)
	})
}

// goIgnoresFolder reports whether the go command leaves out dir, so that no
// other module can import from it.
func goIgnoresFolder(dir string) bool {
	return slices.ContainsFunc(strings.Split(dir, "/"), func(name string) bool {
		return name == "testdata" || name == "vendor" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
	})
}

// hasGoModule reports whether repo has a go.mod, in its root or below.
func hasGoModule(modules map[string]string, repo string) bool {
	if modules[repo] != "" {
		return true
	}
	for folder := range modules {
		if strings.HasPrefix(folder, repo+"/") {
			return true
		}
	}
	return false
}
