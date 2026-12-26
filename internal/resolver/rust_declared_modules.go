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
	return base == "main.rs" || base == "lib.rs" || base != "mod.rs" && path.Base(path.Dir(file)) == "tests"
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

// declaredParent returns the `mod child;` declaration mounting file,
// from the census when present, otherwise from one cached exact name
// read. A save snapshot seeded by called names carries no KindPackage
// census, so without this the mounting of tests/ roots and outside
// src/ trees would be invisible exactly when a save needs it. The
// read is verified against the declaration itself: its file must
// name this file under exactly one of the two legal spellings, and
// no second parent file may claim it. Standalone roots never fall
// back, so a root cannot be mounted under an unrelated declaration
// that happens to share its stem.
func (idx *rustScopeIndex) declaredParent(file, repo string) (*graph.Node, bool) {
	if idx.moduleParents == nil {
		idx.moduleParents = rustDeclaredParents(idx.store)
	}
	if decl, mounted := idx.moduleParents[file]; mounted {
		return decl, true
	}
	if idx.store == nil || rustStandaloneRoot(file) || strings.HasPrefix(file, "src/") || strings.Contains(file, "/src/") {
		return nil, false
	}
	base := path.Base(file)
	name := strings.TrimSuffix(base, ".rs")
	if base == "mod.rs" {
		name = path.Base(path.Dir(file))
	}
	if name == "" || name == "." || name == "/" {
		return nil, false
	}
	var found *graph.Node
	for _, cand := range idx.store.FindNodesByNameInRepo(name, repo) {
		if cand == nil || cand.Kind != graph.KindPackage || cand.RepoPrefix != repo {
			continue
		}
		if cand.Meta["rust_default_module_file"] != true {
			continue
		}
		dir := strings.TrimSuffix(cand.FilePath, ".rs")
		if rustStandaloneRoot(cand.FilePath) || path.Base(cand.FilePath) == "mod.rs" {
			dir = path.Dir(cand.FilePath)
		}
		stem := path.Join(dir, cand.Name)
		var other string
		switch file {
		case stem + ".rs":
			other = stem + "/mod.rs"
		case stem + "/mod.rs":
			other = stem + ".rs"
		default:
			continue
		}
		if idx.store.GetNode(other) != nil {
			continue // both spellings exist: the declaration is ambiguous
		}
		if found != nil && found.FilePath != cand.FilePath {
			idx.moduleParents[file] = nil
			return nil, true
		}
		found = cand
	}
	if found == nil {
		// The name index may be seeded without the declaration;
		// scan the legal parent files' own declaration edges.
		var ambiguous bool
		found, ambiguous = idx.declaredParentByFileScan(file, repo, name)
		if ambiguous {
			idx.moduleParents[file] = nil
			return nil, true
		}
	}
	if found == nil {
		return nil, false
	}
	idx.moduleParents[file] = found
	return found, true
}

// declaredParentByFileScan looks for the `mod name;` declaration
// mounting file among the legal parent files for its spelling
// (mod.rs/lib.rs/main.rs, the directory-named file such as
// tests/tests.rs, and the sibling <dir>.rs), verified through each
// candidate's own Defines edges to KindPackage nodes. It is the
// point-read counterpart of the census: no directory is treated as
// a crate, only an actual declaration counts.
func (idx *rustScopeIndex) declaredParentByFileScan(file, repo, name string) (*graph.Node, bool) {
	searchDir := path.Dir(file)
	if path.Base(file) == "mod.rs" {
		searchDir = path.Dir(searchDir)
	}
	candidates := []string{
		path.Join(searchDir, "mod.rs"),
		path.Join(searchDir, "lib.rs"),
		path.Join(searchDir, "main.rs"),
		path.Join(searchDir, path.Base(searchDir)+".rs"),
	}
	if searchDir != "." && searchDir != "/" && searchDir != "" {
		candidates = append(candidates, searchDir+".rs")
	}
	var found *graph.Node
	seen := make(map[string]struct{})
	for _, candFile := range candidates {
		if candFile == file {
			continue
		}
		if _, dup := seen[candFile]; dup {
			continue
		}
		seen[candFile] = struct{}{}
		node := idx.store.GetNode(candFile)
		if node == nil || node.RepoPrefix != repo || node.Kind != graph.KindFile {
			continue
		}
		for _, e := range idx.store.GetOutEdges(node.ID) {
			if e.Kind != graph.EdgeDefines {
				continue
			}
			decl := idx.store.GetNode(e.To)
			if decl == nil || decl.Kind != graph.KindPackage || decl.RepoPrefix != repo || decl.Name != name {
				continue
			}
			if decl.Meta["rust_default_module_file"] != true {
				continue
			}
			dir := strings.TrimSuffix(decl.FilePath, ".rs")
			if rustStandaloneRoot(decl.FilePath) || path.Base(decl.FilePath) == "mod.rs" {
				dir = path.Dir(decl.FilePath)
			}
			stem := path.Join(dir, decl.Name)
			var other string
			switch file {
			case stem + ".rs":
				other = stem + "/mod.rs"
			case stem + "/mod.rs":
				other = stem + ".rs"
			default:
				continue
			}
			if idx.store.GetNode(other) != nil {
				continue
			}
			if found != nil && found.FilePath != decl.FilePath {
				return nil, true
			}
			found = decl
		}
	}
	return found, false
}

func (idx *rustScopeIndex) declaredModule(n *graph.Node) (root, module string) {
	if idx.moduleParents == nil {
		idx.moduleParents = rustDeclaredParents(idx.store)
	}
	module, _ = n.Meta["scope_mod"].(string)
	file := n.FilePath
	for {
		decl, mounted := idx.declaredParent(file, n.RepoPrefix)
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
