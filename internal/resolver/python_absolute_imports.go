package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Python absolute imports reach resolveExtern as a dotted module path:
//
//	import a.b as m; m.f()        → extern::a.b::f
//	from a import b; b.f()        → extern::a.b::f
//	from a.b import f; f()        → extern::a.b.f::f
//	from a.b import f as g; g()   → extern::a.b.f::g
//
// resolveExtern's directory match is Go-shaped (the import path names the
// candidate's directory) and never lines up with a dotted Python module,
// so every call through an absolute import of a first-party module used to
// fall through to a `dep::` stub — invisible to get_callers, dead-code and
// test-coverage analysis. resolvePythonModuleExtern lands those calls on the
// module-level function or class the import names.

const maxPythonReexportHops = 8

// isPythonSourcePath reports whether path is a Python source or stub file.
func isPythonSourcePath(path string) bool {
	return strings.HasSuffix(path, ".py") || strings.HasSuffix(path, ".pyi")
}

// isPythonOverloadNode reports whether n was marked as a `@overload` stub by
// the Python extractor.
func isPythonOverloadNode(n *graph.Node) bool {
	if n == nil || n.Meta == nil {
		return false
	}
	v, _ := n.Meta["py_overload"].(bool)
	return v
}

// pythonObjectReceiverCall reports whether e is a Python attribute call the
// extractor marked as made on an object rather than a module
// (py_object_receiver). Such a call can only reach a method, or a callable
// attribute no static pass can see, never a module-level function: the
// name-only fallbacks of both resolvers use it to keep `d.get()` off a free
// `get`. Unmarked edges (module-qualified calls, synthesized placeholders such
// as Celery's) keep the existing fallbacks.
func pythonObjectReceiverCall(e *graph.Edge) bool {
	v, _ := e.Meta["py_object_receiver"].(bool)
	return v
}

// isDottedPythonModule reports whether importPath is shaped like a Python
// module path (dotted identifiers, no slashes).
func isDottedPythonModule(importPath string) bool {
	return importPath != "" && !strings.ContainsAny(importPath, "/:\\")
}

// pythonImportedName returns the attribute a `from a.b import f` binding
// names — the last segment of the dotted import path — or "" when the path
// has a single segment.
func pythonImportedName(importPath string) string {
	if i := strings.LastIndex(importPath, "."); i > 0 && i < len(importPath)-1 {
		return importPath[i+1:]
	}
	return ""
}

// pythonModuleFileMatches reports whether filePath is the source file of the
// dotted module: `a/b.py`, `a/b.pyi` or `a/b/__init__.py`, either at the path
// root or below a source root / repo prefix (`src/a/b.py`, `repo/src/a/b.py`).
func pythonModuleFileMatches(filePath, module string) bool {
	if filePath == "" || module == "" {
		return false
	}
	stem := strings.ReplaceAll(module, ".", "/")
	for _, suffix := range []string{".py", ".pyi", "/__init__.py", "/__init__.pyi"} {
		want := stem + suffix
		if filePath == want || strings.HasSuffix(filePath, "/"+want) {
			return true
		}
	}
	return false
}

// pythonFromImportModule returns the module a Python per-name import edge
// (`from a.b import f` → EdgeImports to `extern::a.b.f::f`) imports from,
// so a third-party name no pass can bind to a definition still lands on its
// module. resolveExtern leaves a first-party one unresolved instead
// (pythonModuleInRepo).
func pythonFromImportModule(e *graph.Edge, importPath, symbol string) (string, bool) {
	if e.Kind != graph.EdgeImports || !isPythonSourcePath(e.FilePath) || !isDottedPythonModule(importPath) {
		return "", false
	}
	module, ok := strings.CutSuffix(importPath, "."+symbol)
	if !ok || module == "" {
		return "", false
	}
	return module, true
}

// pythonModuleInRepo reports whether the top-level package or module of a
// Python import's dotted module path is in the caller's repository: a
// directory of that name holding Python files, or a `<top>.py` / `<top>.pyi`
// beside the caller or in one of its parent directories (a sibling script
// imported by its bare name). It reads the directory index resolveImport
// builds for the statement-level edge of the same import, so it adds no
// scan. Without that index it answers true: a first-party name left
// unresolved costs less than one recorded as a pypi package.
func (r *Resolver) pythonModuleInRepo(e *graph.Edge, module string) bool {
	top, _, _ := strings.Cut(module, ".")
	if top == "" || !r.ensurePendingDirIndex() {
		return true
	}
	callerRepo := r.callerRepoPrefix(e)
	sameRepo := func(f graph.FileNodeIdentity) bool {
		return callerRepo == "" || f.RepoPrefix == callerRepo
	}
	for _, files := range [][]graph.FileNodeIdentity{r.dirIndex[top], r.lastDirIndex[top]} {
		for _, f := range files {
			if sameRepo(f) && isPythonSourcePath(f.FilePath) {
				return true
			}
		}
	}
	for dir := filePathDir(e.FilePath); ; dir = filePathDir(dir) {
		for _, f := range r.dirIndex[dir] {
			if !sameRepo(f) {
				continue
			}
			if base := path.Base(f.FilePath); base == top+".py" || base == top+".pyi" {
				return true
			}
		}
		if dir == "." || dir == "/" || dir == "" {
			return false
		}
	}
}

// matchPythonModuleNode picks the unique module-level function or class from
// candidates whose FilePath satisfies matchFile, preferring the caller's own
// repository over another checkout. When multiple candidates live in the same
// file and only one is not marked `@overload`, that implementation wins.
func matchPythonModuleNode(candidates []*graph.Node, matchFile func(string) bool, callerRepo string) *graph.Node {
	var local, foreign []*graph.Node
	for _, c := range candidates {
		if c.Kind != graph.KindFunction && c.Kind != graph.KindType {
			continue
		}
		if !matchFile(c.FilePath) {
			continue
		}
		if c.RepoPrefix == callerRepo {
			local = append(local, c)
		} else {
			foreign = append(foreign, c)
		}
	}
	matched := local
	if len(matched) == 0 {
		matched = foreign
	}
	if len(matched) == 0 {
		return nil
	}
	if len(matched) == 1 {
		if isPythonOverloadNode(matched[0]) {
			return nil
		}
		return matched[0]
	}
	// Multiple definitions in the same file: resolve PEP 484 @overload stubs
	// to the single implementation with a body, while keeping cross-file or
	// multi-implementation ambiguity untouched.
	firstFile, firstRepo := matched[0].FilePath, matched[0].RepoPrefix
	var impl *graph.Node
	for _, c := range matched {
		if c.FilePath != firstFile || c.RepoPrefix != firstRepo {
			return nil
		}
		if isPythonOverloadNode(c) {
			continue
		}
		if impl != nil {
			return nil
		}
		impl = c
	}
	return impl
}

// pythonModuleFiles returns the indexed Python file IDs matching module using
// the pass-scoped directory index, preferring the caller's repository.
func (r *Resolver) pythonModuleFiles(e *graph.Edge, module, callerRepo string) []string {
	if module == "" || !r.ensurePendingDirIndex() {
		return nil
	}
	var buckets [][]graph.FileNodeIdentity
	last := module
	parent := ""
	if i := strings.LastIndex(module, "."); i > 0 {
		last = module[i+1:]
		parent = module[:i]
		if j := strings.LastIndex(parent, "."); j >= 0 {
			parent = parent[j+1:]
		}
	}
	buckets = append(buckets, r.dirIndex[last], r.lastDirIndex[last])
	if parent != "" {
		buckets = append(buckets, r.dirIndex[parent], r.lastDirIndex[parent])
	} else {
		for dir := filePathDir(e.FilePath); ; dir = filePathDir(dir) {
			buckets = append(buckets, r.dirIndex[dir])
			if dir == "." || dir == "/" || dir == "" {
				break
			}
		}
	}
	var local, foreign []string
	seen := map[string]struct{}{}
	for _, files := range buckets {
		for _, f := range files {
			if !isPythonSourcePath(f.FilePath) || !pythonModuleFileMatches(f.FilePath, module) {
				continue
			}
			if _, dup := seen[f.ID]; dup {
				continue
			}
			seen[f.ID] = struct{}{}
			if f.RepoPrefix == callerRepo {
				local = append(local, f.ID)
			} else {
				foreign = append(foreign, f.ID)
			}
		}
	}
	if len(local) > 0 {
		return local
	}
	return foreign
}

// pythonFileByStem resolves a project-rooted Python relative-import stem
// (`src/flask/helpers`) to its indexed file ID via the directory index. In
// multi-repo mode `applyRepoPrefix` leaves `unresolved::pyrel::` stems
// unprefixed while file nodes carry `<repo>/`, so both forms are probed.
func (r *Resolver) pythonFileByStem(stem, callerRepo string) string {
	if stem == "" || !r.ensurePendingDirIndex() {
		return ""
	}
	stems := []string{stem}
	if callerRepo != "" && !strings.HasPrefix(stem, callerRepo+"/") {
		stems = []string{callerRepo + "/" + stem, stem}
	}
	for _, s := range stems {
		parentDir := filePathDir(s)
		var buckets [][]graph.FileNodeIdentity
		if parentDir != "" {
			buckets = append(buckets, r.dirIndex[parentDir])
		}
		buckets = append(buckets, r.dirIndex[s])
		wantExact := map[string]bool{
			s + ".py":           true,
			s + ".pyi":          true,
			s + "/__init__.py":  true,
			s + "/__init__.pyi": true,
		}
		var match, foreign string
		for _, files := range buckets {
			for _, f := range files {
				if !wantExact[f.FilePath] {
					continue
				}
				if f.RepoPrefix == callerRepo {
					if match == "" || match == f.ID {
						match = f.ID
					} else {
						return ""
					}
				} else if foreign == "" || foreign == f.ID {
					foreign = f.ID
				}
			}
		}
		if match != "" {
			return match
		}
		if foreign != "" {
			return foreign
		}
	}
	return ""
}

func pyBindingLookup(meta map[string]any, exportedName string) (string, bool) {
	if meta == nil {
		return "", false
	}
	switch bindings := meta["py_bindings"].(type) {
	case map[string]any:
		if orig, ok := bindings[exportedName].(string); ok && orig != "" {
			return orig, true
		}
	case map[string]string:
		if orig, ok := bindings[exportedName]; ok && orig != "" {
			return orig, true
		}
	}
	return "", false
}

func pyRelativeImportTargetFile(r *Resolver, imp *graph.Edge, callerRepo string) string {
	if strings.HasPrefix(imp.To, "unresolved::pyrel::") {
		return r.pythonFileByStem(strings.TrimPrefix(imp.To, "unresolved::pyrel::"), callerRepo)
	}
	if isPythonSourcePath(imp.To) {
		return imp.To
	}
	return ""
}

// resolvePythonReexport follows Python re-exports (relative `from .mod import
// x [as y]`, wildcard `from .mod import *`, and absolute `from pkg.mod import
// x [as y]`) starting from the indexed file of module until it reaches a
// unique function or class definition, bounded by maxPythonReexportHops.
func (r *Resolver) resolvePythonReexport(e *graph.Edge, module, name, callerRepo string) *graph.Node {
	type hop struct {
		file  string
		name  string
		depth int
	}
	var queue []hop
	modFiles := r.pythonModuleFiles(e, module, callerRepo)
	if len(modFiles) == 1 {
		queue = append(queue, hop{file: modFiles[0], name: name, depth: 0})
	} else if len(modFiles) == 0 {
		// Re-exported submodule alias (`from . import json as j` in pkg/__init__.py,
		// then `pkg.j.dumps()`).
		if i := strings.LastIndex(module, "."); i > 0 {
			parentMod, subAlias := module[:i], module[i+1:]
			if parentFiles := r.pythonModuleFiles(e, parentMod, callerRepo); len(parentFiles) == 1 {
				for _, imp := range r.callerOutEdges(parentFiles[0]) {
					if imp == nil || imp.Kind != graph.EdgeImports {
						continue
					}
					if imp.Alias != subAlias {
						continue
					}
					if tf := pyRelativeImportTargetFile(r, imp, callerRepo); tf != "" {
						candidates, err := r.cachedFindExternNodesByName(name, e)
						if err == nil {
							if found := matchPythonModuleNode(candidates, func(fp string) bool { return fp == tf }, callerRepo); found != nil {
								return found
							}
						}
						queue = append(queue, hop{file: tf, name: name, depth: 1})
					}
				}
			}
		}
	}
	if len(queue) == 0 {
		return nil
	}

	type visitKey struct{ file, name string }
	visited := map[visitKey]struct{}{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth >= maxPythonReexportHops {
			continue
		}
		vk := visitKey{file: cur.file, name: cur.name}
		if _, seen := visited[vk]; seen {
			continue
		}
		visited[vk] = struct{}{}

		var wildcardMatch *graph.Node
		wildcardAmbiguous := false
		for _, imp := range r.callerOutEdges(cur.file) {
			if imp == nil || imp.Kind != graph.EdgeImports {
				continue
			}
			// 1. Relative `from .mod import orig [as alias]`.
			if origName, ok := pyBindingLookup(imp.Meta, cur.name); ok {
				tf := pyRelativeImportTargetFile(r, imp, callerRepo)
				if tf == "" {
					continue
				}
				candidates, err := r.cachedFindExternNodesByName(origName, e)
				if err == nil {
					if found := matchPythonModuleNode(candidates, func(fp string) bool { return fp == tf }, callerRepo); found != nil {
						return found
					}
				}
				queue = append(queue, hop{file: tf, name: origName, depth: cur.depth + 1})
				continue
			}
			// 2. Relative wildcard `from .mod import *`.
			if w, _ := imp.Meta["py_wildcard"].(bool); w {
				tf := pyRelativeImportTargetFile(r, imp, callerRepo)
				if tf == "" {
					continue
				}
				candidates, err := r.cachedFindExternNodesByName(cur.name, e)
				if err == nil {
					if found := matchPythonModuleNode(candidates, func(fp string) bool { return fp == tf }, callerRepo); found != nil {
						if wildcardMatch == nil {
							wildcardMatch = found
						} else if wildcardMatch.ID != found.ID {
							wildcardAmbiguous = true
						}
						continue
					}
				}
				queue = append(queue, hop{file: tf, name: cur.name, depth: cur.depth + 1})
				continue
			}
			// 3. Absolute per-name import (`from pkg.mod import orig [as alias]`),
			// either still unresolved or already resolved to its definition node.
			if strings.HasPrefix(imp.To, "unresolved::extern::") {
				spec := strings.TrimPrefix(imp.To, "unresolved::extern::")
				sep := strings.LastIndex(spec, "::")
				if sep <= 0 {
					continue
				}
				impPath, origName := spec[:sep], spec[sep+2:]
				boundName := origName
				if imp.Alias != "" {
					boundName = imp.Alias
				}
				if boundName != cur.name {
					continue
				}
				targetMod, ok := strings.CutSuffix(impPath, "."+origName)
				if !ok || targetMod == "" {
					continue
				}
				candidates, err := r.cachedFindExternNodesByName(origName, e)
				if err == nil {
					if found := matchPythonModuleNode(candidates, func(fp string) bool { return pythonModuleFileMatches(fp, targetMod) }, callerRepo); found != nil {
						return found
					}
				}
				if tFiles := r.pythonModuleFiles(e, targetMod, callerRepo); len(tFiles) == 1 {
					queue = append(queue, hop{file: tFiles[0], name: origName, depth: cur.depth + 1})
				}
				continue
			}
			if !strings.HasPrefix(imp.To, "unresolved::") && !strings.HasPrefix(imp.To, "external::") && strings.Contains(imp.To, "::") {
				targetNode := r.cachedGetNode(imp.To)
				if targetNode == nil || (targetNode.Kind != graph.KindFunction && targetNode.Kind != graph.KindType) {
					continue
				}
				boundName := targetNode.Name
				if imp.Alias != "" {
					boundName = imp.Alias
				}
				if boundName == cur.name {
					return targetNode
				}
			}
		}
		if wildcardMatch != nil && !wildcardAmbiguous {
			return wildcardMatch
		}
	}
	return nil
}

// resolvePythonModuleExtern resolves a Python caller's extern edge onto the
// module-level function or class it imports. It tries the two readings of a
// dotted import path in turn — the symbol defined in the module importPath
// names (`m.f()`), then the path's last segment defined in its parent module
// (`from a.b import f [as g]`) — following same-repo re-exports when the
// imported module only passes the name on, and resolving only on a unique
// match (with `@overload` stubs yielding to the function with a body). Methods
// never match: an import binds module attributes, not class members.
func (r *Resolver) resolvePythonModuleExtern(e *graph.Edge, importPath, symbol, callerRepo string, stats *ResolveStats) bool {
	if !isPythonSourcePath(e.FilePath) || !isDottedPythonModule(importPath) {
		return false
	}
	type reading struct{ module, name string }
	readings := []reading{{importPath, symbol}}
	if name := pythonImportedName(importPath); name != "" {
		readings = append(readings, reading{importPath[:len(importPath)-len(name)-1], name})
	}
	for _, rd := range readings {
		candidates, err := r.cachedFindExternNodesByName(rd.name, e)
		if err != nil {
			return false
		}
		match := matchPythonModuleNode(candidates, func(fp string) bool {
			return pythonModuleFileMatches(fp, rd.module)
		}, callerRepo)
		if match == nil {
			continue
		}
		e.To = match.ID
		if callerRepo != "" && match.RepoPrefix != "" && match.RepoPrefix != callerRepo {
			e.CrossRepo = true
		}
		stats.Resolved++
		return true
	}
	if !r.ensurePendingDirIndex() {
		return false
	}
	for _, rd := range readings {
		match := r.resolvePythonReexport(e, rd.module, rd.name, callerRepo)
		if match == nil {
			continue
		}
		e.To = match.ID
		if callerRepo != "" && match.RepoPrefix != "" && match.RepoPrefix != callerRepo {
			e.CrossRepo = true
		}
		stats.Resolved++
		return true
	}
	return false
}
