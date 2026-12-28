package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// In Go most captured selectors read a field (`e.Caption`). The gate knows no
// type for `e`, but a method or function it could name is declared in the
// file's own package or in one the file imports.

func isGoFnValue(edge *graph.Edge) bool {
	return strings.HasSuffix(edge.FilePath, ".go")
}

func isUngatedGoFnValue(edge *graph.Edge) bool {
	ungated, _ := edge.Meta["fn_value_ungated"].(bool)
	return ungated && isGoFnValue(edge)
}

// goImportFolders are the folders the resolved imports among a file's
// outgoing rows lead to, sorted. A package outside the graph has no folder; the
// target of its import (`external::time`, `dep::<module>`) stands for it.
func goImportFolders(out []*graph.Edge) []string {
	var folders []string
	for _, edge := range out {
		if edge == nil || edge.Kind != graph.EdgeImports {
			continue
		}
		if strings.HasSuffix(edge.To, ".go") {
			folders = append(folders, filePathDir(edge.To))
		} else if prefix, _, _ := splitGoExternalTarget(edge.To); prefix != "" {
			folders = append(folders, edge.To)
		}
	}
	slices.Sort(folders)
	return slices.Compact(folders)
}

func goImportFoldersKey(folders []string) string { return strings.Join(folders, "\x00") }

// fnValueGoPackages answers which packages the Go files of a pass import. A
// save hands over the rows it has read (goPackagesFromRows); otherwise the rows
// of all files that need it are read together, on first use.
type fnValueGoPackages struct {
	g       graph.Store
	files   []string
	folders map[string][]string
}

func newFnValueGoPackages(g graph.Store, candidates []*graph.Edge) *fnValueGoPackages {
	p := &fnValueGoPackages{g: g}
	seen := make(map[string]struct{})
	for _, edge := range candidates {
		if !isUngatedGoFnValue(edge) {
			continue
		}
		if _, dup := seen[edge.FilePath]; !dup {
			seen[edge.FilePath] = struct{}{}
			p.files = append(p.files, edge.FilePath)
		}
	}
	return p
}

// goPackagesFromRows is newFnValueGoPackages for files whose outgoing rows the
// caller holds, so nothing is read.
func goPackagesFromRows(g graph.Store, files []string, outByNode map[string][]*graph.Edge) *fnValueGoPackages {
	p := &fnValueGoPackages{g: g, folders: make(map[string][]string, len(files))}
	for _, file := range files {
		if strings.HasSuffix(file, ".go") {
			p.folders[file] = goImportFolders(outByNode[file])
		}
	}
	return p
}

func (p *fnValueGoPackages) imported(file string) []string {
	if p.folders == nil {
		p.folders = make(map[string][]string, len(p.files))
		for chunk := range slices.Chunk(p.files, 512) {
			for path, out := range p.g.GetOutEdgesByNodeIDs(chunk) {
				p.folders[path] = goImportFolders(out)
			}
		}
	}
	return p.folders[file]
}

// importsPackageOf reports whether the file imports the package that declares n.
func (p *fnValueGoPackages) importsPackageOf(file string, n *graph.Node) bool {
	if n.FilePath != "" {
		return slices.Contains(p.imported(file), filePathDir(n.FilePath))
	}
	prefix, path, _ := splitGoExternalTarget(n.ID)
	if prefix == "" {
		return false
	}
	return slices.ContainsFunc(p.imported(file), func(folder string) bool {
		_, imported, _ := splitGoExternalTarget(folder)
		// The import of a dependency's package leads to its module.
		return imported == path || prefix == "dep::" && imported != "" && strings.HasPrefix(path, imported+"/")
	})
}

// resolve returns the function or method called name that a selector in the
// capturing file can mean: the only one of the file's repository and of the
// packages the file imports, if its package is the file's own or an imported
// one. A name in another repository that isn't imported decides nothing; one in
// a dependency does, or more field reads would pass for the only method left.
func (p *fnValueGoPackages) resolve(edge *graph.Edge, name string, memo map[string][]*graph.Node) string {
	reachable := func(n *graph.Node) bool {
		return n.FilePath != "" && filePathDir(n.FilePath) == filePathDir(edge.FilePath) || p.importsPackageOf(edge.FilePath, n)
	}
	only, overloaded := onlyDeclaration(findNodesByNameMemo(p.g, name, memo), func(n *graph.Node) bool {
		foreign := n.RepoPrefix != "" && !strings.HasPrefix(edge.FilePath, n.RepoPrefix+"/")
		return isFileLocalLinkage(n) || foreign && (n.FilePath == "" || !reachable(n))
	})
	if only == nil || overloaded || !reachable(only) {
		return ""
	}
	return only.ID
}
