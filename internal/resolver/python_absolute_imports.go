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

// isPythonSourcePath reports whether path is a Python source or stub file.
func isPythonSourcePath(path string) bool {
	return strings.HasSuffix(path, ".py") || strings.HasSuffix(path, ".pyi")
}

// pythonModuleKey names the module a Python file belongs to: a stub
// (state.pyi) and its implementation (state.py) are one module.
func pythonModuleKey(path string) string {
	if stem, ok := strings.CutSuffix(path, ".pyi"); ok {
		return stem
	}
	return strings.TrimSuffix(path, ".py")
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

// pythonBuiltinReceiverCall reports whether e is a Python call on a value of a
// built-in type (`options.get()` with `options: dict`). No method or function
// of a project can be its target, however well the name fits.
func pythonBuiltinReceiverCall(e *graph.Edge) bool {
	v, _ := e.Meta["receiver_builtin"].(string)
	return v != "" && pythonObjectReceiverCall(e)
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

// pythonCallModuleInRepo reports whether an unresolved Python call names a
// module indexed under an import root of the caller's repository ("" or "src").
// Unlike pythonModuleInRepo (used for per-name import edges), it never matches
// arbitrary directories, non-package folders, sibling files beside the caller,
// or standard-library top-level names — so `logging.getLogger()` beside
// `src/flask/logging.py`, `json.dumps()` in a repo with `json/`, and
// `flask.Flask()` in a repo with `integrations/flask.py` keep their outside
// targets.
func (r *Resolver) pythonCallModuleInRepo(e *graph.Edge, importPath, callerRepo string) bool {
	if e.Kind != graph.EdgeCalls || !isPythonSourcePath(e.FilePath) || !isDottedPythonModule(importPath) {
		return false
	}
	if _, firstParty := r.resolvePythonDottedImport(importPath, callerRepo); firstParty {
		return true
	}
	// `from mod import name; name()` carries `importPath == "mod.name"`. When
	// `mod` is a single-file module (`mod.py` or `src/mod.py`) rather than a
	// package directory with `__init__.py`, check the parent module `mod`.
	if name := pythonImportedName(importPath); name != "" {
		parent := importPath[:len(importPath)-len(name)-1]
		if _, firstParty := r.resolvePythonDottedImport(parent, callerRepo); firstParty {
			return true
		}
	}
	return false
}

// pythonFirstPartyImportMeta marks the external stub of a Python statement-level
// import whose module is in the caller's repository but no single file
// defines (resolvePythonDottedImport), so module attribution leaves it off
// pypi.
const pythonFirstPartyImportMeta = "py_first_party_import"

type pythonDottedImportResult struct {
	to         string
	firstParty bool
}

// resolvePythonDottedImport binds the statement-level import edge of a dotted
// Python module (`import a.b`, `from a.b import f`) to the module's file in
// the caller's repository: `a/b/__init__.py` or `a/b.py`, preferred in that
// order, each over its `.pyi` stub. Only the repository root and a `src/`
// folder that is not itself a package count as import roots, the root first,
// so every folder the module may live in is known and each lookup is an exact
// directory key. A folder named like a third-party or stdlib package elsewhere
// (`examples/flask/`, `tests/fixtures/requests/`, `app/http/` in package
// `app`) is never taken for it.
//
// When no file matches but a folder on the module's path (`a`, `a/b`) is a
// package under an import root, firstParty reports it: a missing submodule of
// a local package. The caller then marks the edge's external stub
// (pythonFirstPartyImportMeta), so module attribution doesn't record a local
// package as a pypi dependency. A folder without an `__init__.py` doesn't
// count, as Python takes an installed package before it (`flask/app.py` with
// examples for flask). A standard-library top-level name, a relative or
// slash-shaped path, and a call without the directory index return neither.
func (r *Resolver) resolvePythonDottedImport(module, callerRepo string) (to string, firstParty bool) {
	if strings.HasPrefix(module, ".") || !isDottedPythonModule(module) || !r.ensurePendingDirIndex() {
		return "", false
	}
	top, _, _ := strings.Cut(module, ".")
	if top == "" || isPythonStdlibTop(top) {
		return "", false
	}
	memo := r.pythonDottedMemo
	key := callerRepo + "\x00" + module
	if memo != nil {
		if v, ok := memo.Load(key); ok {
			res := v.(pythonDottedImportResult)
			return res.to, res.firstParty
		}
	}
	stem := strings.ReplaceAll(module, ".", "/")
	for _, root := range []string{"", "src"} {
		file, local := r.pythonModuleFileAt(root, stem, callerRepo)
		if file == "" && !local {
			continue
		}
		if root == "src" && r.pythonDirIsPackage("src", callerRepo) {
			break // src/ is a package itself, not an import root
		}
		if file != "" {
			if memo != nil {
				memo.Store(key, pythonDottedImportResult{to: file, firstParty: true})
			}
			return file, true
		}
		firstParty = true
	}
	if memo != nil {
		memo.Store(key, pythonDottedImportResult{firstParty: firstParty})
	}
	return "", firstParty
}

// pythonModuleFileAt returns the file of module stem `a/b` under the
// repo-relative import root (`""` or `src`): `a/b/__init__.py`, `a/b.py`,
// `a/b/__init__.pyi`, `a/b.pyi`, in Python's order. With none, local reports
// whether a folder on the module's path (`a/b`, `a`) is a package.
func (r *Resolver) pythonModuleFileAt(root, stem, callerRepo string) (file string, local bool) {
	bestRank := 0
	consider := func(dir, name string, rankPy, rankPyi int) {
		for _, f := range r.dirIndex[pythonDirKey(dir, callerRepo)] {
			rank := -1
			switch path.Base(f.FilePath) {
			case name + ".py":
				rank = rankPy
			case name + ".pyi":
				rank = rankPyi
			}
			if rank >= 0 && (file == "" || rank < bestRank) {
				file, bestRank = f.ID, rank
			}
		}
	}
	consider(path.Join(root, stem), "__init__", 0, 2)
	consider(path.Join(root, path.Dir(stem)), path.Base(stem), 1, 3)
	if file != "" {
		return file, true
	}
	for dir := stem; dir != "."; dir = path.Dir(dir) {
		if r.pythonDirIsPackage(path.Join(root, dir), callerRepo) {
			return "", true
		}
	}
	return "", false
}

// pythonDirIsPackage reports whether the repo-relative folder dir holds an
// `__init__.py` or `__init__.pyi`.
func (r *Resolver) pythonDirIsPackage(dir, callerRepo string) bool {
	for _, f := range r.dirIndex[pythonDirKey(dir, callerRepo)] {
		if base := path.Base(f.FilePath); base == "__init__.py" || base == "__init__.pyi" {
			return true
		}
	}
	return false
}

// pythonDirKey is the directory-index key of the repo-relative folder dir.
func pythonDirKey(dir, callerRepo string) string {
	if callerRepo == "" {
		return dir
	}
	if dir == "" || dir == "." {
		return callerRepo
	}
	return callerRepo + "/" + dir
}

// nestedInNamesake reports whether c is defined inside another node of the same
// name, like the inner function of a decorator. An import never reaches it.
func nestedInNamesake(c *graph.Node, namesakes []*graph.Node) bool {
	for _, n := range namesakes {
		if n.FilePath == c.FilePath && n.StartLine < c.StartLine && c.EndLine <= n.EndLine {
			return true
		}
	}
	return false
}

// matchPythonModuleNode picks the unique module-level function or class from
// candidates whose FilePath satisfies matchFile, preferring the caller's own
// repository over another checkout. When multiple candidates live in the same
// file and only one is not marked `@overload`, that implementation body wins.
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
		if isPythonOverloadNode(c) || nestedInNamesake(c, matched) {
			continue
		}
		if impl != nil {
			return nil
		}
		impl = c
	}
	return impl
}

// resolvePythonModuleExtern resolves a Python caller's extern edge onto the
// module-level function or class it imports. It tries the two readings of a
// dotted import path in turn — the symbol defined in the module importPath
// names (`m.f()`), then the path's last segment defined in its parent module
// (`from a.b import f [as g]`) — and resolves only on a unique match (with
// `@overload` stubs yielding to the function with a body). Methods never
// match: an import binds module attributes, not class members.
func (r *Resolver) resolvePythonModuleExtern(e *graph.Edge, importPath, symbol, callerRepo string, stats *ResolveStats) bool {
	if !isPythonSourcePath(e.FilePath) {
		return false
	}
	if stem, ok := strings.CutPrefix(importPath, graph.PyRelativeReexportSource); ok {
		// A relative call names one exact module. On a miss, keep it
		// pending instead of guessing another sibling or a dependency.
		if callerRepo != "" {
			stem = callerRepo + "/" + stem
		}
		candidates, err := r.cachedFindExternNodesByName(symbol, e)
		if err != nil {
			stats.Unresolved++
			return true
		}
		match := matchPythonModuleNode(candidates, func(fp string) bool {
			return fp == stem+".py" || fp == stem+"/__init__.py"
		}, callerRepo)
		if match == nil {
			if inits := r.pythonInitsAtStem(stem); len(inits) != 0 {
				match = r.pythonReexportedNode(e, inits, symbol, callerRepo)
			} else if e.Meta["py_import_attr"] == true && r.cachedGetNode(stem+".py") == nil {
				// With no submodule or package, `from . import Config`
				// can name a class declared in the parent __init__.py.
				dir, name := path.Split(stem)
				if m := r.cachedGetNode(dir + "__init__.py::" + name + "." + symbol); m != nil && m.Kind == graph.KindMethod {
					match = m
				}
			}
		}
		if match == nil {
			stats.Unresolved++
		} else {
			r.bindPythonModuleExtern(e, match, callerRepo, stats)
			// The import names the module, so the link is no guess.
			stampLocalFunctionPick(e, 1)
		}
		return true
	}
	if !isDottedPythonModule(importPath) {
		return false
	}
	if attrPath, _ := e.Meta["py_attr_path"].(string); attrPath != "" {
		if !isDottedPythonModule(attrPath) {
			return false
		}
		subMod := importPath + "." + attrPath
		// Only try the submodule reading for the exact subMod path (skipping
		// the `from a.b import f` reading so `pkg.Cls.method()` never binds
		// to class Cls and outside chains like `datetime.datetime.now()` keep
		// their original classification). Prefer a module under the
		// repository's import roots ("" or "src"); on a miss (for example a
		// package below `lib/`), fall back to pythonModuleFileMatches for
		// subMod, and finally check for a class nested inside a class of
		// importPath (e.g. `nodes.Collector.CollectError`).
		candidates, err := r.cachedFindExternNodesByName(symbol, e)
		if err != nil {
			return false
		}
		file, firstParty := r.resolvePythonDottedImport(subMod, callerRepo)
		if file != "" {
			if match := matchPythonModuleNode(candidates, func(fp string) bool {
				return fp == file
			}, callerRepo); match != nil {
				r.bindPythonModuleExtern(e, match, callerRepo, stats)
				return true
			}
			if path.Base(file) == "__init__.py" {
				if initNode := r.cachedGetNode(file); initNode != nil {
					if match := r.pythonReexportedNode(e, []*graph.Node{initNode}, symbol, callerRepo); match != nil {
						r.bindPythonModuleExtern(e, match, callerRepo, stats)
						return true
					}
				}
			}
			return false
		}
		top, _, _ := strings.Cut(importPath, ".")
		if isPythonStdlibTop(top) {
			return false
		}
		if !firstParty {
			if match := matchPythonModuleNode(candidates, func(fp string) bool {
				return pythonModuleFileMatches(fp, subMod)
			}, callerRepo); match != nil {
				r.bindPythonModuleExtern(e, match, callerRepo, stats)
				return true
			}
			if inits := r.pythonPackageInits(subMod, callerRepo); len(inits) > 0 {
				if match := r.pythonReexportedNode(e, inits, symbol, callerRepo); match != nil {
					r.bindPythonModuleExtern(e, match, callerRepo, stats)
					return true
				}
			}
		}
		if match := r.matchPythonNestedClass(candidates, importPath, attrPath, callerRepo); match != nil {
			r.bindPythonModuleExtern(e, match, callerRepo, stats)
			return true
		}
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
		r.bindPythonModuleExtern(e, match, callerRepo, stats)
		return true
	}
	// No reading names a definition in its module: the module may be a
	// package whose __init__ re-exports the name (#3046). The path doesn't
	// say whether it came from a from-import (`from a.b import f [as g]`,
	// path a.b.f) or a qualified call (`a.b.f()`, path a.b), so both
	// readings are tried. When the name is the path's last segment, the
	// from-import reading goes first: Python reads attribute f of package
	// a.b before it tries a submodule a.b.f. The definition readings above
	// keep their original order on purpose; changing it is out of scope.
	if len(readings) == 2 && readings[1].name == symbol {
		readings[0], readings[1] = readings[1], readings[0]
	}
	for _, rd := range readings {
		inits := r.pythonPackageInits(rd.module, callerRepo)
		if match := r.pythonReexportedNode(e, inits, rd.name, callerRepo); match != nil {
			r.bindPythonModuleExtern(e, match, callerRepo, stats)
			return true
		}
	}
	return false
}

// matchPythonNestedClass matches a unique KindType candidate in importPath
// enclosed inside a KindType named attrPath (for example
// `nodes.Collector.CollectError` in pytest), without ever matching methods or
// top-level functions.
func (r *Resolver) matchPythonNestedClass(candidates []*graph.Node, importPath, attrPath, callerRepo string) *graph.Node {
	if attrPath == "" || strings.Contains(attrPath, ".") {
		return nil
	}
	var nested []*graph.Node
	for _, c := range candidates {
		if c == nil || c.Kind != graph.KindType || !pythonModuleFileMatches(c.FilePath, importPath) {
			continue
		}
		outer := r.cachedGetNode(c.FilePath + "::" + attrPath)
		if outer == nil || outer.Kind != graph.KindType {
			continue
		}
		if outer.StartLine < c.StartLine && c.EndLine <= outer.EndLine {
			nested = append(nested, c)
		}
	}
	if len(nested) == 0 {
		return nil
	}
	return matchPythonModuleNode(nested, func(string) bool { return true }, callerRepo)
}

func (r *Resolver) bindPythonModuleExtern(e *graph.Edge, match *graph.Node, callerRepo string, stats *ResolveStats) {
	e.To = match.ID
	if callerRepo != "" && match.RepoPrefix != "" && match.RepoPrefix != callerRepo {
		e.CrossRepo = true
	}
	stats.Resolved++
}

// pythonReexportMaxDepth bounds how many packages a re-export is followed
// through (`pkg/__init__.py` → `pkg/sub/__init__.py` → definition is two).
const pythonReexportMaxDepth = 8

// pythonReexportedNode follows the re-exports a package's __init__ module
// recorded at extraction (graph.PyReexportsMeta) from `<module>.<name>` to the
// module-level function or class they bind, through further packages up to
// pythonReexportMaxDepth. It binds only on one definition: packages that
// match the module but disagree, or a source module with several candidates,
// give nil, as does a name no package re-exports.
func (r *Resolver) pythonReexportedNode(e *graph.Edge, inits []*graph.Node, name, callerRepo string) *graph.Node {
	seen := map[string]bool{}
	for depth := 0; depth < pythonReexportMaxDepth && len(inits) > 0; depth++ {
		source, orig := "", ""
		var from *graph.Node
		for _, init := range inits {
			reexports, _ := init.Meta[graph.PyReexportsMeta].(map[string]any)
			if _, star := reexports[graph.PyReexportStar]; star && len(inits) > 1 {
				// A star import may bind the name too, so a package that
				// doesn't record it may still have it: the match isn't unique.
				return nil
			}
			v, _ := reexports[name].(string)
			src, o, ok := strings.Cut(v, "#")
			if !ok || src == "" || o == "" {
				continue
			}
			if source != "" && (src != source || o != orig) {
				return nil // packages matching the module disagree
			}
			source, orig, from = src, o, init
		}
		if from == nil {
			return nil
		}
		key := from.ID + "#" + name
		if seen[key] {
			return nil
		}
		seen[key] = true

		candidates, err := r.cachedFindExternNodesByName(orig, e)
		if err != nil {
			return nil
		}
		if stem, ok := strings.CutPrefix(source, graph.PyRelativeReexportSource); ok {
			if from.RepoPrefix != "" {
				stem = from.RepoPrefix + "/" + stem
			}
			if match := matchPythonModuleNode(candidates, func(fp string) bool {
				return fp == stem+".py" || fp == stem+"/__init__.py"
			}, callerRepo); match != nil {
				return match
			}
			inits = r.pythonInitsAtStem(stem)
		} else {
			if match := matchPythonModuleNode(candidates, func(fp string) bool {
				return pythonModuleFileMatches(fp, source)
			}, callerRepo); match != nil {
				return match
			}
			inits = r.pythonPackageInits(source, from.RepoPrefix)
		}
		name = orig
	}
	return nil
}

// pythonPackageInits returns the __init__.py file nodes of the dotted
// package module in repo (any repository when repo is ""), from the
// directory index resolveImport builds. Answers are memoized for as long as
// that index lives (pythonInitMemo), so a pass reads each package's
// __init__ node once however many calls miss into it.
func (r *Resolver) pythonPackageInits(module, repo string) []*graph.Node {
	if module == "" || !r.ensurePendingDirIndex() {
		return nil
	}
	memo := r.pythonInitMemo
	key := "pkg\x00" + repo + "\x00" + module
	if memo != nil {
		if v, ok := memo.Load(key); ok {
			return v.([]*graph.Node)
		}
	}
	last := module
	if i := strings.LastIndex(module, "."); i >= 0 {
		last = module[i+1:]
	}
	var out []*graph.Node
	for _, files := range [][]graph.FileNodeIdentity{r.dirIndex[last], r.lastDirIndex[last]} {
		for _, f := range files {
			if repo != "" && f.RepoPrefix != repo {
				continue
			}
			if path.Base(f.FilePath) != "__init__.py" {
				continue
			}
			if !pythonModuleFileMatches(f.FilePath, module) {
				continue
			}
			if n := r.cachedGetNode(f.ID); n != nil {
				out = append(out, n)
			}
		}
	}
	if memo != nil {
		memo.Store(key, out)
	}
	return out
}

// pythonInitsAtStem returns the __init__.py file node of the package at a
// file-path stem.
func (r *Resolver) pythonInitsAtStem(stem string) []*graph.Node {
	memo := r.pythonInitMemo
	key := "stem\x00" + stem
	if memo != nil {
		if v, ok := memo.Load(key); ok {
			return v.([]*graph.Node)
		}
	}
	var out []*graph.Node
	if n := r.cachedGetNode(stem + "/__init__.py"); n != nil && n.Kind == graph.KindFile {
		out = []*graph.Node{n}
	}
	if memo != nil {
		memo.Store(key, out)
	}
	return out
}
