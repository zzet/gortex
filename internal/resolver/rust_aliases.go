package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const rustAliasDepthLimit = 32

type rustAliasKey struct {
	repo string
	file string
	name string
}

type rustExportAliasKey struct {
	repo  string
	crate string
	name  string
}

type rustAliasEntry struct {
	private   bool // a glob that only the module and those below it see
	source    string
	file      string
	ambiguous bool
	// public is set only where the source edge proves package-wide
	// visibility (a file-root `pub use`, or a re-exported extern crate).
	public bool
}

type rustImportScope struct {
	repo, file, inline string
}

func rustNodeImportScope(n *graph.Node) rustImportScope {
	inline, _ := n.Meta["scope_mod"].(string)
	return rustImportScope{n.RepoPrefix, n.FilePath, inline}
}

type rustTypeAliasIndex struct {
	examples *rustExampleCache
	evidence rustExampleEvidence

	uses       map[rustAliasKey][]rustUseBinding // keyed by repo and file; name is empty
	opaqueUses map[rustAliasKey]bool
	rootUses   map[rustAliasKey]rustAliasEntry
	inlineUses map[rustScopedOwner]rustAliasEntry
	blockUses  map[rustBlockUseKey]rustAliasEntry // `use` inside a function body
	publicUses map[rustAliasKey]rustAliasEntry    // file-root pub use, excluding restricted visibility
	moduleUses map[rustScopedOwner]rustAliasEntry // re-exports by the module that has them
	globs      map[rustImportScope]rustAliasEntry
	bareGlobs  map[string][]rustImportScope // possible workspace competitors, by path head
	local      map[rustAliasKey]rustAliasEntry
	exported   map[rustExportAliasKey]rustAliasEntry
	foreign    map[rustAliasKey]bool // imported libraries, keyed by file and crate name
	// globExports records file-root (or inline-module) re-exported
	// globs (`pub use crate::other::*`) by declaring file and inline
	// scope, and the private ones, which serve only the module itself and
	// those below it; the prefix is the entry source.
	globExports map[rustGlobExportKey][]rustAliasEntry
	// externs records `extern crate <source> as <alias>` bindings by the
	// file declaring them, so a qualified path can cross a facade crate
	// (`grep::printer::Stats` -> the grep_printer crate) instead of
	// treating the alias segment as a module of the facade.
	externs map[rustAliasKey]rustAliasEntry
}

// rustBlockUseKey names a binding of one function; start tells two functions
// of the same name in a file apart.
type rustBlockUseKey struct {
	repo, file, function string
	start                int
	name                 string
}

type rustGlobExportKey struct {
	repo, file, inline string
}

type rustUseBinding struct {
	source string
	local  string
}

func newRustTypeAliasIndex(g graph.Store) *rustTypeAliasIndex {
	return newRustTypeAliasIndexWithPath(g, rustUsePathFromEdge)
}

func newRustTypeAliasIndexWithPath(g graph.Store, usePath func(*graph.Edge) string) *rustTypeAliasIndex {
	if g == nil {
		return nil
	}
	idx := &rustTypeAliasIndex{
		uses:        make(map[rustAliasKey][]rustUseBinding),
		opaqueUses:  make(map[rustAliasKey]bool),
		rootUses:    make(map[rustAliasKey]rustAliasEntry),
		local:       make(map[rustAliasKey]rustAliasEntry),
		exported:    make(map[rustExportAliasKey]rustAliasEntry),
		externs:     make(map[rustAliasKey]rustAliasEntry),
		globExports: make(map[rustGlobExportKey][]rustAliasEntry),
	}
	idx.examples = &rustExampleCache{}
	idx.evidence = rustExampleEvidence{get: g.GetNode, out: g.GetOutEdges}
	names := make(rustLibraryNames)
	// On a save, the modules a changed file imports can re-export the
	// types needed to follow a receiver chain. The full pass already
	// reads every import.
	store := g
	if batch, ok := store.(*frameworkEdgeBatchStore); ok {
		store = batch.Store
	}
	scoped, _ := store.(*frameworkScopedStore)
	var files map[string]struct{}
	if scoped != nil && len(scoped.scope.filePaths) != 0 {
		files = make(map[string]struct{})
	}

	var page []*graph.Edge
	for edge := range g.EdgesByKind(graph.EdgeImports) {
		if edge == nil || !strings.HasSuffix(edge.From, ".rs") {
			continue
		}
		if files != nil && edge.Meta["resolved_via"] == "rust_module" {
			if _, local := scoped.scope.fileSet[edge.To]; !local {
				files[edge.To] = struct{}{}
			}
		}
		page = append(page, edge)
		if len(page) == resolvePendingPageRows {
			idx.addImportPage(g, page, names, usePath)
			page = page[:0]
		}
	}
	if len(page) != 0 {
		idx.addImportPage(g, page, names, usePath)
	}
	// A scoped store enumerates outgoing imports only for changed files.
	// Field types belong to their declaring modules, which can be outside
	// that set. Read their imports in a batch, using the same alias rules.
	if files != nil {
		// A grouped use like crate::{Cell, Config} names the crate root,
		// not the file that currently declares either type. Its re-exports
		// are still needed when only the importer is being re-read.
		for key, bindings := range idx.uses {
			if _, local := scoped.scope.fileSet[key.file]; !local {
				continue
			}
			for _, use := range bindings {
				name, root := strings.CutPrefix(use.source, "crate::")
				if !root || strings.Contains(name, "::") {
					continue
				}
				crate, _ := rustTraitCrateAndModule(key.file)
				if !rustNamedTypeInBinary(crate, key.file) && (strings.HasPrefix(key.file, "src/") || strings.Contains(key.file, "/src/")) {
					lib := path.Join(crate, "src/lib.rs")
					if _, local := scoped.scope.fileSet[lib]; !local {
						files[lib] = struct{}{}
					}
				}
				break
			}
		}
		for n := range g.NodesByKind(graph.KindField) {
			if _, local := scoped.scope.fileSet[n.FilePath]; !local && n.Language == "rust" {
				files[n.FilePath] = struct{}{}
			}
		}
		// Follow only re-exports past the first hop. Read each module
		// once, including when two modules re-export each other.
		seen := make(map[string]bool)
		for depth := 0; len(files) > 0 && depth < rustAliasDepthLimit; depth++ {
			for file := range files {
				seen[file] = true
			}
			rows := graph.OutEdgesByNodeIDsOfKinds(g, sortedKeys(files), []graph.EdgeKind{graph.EdgeImports})
			clear(files)
			page = page[:0]
			for _, edges := range rows {
				for _, edge := range edges {
					target, _, _ := strings.Cut(edge.To, "::")
					if _, included := scoped.scope.fileSet[target]; included {
						continue // already in the incoming scope
					}
					if edge.Meta["reexport"] == true && edge.Meta["resolved_via"] == "rust_module" && !seen[edge.To] {
						files[edge.To] = struct{}{}
					}
					page = append(page, edge)
				}
			}
			if len(page) > 0 {
				idx.addImportPage(g, page, names, usePath)
			}
		}
	}
	if len(idx.local) == 0 && len(idx.exported) == 0 && len(idx.uses) == 0 && len(idx.opaqueUses) == 0 && len(idx.foreign) == 0 && len(idx.externs) == 0 && len(idx.globExports) == 0 {
		return nil
	}
	return idx
}

// rustExternCrateName returns the target crate name of an extern
// crate edge in any of its rewritten forms: the raw placeholder
// (`unresolved::import::grep_printer`), the generic resolver's
// external form (`external::grep_printer`), or a concrete file
// target, whose crate is identified by its manifest.
func rustExternCrateName(g graph.Store, names rustLibraryNames, repo string, edge *graph.Edge) string {
	to := strings.TrimPrefix(strings.TrimPrefix(edge.To, "unresolved::import::"), "external::")
	to = strings.ReplaceAll(to, "\\", "/")
	if to != "" && !strings.Contains(to, "/") && !strings.Contains(to, "::") {
		return normalizeRustUsePath(to)
	}
	p := strings.ReplaceAll(to, "::", "/")
	if node := g.GetNode(edge.To); node != nil && node.FilePath != "" {
		p = strings.ReplaceAll(node.FilePath, "\\", "/")
	}
	root := ""
	switch {
	case strings.Contains(p, "/src/"):
		root = p[:strings.LastIndex(p, "/src/")]
	case strings.HasSuffix(p, ".rs"):
		root = path.Dir(p)
	default:
		return ""
	}
	manifest := "Cargo.toml"
	if root != "" && root != "." {
		manifest = root + "/Cargo.toml"
	}
	name, _ := names.lookup(g.GetNode, graph.NodePlacement{RepoPrefix: repo, FilePath: manifest})
	return strings.ReplaceAll(name, "-", "_")
}

func (idx *rustTypeAliasIndex) addImportPage(g graph.Store, page []*graph.Edge, names rustLibraryNames, usePath func(*graph.Edge) string) {
	ids := make([]string, 0, len(page))
	for _, edge := range page {
		ids = append(ids, edge.From)
		if edge.CrossRepo {
			ids = append(ids, edge.To)
		}
	}
	placements := graph.NodePlacementsByIDs(g, ids)
	for _, edge := range page {
		var library string
		if edge.CrossRepo {
			library, _ = names.lookup(g.GetNode, placements[edge.To])
		} else if edge.Meta["extern_crate"] == true {
			// A missing or policy-blocked extern crate still rules out a
			// same-named local fallback for its qualified calls.
			library, _ = strings.CutPrefix(edge.To, "external::")
		}
		if library != "" {
			if idx.foreign == nil {
				idx.foreign = make(map[rustAliasKey]bool)
			}
			idx.foreign[rustAliasKey{file: edge.From, name: library}] = true
		}
		repo := placements[edge.From].RepoPrefix
		key := rustAliasKey{repo: repo, file: edge.From}
		if edge.Meta["extern_crate"] == true {
			// The alias segment of a facade path (`grep::printer`) is an
			// extern crate rename, not a module. Record the target crate
			// name under the alias so owner paths can cross it; a
			// non-re-exported extern crate stays crate-local. This must
			// happen before the empty-source continue below: after the
			// generic resolver rewrites the target to `external::<crate>`
			// the edge carries neither a use path nor source text, and
			// skipping it here loses the alias entirely.
			alias, _ := edge.Meta["alias"].(string)
			crateName := rustExternCrateName(g, names, repo, edge)
			if alias == "" {
				alias = rustUseBindingName(crateName)
			}
			if alias != "" && crateName != "" && !strings.Contains(crateName, "::") {
				entry := rustAliasEntry{source: crateName, file: edge.From}
				if reexport, _ := edge.Meta["reexport"].(bool); reexport {
					entry.public = true
				}
				addRustAlias(idx.externs, rustAliasKey{repo: repo, file: edge.From, name: alias}, entry)
			}
		}
		raw := usePath(edge)
		source, _ := edge.Meta["rust_source_use_path"].(string)
		if raw == "" && source == "" {
			continue
		}
		// The textual use-tree parser cannot enumerate globs or reliably
		// split a tree containing comments. Older edges may lack source text.
		glob := strings.Contains(source, "*")
		if source == "" || glob || strings.Contains(source, "//") {
			idx.opaqueUses[key] = true
		}
		if glob {
			// A block use has no module scope stamp.
			inline, _ := edge.Meta["scope_mod"].(string)
			if inline != "" || edge.Meta["rust_use_non_root"] != true {
				idx.addReceiverGlob(rustImportScope{repo, edge.From, inline}, source, edge)
			}
			if (inline != "" || edge.Meta["rust_use_non_root"] != true) && source != "" && !strings.Contains(source, "//") {
				// A re-exported glob (`pub use crate::other::*`) makes
				// the prefix's names reachable at this module's path, any
				// other one only inside the module and those below it.
				// Record the prefix (without the trailing `::*`), with
				// package-wide visibility only for a genuine `pub`.
				key := rustGlobExportKey{repo: repo, file: edge.From, inline: inline}
				for _, use := range expandRustUseTree("", normalizeRustUsePath(source)) {
					prefix, isGlob := strings.CutSuffix(use.source, "::*")
					if isGlob && prefix != "" && !strings.ContainsAny(prefix, "/*{# \t\n\r") {
						idx.globExports[key] = append(idx.globExports[key], rustAliasEntry{source: prefix, file: edge.From, public: edge.Meta["rust_public_use"] == true, private: edge.Meta["reexport"] != true})
					}
				}
			}
		}
		if source != "" {
			uses := parseRustUseBindings(source)
			if edge.Meta["rust_public_use"] == true && len(uses) != 0 {
				if idx.publicUses == nil {
					idx.publicUses = make(map[rustAliasKey]rustAliasEntry)
				}
				for _, use := range uses {
					addRustAlias(idx.publicUses, rustAliasKey{repo, edge.From, use.local}, rustAliasEntry{source: use.source})
				}
			}
			if edge.Meta["reexport"] == true && edge.Meta["rust_use_scope_kind"] != "fn" {
				if idx.moduleUses == nil {
					idx.moduleUses = make(map[rustScopedOwner]rustAliasEntry)
				}
				inline, _ := edge.Meta["scope_mod"].(string)
				for _, use := range uses {
					key := rustScopedOwner{rustImportScope{repo, edge.From, inline}, use.local}
					public := idx.moduleUses[key].public || edge.Meta["rust_crate_use"] != true
					addRustAlias(idx.moduleUses, key, rustAliasEntry{source: use.source, file: edge.From})
					entry := idx.moduleUses[key]
					entry.public = public
					idx.moduleUses[key] = entry
				}
			}
			if edge.Meta["reexport"] == true && len(uses) != 0 {
				// The raw edge path of a grouped use (`pub(crate) use
				// crate::flags::{hiargs::HiArgs, …}`) names only the
				// group prefix, so the raw-binding loop below misses
				// the members. The source text carries them all.
				if idx.exported == nil {
					idx.exported = make(map[rustExportAliasKey]rustAliasEntry)
				}
				for _, use := range uses {
					if use.local == "" || use.local == "_" {
						continue
					}
					addRustAlias(idx.exported, rustExportAliasKey{
						repo:  repo,
						crate: rustAliasCrate(edge.From),
						name:  use.local,
					}, rustAliasEntry{source: use.source, file: edge.From})
				}
			}
			if inline, _ := edge.Meta["scope_mod"].(string); inline != "" && len(uses) != 0 {
				if idx.inlineUses == nil {
					idx.inlineUses = make(map[rustScopedOwner]rustAliasEntry)
				}
				scope := rustImportScope{repo, edge.From, inline}
				absolute := strings.HasPrefix(source, "::") || rustAbsoluteUseGroupItem.MatchString(source)
				for _, binding := range uses {
					addRustAlias(idx.inlineUses, rustScopedOwner{scope, binding.local}, rustAliasEntry{source: binding.source, ambiguous: absolute})
				}
			}
			if edge.Meta["rust_use_scope_kind"] == "fn" && len(uses) != 0 {
				if idx.blockUses == nil {
					idx.blockUses = make(map[rustBlockUseKey]rustAliasEntry)
				}
				function, _ := edge.Meta["rust_use_scope_name"].(string)
				start, _ := metaIntValue(edge.Meta["rust_use_scope_start"])
				for _, binding := range uses {
					addRustAlias(idx.blockUses, rustBlockUseKey{repo, edge.From, function, start, binding.local}, rustAliasEntry{source: binding.source})
				}
			}
			idx.uses[key] = append(idx.uses[key], uses...)
			if edge.Meta["rust_use_non_root"] != true {
				for _, binding := range uses {
					addRustAlias(idx.rootUses, rustAliasKey{repo: repo, file: edge.From, name: binding.local}, rustAliasEntry{source: binding.source, file: edge.From})
				}
			}
		}
		for _, binding := range parseRustUseBindings(raw) {
			if binding.local == "" || binding.source == "" || binding.local == "_" {
				continue
			}
			entry := rustAliasEntry{source: binding.source, file: edge.From}
			addRustAlias(idx.local, rustAliasKey{repo: repo, file: edge.From, name: binding.local}, entry)
			if edge.Meta != nil {
				if reexport, _ := edge.Meta["reexport"].(bool); reexport {
					addRustAlias(idx.exported, rustExportAliasKey{
						repo:  repo,
						crate: rustAliasCrate(edge.From),
						name:  binding.local,
					}, entry)
				}
			}
		}
	}
}

func addRustAlias[K comparable](aliases map[K]rustAliasEntry, key K, entry rustAliasEntry) {
	current, exists := aliases[key]
	if !exists {
		aliases[key] = entry
		return
	}
	if current.ambiguous || entry.ambiguous || current.source != entry.source {
		current.ambiguous = true
		aliases[key] = current
	}
}

// resolve follows aliases visible in node's source file, then public re-export
// aliases at the crate boundary. It returns the canonical Rust path, whether an
// alias was traversed, and false when the alias set is ambiguous or cyclic.
func (idx *rustTypeAliasIndex) resolve(node *graph.Node, name string) (string, bool, bool) {
	if node == nil {
		name = normalizeRustUsePath(name)
		return name, false, name != ""
	}
	return idx.resolveAt(node.RepoPrefix, node.FilePath, name)
}

func (idx *rustTypeAliasIndex) resolveAt(repo, file, name string) (string, bool, bool) {
	name = normalizeRustUsePath(name)
	if idx == nil || name == "" {
		return name, false, name != ""
	}

	crate := rustAliasCrate(file)
	current := name
	changed := false
	seen := make(map[string]struct{}, rustAliasDepthLimit)

	for depth := 0; depth < rustAliasDepthLimit; depth++ {
		lookup := rustUseBindingName(current)
		if lookup == "" {
			return current, changed, true
		}
		state := file + "\x00" + current
		if _, duplicate := seen[state]; duplicate {
			return "", changed, false
		}
		seen[state] = struct{}{}

		entry, exists := idx.local[rustAliasKey{repo: repo, file: file, name: lookup}]
		if exists && entry.ambiguous {
			return "", changed, false
		}
		if exists && normalizeRustUsePath(entry.source) == current {
			// The current value is already this file-local import's canonical
			// path. Continue at the crate re-export layer instead of applying
			// the same alias forever.
			exists = false
		}
		if !exists {
			entry, exists = idx.exported[rustExportAliasKey{repo: repo, crate: crate, name: lookup}]
			// A re-export in an example target is private to that target:
			// a pub use there exports nothing to the library, another
			// example, or a test — but a file that mounts the re-export's
			// module (demo.rs `mod common;`, common.rs `pub use ...`)
			// reaches it under its own example.
			if exists && rustExampleMismatch(idx.examples, idx.evidence, repo, file, entry.file) {
				exists = false
			}
			if exists && entry.ambiguous {
				return "", changed, false
			}
			if exists && normalizeRustUsePath(entry.source) == current {
				return current, changed, true
			}
		}
		if !exists {
			return current, changed, true
		}
		if entry.source == "" {
			return "", changed, false
		}
		current = normalizeRustUsePath(entry.source)
		file = entry.file
		changed = true
	}
	return "", changed, false
}

func rustUsePathFromEdge(edge *graph.Edge) string {
	// Inline and block imports must not enter the file-wide alias table.
	if edge == nil || edge.Meta["rust_use_non_root"] == true {
		return ""
	}
	if edge.Meta != nil {
		if raw, _ := edge.Meta["rust_use_path"].(string); strings.TrimSpace(raw) != "" {
			return normalizeRustUsePath(raw)
		}
	}
	const prefix = "unresolved::import::"
	if !strings.HasPrefix(edge.To, prefix) {
		return ""
	}
	return normalizeRustUsePath(strings.TrimPrefix(edge.To, prefix))
}

func normalizeRustUsePath(raw string) string {
	raw = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), ";"))
	raw = strings.ReplaceAll(raw, "/", "::")
	for strings.Contains(raw, "::::") {
		raw = strings.ReplaceAll(raw, "::::", "::")
	}
	return strings.Trim(raw, ":")
}

// RustRootUsePaths returns unambiguous explicit bindings at file scope.
// The use spelling, unlike the edge target, survives module resolution and
// does not require the imported crate to be present in the graph.
func RustRootUsePaths(g graph.Reader, file string) map[string]string {
	var paths map[string]string
	for _, edge := range g.GetOutEdges(file) {
		if edge.Kind != graph.EdgeImports {
			continue
		}
		raw := rustVariantImportEvidence(edge)
		if raw == "" {
			continue
		}
		if strings.Contains(raw, "/") {
			// The textual use-tree parser cannot rule out competing
			// bindings in a tree containing comments.
			return nil
		}
		if strings.ContainsAny(raw, "\n\r\t") {
			raw = strings.Join(strings.Fields(raw), " ")
		}
		for _, binding := range parseRustUseBindings(raw) {
			if binding.local == "_" {
				continue
			}
			if paths == nil {
				paths = make(map[string]string)
			}
			path := strings.TrimPrefix(binding.source, rustAbsoluteImport)
			if prev, ok := paths[binding.local]; ok && prev != path {
				path = "" // retain ambiguity through subsequent imports
			}
			paths[binding.local] = path
		}
	}
	for name, path := range paths {
		if path == "" || path == name {
			delete(paths, name)
		}
	}
	return paths
}

func parseRustUseBindings(raw string) []rustUseBinding {
	bindings := expandRustUseTree("", normalizeRustUsePath(raw))
	seen := make(map[rustUseBinding]struct{}, len(bindings))
	out := bindings[:0]
	for _, binding := range bindings {
		binding.source = normalizeRustUsePath(binding.source)
		binding.local = strings.TrimSpace(binding.local)
		if binding.source == "" || binding.local == "" || binding.local == "*" {
			continue
		}
		if _, duplicate := seen[binding]; duplicate {
			continue
		}
		seen[binding] = struct{}{}
		out = append(out, binding)
	}
	return out
}

func expandRustUseTree(prefix, tree string) []rustUseBinding {
	tree = strings.TrimSpace(tree)
	if tree == "" {
		return nil
	}
	if open := strings.IndexByte(tree, '{'); open >= 0 {
		close := matchingRustUseBrace(tree, open)
		if close < 0 || strings.TrimSpace(tree[close+1:]) != "" {
			return nil
		}
		base := strings.TrimSuffix(strings.TrimSpace(tree[:open]), "::")
		base = joinRustUsePath(prefix, base)
		var out []rustUseBinding
		for _, item := range splitRustUseGroup(tree[open+1 : close]) {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			leaf, alias := splitRustUseAlias(item)
			if leaf == "self" && base != "" {
				if alias == "" {
					alias = rustUseBindingName(base)
				}
				out = append(out, rustUseBinding{source: base, local: alias})
				continue
			}
			out = append(out, expandRustUseTree(base, item)...)
		}
		return out
	}

	leaf, alias := splitRustUseAlias(tree)
	if leaf == "" {
		return nil
	}
	source := joinRustUsePath(prefix, leaf)
	source = strings.TrimSuffix(source, "::self")
	if alias == "" {
		alias = rustUseBindingName(source)
	}
	return []rustUseBinding{{source: source, local: alias}}
}

func splitRustUseAlias(tree string) (string, string) {
	tree = strings.TrimSpace(tree)
	if i := strings.LastIndex(tree, " as "); i >= 0 {
		return strings.TrimSpace(tree[:i]), strings.TrimSpace(tree[i+4:])
	}
	return tree, ""
}

func matchingRustUseBrace(tree string, open int) int {
	depth := 0
	for i := open; i < len(tree); i++ {
		switch tree[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func splitRustUseGroup(group string) []string {
	start, depth := 0, 0
	var out []string
	for i := 0; i < len(group); i++ {
		switch group[i] {
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(group[start:i]))
				start = i + 1
			}
		}
	}
	out = append(out, strings.TrimSpace(group[start:]))
	return out
}

func joinRustUsePath(prefix, suffix string) string {
	prefix = strings.Trim(strings.TrimSpace(prefix), ":")
	suffix = strings.Trim(strings.TrimSpace(suffix), ":")
	switch {
	case prefix == "":
		return suffix
	case suffix == "":
		return prefix
	default:
		return prefix + "::" + suffix
	}
}

func rustUseBindingName(source string) string {
	source = normalizeRustUsePath(source)
	if source == "" {
		return ""
	}
	if i := strings.LastIndex(source, "::"); i >= 0 {
		return strings.TrimSpace(source[i+2:])
	}
	return strings.TrimSpace(source)
}

func rustAliasCrate(file string) string {
	if crate := rustCrateOf(file); crate != "" {
		return crate
	}
	root := rustCrateRootDir(file)
	if root == "." || root == "/" {
		return path.Dir(file)
	}
	return root
}
