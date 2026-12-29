package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Outside src/, neither a directory nor a Cargo package identifies a crate.
// A binary, a library, and each integration test can have separate mod trees.
func rustStandaloneRoot(file string) bool {
	base := path.Base(file)
	dir := path.Base(path.Dir(file))
	return base == "main.rs" || base == "lib.rs" || base != "mod.rs" && (dir == "tests" || dir == "examples")
}

// Follow only ordinary, unambiguous `mod child;` declarations. Check both
// legal file spellings in one batch, including files with no methods.
func rustDeclaredParents(g graph.Store) map[string]*graph.Node {
	var decls []*graph.Node
	var files []string
	for _, n := range nodesByKindsInLanguage(g, "rust", graph.KindPackage) {
		if n.Meta["rust_default_module_file"] != true || strings.HasPrefix(n.FilePath, "src/") || strings.Contains(n.FilePath, "/src/") {
			continue
		}
		dir := strings.TrimSuffix(n.FilePath, ".rs")
		if rustStandaloneRoot(n.FilePath) || path.Base(n.FilePath) == "mod.rs" {
			dir = path.Dir(n.FilePath)
		}
		stem := path.Join(dir, n.Name)
		decls = append(decls, n)
		files = append(files, stem+".rs", stem+"/mod.rs")
	}
	placements := graph.NodePlacementsByIDs(g, files)
	parents := make(map[string]*graph.Node)
	for i, decl := range decls {
		flat, nested := files[2*i], files[2*i+1]
		if (placements[flat].Kind == graph.KindFile) == (placements[nested].Kind == graph.KindFile) {
			continue
		}
		child := flat
		if placements[nested].Kind == graph.KindFile {
			child = nested
		}
		if _, shared := parents[child]; shared {
			decl = nil // The caller may belong to a different crate.
		}
		parents[child] = decl
	}
	return parents
}

func (idx *rustScopeIndex) declaredModule(n *graph.Node) (root, module string) {
	if idx.moduleParents == nil {
		idx.moduleParents = rustDeclaredParents(idx.store)
	}
	module, _ = n.Meta["scope_mod"].(string)
	file := n.FilePath
	for {
		decl, mounted := idx.moduleParents[file]
		if !mounted {
			if rustStandaloneRoot(file) {
				return file, module
			}
			return "", ""
		}
		if decl == nil || decl.RepoPrefix != n.RepoPrefix {
			return "", ""
		}
		// A root looks for children alongside itself. If it is itself a
		// child, that directory is no longer proven (and may form a cycle).
		if _, nested := idx.moduleParents[decl.FilePath]; nested && rustStandaloneRoot(decl.FilePath) {
			return "", ""
		}
		module = joinRustUsePath(decl.Name, module)
		file = decl.FilePath
	}
}
