package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A file can reach several repositories, and a repository can contain several
// libraries. Keep the actual imported crate roots, not just repository names.
type rustCallImports struct {
	libraries map[string]rustLibrary
	uses      map[string]rustAliasEntry
}

type rustLibrary struct {
	repo string
	root string
}

// Collect placements before reading the use trees: the import that proves
// reachability (e.g. extern crate b) need not be the one naming b::parse.
func (cr *CrossRepoResolver) indexRustLibraries(imports []*graph.Edge, placements map[string]graph.NodePlacement) {
	names := make(rustLibraryNames)
	for _, e := range imports {
		to := placements[e.To]
		if to.RepoPrefix == "" || to.RepoPrefix == placements[e.From].RepoPrefix {
			continue
		}
		name, lib := names.lookup(cr.requireGetNode, to)
		if name == "" {
			continue
		}
		if cr.rustImportsByFile == nil {
			cr.rustImportsByFile = make(map[string]*rustCallImports)
		}
		file := cr.rustImportsByFile[e.From]
		if file == nil {
			file = &rustCallImports{libraries: make(map[string]rustLibrary)}
			cr.rustImportsByFile[e.From] = file
		}
		if prior, ok := file.libraries[name]; ok && prior != lib {
			lib = rustLibrary{} // several reachable instances: no unique provider
		}
		file.libraries[name] = lib
	}
}

// Cache hits and misses for one pass, across all import pages. Include
// the repository in the key so a placement cannot reuse another owner's proof.
type rustLibraryNames map[rustLibrary]string

func (names rustLibraryNames) lookup(getNode func(string) *graph.Node, to graph.NodePlacement) (string, rustLibrary) {
	target := strings.ReplaceAll(to.FilePath, "\\", "/")
	root := rustCrateOf(target)
	if path.Base(target) == "Cargo.toml" {
		root = path.Dir(target)
	}
	if root == "" {
		return "", rustLibrary{}
	}
	lib := rustLibrary{repo: to.RepoPrefix, root: root}
	if name, ok := names[lib]; ok {
		return name, lib
	}
	var name string
	if manifest := getNode(path.Join(root, "Cargo.toml")); manifest != nil && manifest.RepoPrefix == lib.repo {
		name, _ = manifest.Meta["cargo_library_name"].(string)
	}
	names[lib] = name
	return name, lib
}

// member is lookup for a crate that can be a member of a workspace: the node of its
// manifest has the name under another key.
func (names rustLibraryNames) member(getNode func(string) *graph.Node, n *graph.Node) string {
	name, lib := names.lookup(getNode, graph.NodePlacement{RepoPrefix: n.RepoPrefix, FilePath: n.FilePath})
	if name == "" && lib.root != "" {
		if manifest := getNode(path.Join(lib.root, "Cargo.toml")); manifest != nil && manifest.RepoPrefix == lib.repo {
			name, _ = manifest.Meta["cargo_member_library"].(string)
			names[lib] = name
		}
	}
	return name
}

func (file *rustCallImports) addUse(e *graph.Edge) {
	raw, _ := e.Meta["rust_source_use_path"].(string)
	if raw == "" {
		return
	}
	for _, binding := range parseRustUseBindings(raw) {
		if file.uses == nil {
			file.uses = make(map[string]rustAliasEntry)
		}
		// An inner use can shadow a file binding, but cannot prove one.
		entry := rustAliasEntry{source: binding.source, ambiguous: e.Meta["rust_use_non_root"] == true}
		addRustAlias(file.uses, binding.local, entry)
	}
}

// Expand only the head: a bare call must name an explicit import, while
// b::parse can name a reachable library directly. Never strip a qualifier
// and retry by basename, even if only one repository defines that name.
func (file *rustCallImports) target(e *graph.Edge, name string) (rustLibrary, string) {
	p, _ := e.Meta["rust_path"].(string)
	if method, selector := strings.CutPrefix(name, "*."); selector {
		owner, _ := e.Meta["receiver_type"].(string)
		if owner == "" || e.Meta["rust_recv"] != nil || e.Meta["rust_recv_expr"] != nil {
			return rustLibrary{}, ""
		}
		p = owner + "::" + method
	}
	if p == "" {
		if strings.Contains(name, "::") { // local callable placeholder
			return rustLibrary{}, ""
		}
		p = name
	}
	head, tail, qualified := strings.Cut(p, "::")
	if binding, ok := file.uses[head]; ok {
		if binding.ambiguous {
			return rustLibrary{}, ""
		}
		p = binding.source
		if qualified {
			p += "::" + tail
		}
	}
	lib, item, _ := strings.Cut(p, "::")
	switch lib {
	case "", "crate", "self", "super", "Self", "std", "core", "alloc":
		return rustLibrary{}, ""
	}
	return file.libraries[lib], item
}

func (cr *CrossRepoResolver) rustCrossRepoCall(e *graph.Edge, name string) *graph.Node {
	if len(cr.rustImportsByFile) == 0 {
		return nil
	}
	file := cr.rustImportsByFile[cr.callerFileID(e)]
	if file == nil {
		return nil
	}
	lib, item := file.target(e, name)
	if item == "" || !isCrossRepoHop(cr.callerRepoPrefix(e), lib.repo) || !cr.reachabilityChecker(e)(lib.repo) {
		return nil
	}
	caller := cr.cachedGetNode(e.From)
	if caller == nil || caller.Language != "rust" || caller.Meta["scope_mod"] != nil {
		return nil
	}
	if raw, _ := e.Meta["rust_path"].(string); raw != "" {
		head, _, _ := strings.Cut(raw, "::")
		if decl := cr.requireGetNode(caller.FilePath + "::" + head); decl != nil && decl.Kind == graph.KindPackage {
			return nil // a local mod shadows the extern prelude
		}
	}
	ws := cr.callerWorkspaceID(e)
	var match *graph.Node
	for _, n := range cr.scopedCandidates(e, rustUseBindingName(item)) {
		if n.RepoPrefix != lib.repo || n.Language != "rust" || n.Meta["visibility"] != "public" ||
			!cr.crossWorkspaceEligible(ws, candidateWorkspaceID(n), "") {
			continue
		}
		root, module := rustTraitCrateAndModule(n.FilePath)
		if root != lib.root || rustNamedTypeInBinary(root, n.FilePath) {
			continue
		}
		owner := nodeReceiverType(n)
		switch n.Kind {
		case graph.KindFunction:
			if strings.HasPrefix(name, "*.") || owner != "" || n.Meta["rust_root_function"] != true {
				continue
			}
		case graph.KindMethod:
			if e.Meta["rust_bare_call"] == true || owner == "" || n.Meta["rust_file_root"] != true {
				continue
			}
			module = joinRustUsePath(module, rustBaseTypeName(owner))
		default:
			continue
		}
		if joinRustUsePath(module, n.Name) != item {
			continue
		}
		if match != nil && match.ID != n.ID {
			return nil
		}
		match = n
	}
	return match
}

// A bare use of an imported name is not evidence for a function in a
// neighbouring file, even when that's the only local candidate.
func (r *Resolver) rustImportedName(file, name string) bool {
	for _, e := range r.callerOutEdges(file) {
		if e.Kind != graph.EdgeImports {
			continue
		}
		raw, _ := e.Meta["rust_source_use_path"].(string)
		if !strings.Contains(raw, name) {
			continue
		}
		for _, binding := range parseRustUseBindings(raw) {
			if binding.local != name {
				continue
			}
			head, _, _ := strings.Cut(binding.source, "::")
			switch head {
			case "crate", "self", "super":
				continue
			}
			if local := r.cachedGetNode(file + "::" + head); local == nil || local.Kind != graph.KindPackage {
				return true
			}
		}
	}
	return false
}
