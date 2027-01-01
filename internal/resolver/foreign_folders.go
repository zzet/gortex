package resolver

import (
	"slices"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// foreignFolders caches the files of folders in other repositories for one
// pass whose directory index lists only the repositories of its own files.
// Workers of a scoped pass share it.
type foreignFolders struct {
	mu    sync.Mutex
	repos map[string]struct{}                 // every repository in the graph, read at first use
	files map[string][]graph.FileNodeIdentity // by folder; an empty entry was looked up too
}

// loadForeignFolders returns the files of the folders in other repositories
// that importPath can mean, in the order of a whole index. A folder starts with
// the name of its repository, so an ordinary outside package has none and costs
// no read.
func (r *Resolver) loadForeignFolders(importPath, callerRepo string, goImport *goForeignImport) []graph.FileNodeIdentity {
	folders := importTails(importPath)
	if goImport != nil {
		folders = append(folders, goImport.folders()...)
	}
	f := r.foreignFolders
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.repos == nil {
		f.repos = make(map[string]struct{})
		for _, repo := range r.graph.RepoPrefixes() {
			f.repos[repo] = struct{}{}
		}
	}
	folders = slices.DeleteFunc(folders, func(folder string) bool {
		repo, _, _ := strings.Cut(folder, "/")
		_, known := f.repos[repo]
		return !known || repo == callerRepo
	})
	var missing []string
	for _, folder := range folders {
		if _, ok := f.files[folder]; !ok {
			f.files[folder] = nil
			missing = append(missing, folder)
		}
	}
	for file := range graph.FileNodeIdentitiesInFolders(r.graph, missing) {
		dir := filePathDir(file.FilePath)
		f.files[dir] = append(f.files[dir], file)
	}
	for _, folder := range missing {
		sortFileIdentities(f.files[folder])
	}
	// As in the cascade over the directory index: the folder that is the
	// import itself, then the others by path.
	out := append([]graph.FileNodeIdentity(nil), f.files[importPath]...)
	exact := len(out)
	for _, folder := range folders {
		if folder != importPath {
			out = append(out, f.files[folder]...)
		}
	}
	sortFileIdentities(out[exact:])
	return out
}

// folderFiles returns the indexed files of one folder, of the pass's own
// repositories or of another one that an import has asked for.
func (r *Resolver) folderFiles(dir string) []graph.FileNodeIdentity {
	if files := r.dirIndex[dir]; len(files) > 0 || r.foreignFolders == nil {
		return files
	}
	r.foreignFolders.mu.Lock()
	defer r.foreignFolders.mu.Unlock()
	return r.foreignFolders.files[dir]
}

// importTails lists the folders dirMatchesImport accepts for importPath.
func importTails(importPath string) []string {
	var tails []string
	for tail, more := importPath, true; more; _, tail, more = strings.Cut(tail, "/") {
		tails = append(tails, tail)
	}
	return tails
}
