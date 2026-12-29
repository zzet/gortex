package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// goStdlibRoots are the first path segments of the Go standard library. An
// import below one of them is never a package of an ordinary repository, also
// when a folder there has the same name.
var goStdlibRoots = map[string]bool{
	"archive": true, "bufio": true, "bytes": true, "cmp": true, "compress": true,
	"container": true, "context": true, "crypto": true, "database": true, "debug": true,
	"embed": true, "encoding": true, "errors": true, "expvar": true, "flag": true,
	"fmt": true, "go": true, "hash": true, "html": true, "image": true, "index": true,
	"io": true, "iter": true, "log": true, "maps": true, "math": true, "mime": true,
	"net": true, "os": true, "path": true, "plugin": true, "reflect": true,
	"regexp": true, "runtime": true, "slices": true, "sort": true, "strconv": true,
	"strings": true, "structs": true, "sync": true, "syscall": true, "testing": true,
	"text": true, "time": true, "unicode": true, "unique": true, "unsafe": true, "weak": true,
}

func isGoStdlibImport(importPath string) bool {
	root, _, _ := strings.Cut(importPath, "/")
	return goStdlibRoots[root]
}

// goFolderHolds reports whether dir is the folder of the whole importPath: at
// the root of the repository or below a folder, such as vendor. A
// standard-library package has its folder only in the sources of Go itself.
func goFolderHolds(dir, repoPrefix, module, importPath string) bool {
	if repoPrefix != "" {
		dir = strings.TrimPrefix(dir, repoPrefix+"/")
	}
	if isGoStdlibImport(importPath) {
		return dir == "src/"+importPath || module == "std" && dir == importPath
	}
	return dir == importPath || strings.HasSuffix(dir, "/"+importPath)
}

// commonTrailingSegments counts the path segments a and b end with alike.
func commonTrailingSegments(a, b string) int {
	n, i, j := 0, len(a), len(b)
	for i >= 0 && j >= 0 {
		as, bs := strings.LastIndexByte(a[:i], '/'), strings.LastIndexByte(b[:j], '/')
		if a[as+1:i] != b[bs+1:j] {
			break
		}
		n++
		i, j = as, bs
	}
	return n
}

// goImportFolder returns the folder of the caller's repository that holds the
// imported Go package, or "" if none does or several fit equally well. A folder
// the package ownership certifies wins. Without a certified one, the folder that
// shares the most trailing path segments with the import counts, but only where
// neither the module nor the ownership decides: a known module has its packages
// at exact paths, and what the ownership can't place is no package of it.
func (r *Resolver) goImportFolder(candidates []*graph.Node, callerRepo, importPath string, gate goImportCandidateGate) string {
	module := r.goModules[callerRepo]
	own := importPath == module || strings.HasPrefix(importPath, module+"/")
	guess := !isGoStdlibImport(importPath) && (module == "" || gate.lookup == nil && !own)
	if !guess && gate.lookup == nil {
		return "" // nothing below could score
	}
	best, folder := 0, ""
	for _, c := range candidates {
		if c == nil || callerRepo != "" && c.RepoPrefix != "" && c.RepoPrefix != callerRepo {
			continue
		}
		if c.Language != "" && c.Language != "go" || !goPackageLevelKind(c.Kind) {
			continue
		}
		dir := r.dirFor(c.FilePath)
		score := 0
		switch gate.ownership(c.ID, c.RepoPrefix, c.FilePath, c) {
		case GoPackageOwnershipDifferent:
			continue
		case GoPackageOwnershipExact:
			score = len(importPath) + 1 // above any number of segments
		default:
			if guess {
				score = commonTrailingSegments(strings.TrimPrefix(dir, c.RepoPrefix+"/"), importPath)
			}
		}
		switch {
		case score > best:
			best, folder = score, dir
		case score == best && dir != folder:
			folder = ""
		}
	}
	return folder
}
