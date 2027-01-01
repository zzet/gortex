package resolver

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// resolveRustModuleImports binds Rust `use crate::…` / `use self::…` /
// `use super::…` import edges to the module file they reference, so a
// module-level dependency shows up in get_dependencies. The Rust extractor
// lowers `use crate::foo::bar;` to an `unresolved::import::crate/foo/bar` edge
// (the `::` separators rewritten to `/`); this pass anchors the path —
// `crate` at the target root, `self` at the caller's module directory,
// `super` one directory up per segment — and resolves it longest-prefix-first
// against `foo/bar.rs` | `foo/bar/mod.rs`, dropping trailing segments (the
// imported item or glob) until a module file matches. Refuses on ambiguity
// (both `foo.rs` and `foo/mod.rs` present). Bare paths (external crates or
// unanchored local modules) are left untouched.
//
// Runs inside ResolveRustScopeCalls (the SynthRustScope settle window),
// independent of the call-edge resolution there. Returns the number of import
// edges bound.
func resolveRustModuleImports(g graph.Store) int {
	var cands []*graph.Edge
	for e := range g.EdgesByKind(graph.EdgeImports) {
		if e == nil || !strings.HasPrefix(e.To, "unresolved::import::") {
			continue
		}
		if !strings.HasSuffix(e.From, ".rs") {
			continue
		}
		raw := strings.TrimPrefix(e.To, "unresolved::import::")
		if head, _, ok := strings.Cut(raw, "/"); ok && rustCrateKeyword(head) {
			cands = append(cands, e)
		}
	}
	if len(cands) == 0 {
		return 0
	}

	fileIDs := make(map[string]struct{}, 1024)
	for _, id := range graph.NodeIDsForKinds(g, graph.KindFile) {
		if id != "" {
			fileIDs[id] = struct{}{}
		}
	}

	bound := 0
	var reindexBatch []graph.EdgeReindex
	for _, e := range cands {
		raw := strings.TrimPrefix(e.To, "unresolved::import::")
		oldTo := e.To
		target, _ := RustModuleImportTarget(e.From, raw, func(id string) bool {
			_, ok := fileIDs[id]
			return ok
		})
		if target == "" {
			continue
		}
		bindRustModuleImport(e, raw, target)
		reindexBatch = append(reindexBatch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
		bound++
	}
	if len(reindexBatch) > 0 {
		g.ReindexEdges(reindexBatch)
	}
	return bound
}

// RustModuleImportTarget reports whether the specifier names a path within
// the caller's crate. Such a path must not fall through to a directory with
// the same name as the imported item. The worktree closure uses the same probes.
func RustModuleImportTarget(from, spec string, isFile func(string) bool) (string, bool) {
	if !strings.HasSuffix(from, ".rs") {
		return "", false
	}
	head, _, ok := strings.Cut(spec, "/")
	if !ok || !rustCrateKeyword(head) {
		return "", false
	}
	// A group is one import edge. Only its common prefix names a
	// module; paths inside the braces are not deeper directories.
	spec, _, _ = strings.Cut(spec, "{")
	spec, _ = splitRustUseAlias(spec)
	if spec == head+"/" {
		return "", true
	}
	target := resolveRustUseFile(from, strings.Split(strings.TrimSuffix(spec, "/"), "/"), isFile)
	if target == from {
		return "", true
	}
	return target, true
}

func bindRustModuleImport(e *graph.Edge, spec, target string) {
	if e.Meta == nil {
		e.Meta = map[string]any{}
	}
	if _, exists := e.Meta["rust_use_path"]; !exists {
		e.Meta["rust_use_path"] = normalizeRustUsePath(spec)
	}
	e.Meta["resolved_via"] = "rust_module"
	e.To, e.Origin = target, graph.OriginASTResolved
}

// Look up module files in the directory buckets already built by the import
// pass, without a store query per prefix of every use path.
func (r *Resolver) rustModuleFile(id, repo string) bool {
	files := r.dirIndex[filePathDir(id)]
	i, ok := slices.BinarySearchFunc(files, id, func(file graph.FileNodeIdentity, id string) int {
		return strings.Compare(file.FilePath, id)
	})
	return ok && files[i].RepoPrefix == repo
}

// rustSeparateTarget returns the root directory of a conventional Cargo
// target outside the library. A directory containing main.rs is a target
// of its own, otherwise its modules belong to the targets one level up.
func rustSeparateTarget(file string, isFile func(string) bool) string {
	for _, dir := range []string{"src/bin/", "tests/", "benches/", "examples/"} {
		i := strings.LastIndex("/"+file, "/"+dir)
		if i < 0 || dir != "src/bin/" && strings.Contains("/"+file, "/src/") {
			continue
		}
		root := file[:i+len(dir)-1]
		if folder, _, deep := strings.Cut(file[i+len(dir):], "/"); deep {
			main := root + "/" + folder + "/main.rs"
			if main == file || isFile(main) {
				return root + "/" + folder
			}
		}
		return root
	}
	return ""
}

// RustImportRoot anchors crate-relative paths at the caller's target, both
// during resolution and when looking for importers of a restored module.
// An empty root means the target cannot be established.
func RustImportRoot(file string, isFile func(string) bool) string {
	if root := rustSeparateTarget(file, isFile); root != "" {
		return root
	}
	root := rustCrateRootDir(file)
	// A nested main.rs can be a custom [[bin]] entry point. Without
	// its target path, neither the enclosing src nor the file's own
	// directory is proof of which crate owns this import.
	if path.Base(file) == "main.rs" && path.Dir(file) != root {
		return ""
	}
	return root
}

// resolveRustUseFile resolves a `/`-joined Rust use path (anchored at
// crate/self/super) to a module file ID, or "" when no unique file matches.
func resolveRustUseFile(srcFile string, segs []string, isFile func(id string) bool) string {
	if len(segs) == 0 {
		return ""
	}
	var dir string
	rest := segs
	switch segs[0] {
	case "crate":
		dir = RustImportRoot(srcFile, isFile)
		if dir == "" {
			return ""
		}
		rest = segs[1:]
	case "self":
		dir = rustCallModule{file: srcFile}.dir()
		rest = segs[1:]
	case "super":
		dir = rustCallModule{file: srcFile}.dir()
		root := RustImportRoot(srcFile, isFile)
		for len(rest) > 0 && rest[0] == "super" {
			if root == "" || dir == root || dir == "." || dir == "/" {
				return ""
			}
			dir = path.Dir(dir)
			rest = rest[1:]
		}
	default:
		return ""
	}
	// Longest-prefix-first: try the full module path, then drop the trailing
	// segment (the imported item / glob) until a module file matches.
	for n := len(rest); n >= 1; n-- {
		stem := path.Join(append([]string{dir}, rest[:n]...)...)
		var matches []string
		for _, cand := range []string{stem + ".rs", stem + "/mod.rs"} {
			if isFile(cand) {
				matches = append(matches, cand)
			}
		}
		if len(matches) == 1 {
			return matches[0]
		}
		if len(matches) > 1 {
			return "" // ambiguous module file (foo.rs vs foo/mod.rs)
		}
	}
	// `use crate::*` / `use self::*` — the module's own directory file.
	if len(rest) == 0 {
		for _, cand := range []string{path.Clean(dir) + ".rs", path.Join(dir, "mod.rs")} {
			if isFile(cand) {
				return cand
			}
		}
	}
	return ""
}

// rustCrateRootDir returns the crate src root for a Rust file — the nearest
// ancestor directory named `src`, or the file's own directory for a flat crate.
func rustCrateRootDir(srcFile string) string {
	dir := path.Dir(srcFile)
	for d := dir; d != "." && d != "/" && d != ""; d = path.Dir(d) {
		if path.Base(d) == "src" {
			return d
		}
	}
	return dir
}
