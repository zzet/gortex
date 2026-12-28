package indexer

import (
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// goNestedModules lists the folders below a repository's root that have a
// go.mod, relative to it, as found for one committed state of the repository.
type goNestedModules struct {
	metadata *RepoMetadata
	folders  []string
}

// goModuleFoldersLocked maps the folder of each go.mod in the graph to its
// directory on disk: the roots, and the nested modules of the repositories that
// are indexed. The caller holds goModuleMu.
func (mi *MultiIndexer) goModuleFoldersLocked(roots map[string]string, metadata map[string]*RepoMetadata) map[string]string {
	folders := make(map[string]string, len(roots))
	nested := make(map[string]goNestedModules, len(metadata))
	for prefix, root := range roots {
		folders[prefix] = root
		meta := metadata[prefix]
		if meta == nil || prefix == "" {
			continue
		}
		found := mi.goModuleNested[prefix]
		if found.metadata != meta {
			found = goNestedModules{metadata: meta, folders: findNestedGoModules(root, meta.FileMtimes)}
		}
		nested[prefix] = found
		for _, folder := range found.folders {
			folders[prefix+"/"+folder] = filepath.Join(root, filepath.FromSlash(folder))
		}
	}
	mi.goModuleNested = nested
	return folders
}

// noteNestedGoModulesLocked adds the folders of the go.mod files among paths. A
// save resolves before its files are part of the repository's metadata.
func (mi *MultiIndexer) noteNestedGoModulesLocked(prefix, root string, paths []string) {
	found, known := mi.goModuleNested[prefix]
	if !known {
		return // the next lookup finds them all
	}
	for _, file := range paths {
		if filepath.IsAbs(file) {
			rel, err := filepath.Rel(root, file)
			if err != nil {
				continue
			}
			file = rel
		}
		folder := path.Dir(filepath.ToSlash(file))
		if path.Base(filepath.ToSlash(file)) == "go.mod" && folder != "." && !goIgnoresFolder(folder) && !slices.Contains(found.folders, folder) {
			found.folders = append(slices.Clip(found.folders), folder)
		}
	}
	mi.goModuleNested[prefix] = found
}

// findNestedGoModules looks for a go.mod in the folders of the indexed Go files
// and above them.
func findNestedGoModules(root string, files map[string]int64) []string {
	seen := make(map[string]bool)
	var folders []string
	for file := range files {
		if !strings.HasSuffix(file, ".go") {
			continue
		}
		for dir := path.Dir(file); dir != "." && dir != "/" && !seen[dir]; dir = path.Dir(dir) {
			seen[dir] = true
			if goModuleRootStamp(filepath.Join(root, filepath.FromSlash(dir))).modified != 0 && !goIgnoresFolder(dir) {
				folders = append(folders, dir)
			}
		}
	}
	return folders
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
