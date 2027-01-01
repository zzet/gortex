package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// isLuaRequireEdge marks the requires that resolveLuaRequire owns. The rest of
// resolveImport would stub them `external::` or bind `./Pkg` to any file under a
// `Pkg/` folder.
func isLuaRequireEdge(e *graph.Edge) bool {
	return strings.HasSuffix(e.FilePath, ".lua") || strings.HasSuffix(e.FilePath, ".luau")
}

// resolveLuaRequire returns the ID of the indexed file that a Lua / Luau
// `require(...)` in repo names, or "" when there is none.
//
// The Lua extractor carries the full dotted module path for a classic string
// require (`require("a.b.c")` → `a.b.c`) and the leaf module name plus a
// `roblox_path` for an instance-path require (`require(script.Parent.Foo)` →
// `Foo`). Classic requires map the dotted path to candidate files (`a/b/c.lua`,
// the `.luau` form, then the `a/b/c/init.*` directory module), the direct
// repo-relative path winning, then a unique path-suffix match (the package-root
// net). Roblox instance-path requires bind to the unique `<leaf>.lua` /
// `<leaf>.luau` file in the repo, refusing on ambiguity. Luau require-by-string
// paths (`./X`, `../X`, `@self/X`) bind relative to the requiring file.
func (r *Resolver) resolveLuaRequire(e *graph.Edge, repo, spec string) string {
	return r.luaFiles(repo).required(e, spec)
}

func (f luaRepoFiles) required(e *graph.Edge, spec string) string {
	if _, isRoblox := e.Meta["roblox_path"]; isRoblox {
		return resolveLuaRobloxRequire(f, spec)
	}
	if isLuauPathRequire(spec) {
		return resolveLuauPathRequire(f, strings.TrimPrefix(e.FilePath, f.prefix), spec)
	}
	return resolveLuaModuleRequire(f, spec)
}

// resolveLuaModuleCall decides a call whose receiver is a required module
// (`local x = require("m")`, then `x.name(…)`) and reports whether it did. The
// call goes to the function that the module's file declares. If the repository
// has no file that the module could be, the function is a library's: the call goes to
// the one that the repository puts into that library, if any, or stays open. If it
// has several files, or an alias hides which, the name decides. A file
// that doesn't declare the name often passes on the function of another file, so
// the rules for names go on from there.
func (r *Resolver) resolveLuaModuleCall(e *graph.Edge, name string, stats *ResolveStats) bool {
	spec, _ := e.Meta[graph.LuaModuleMeta].(string)
	if spec == "" || e.Kind != graph.EdgeCalls {
		return false
	}
	r.ensurePendingDirIndex()
	repo := r.callerRepoPrefix(e)
	file := r.resolveLuaRequire(e, repo, spec)
	if file == "" {
		if r.luaFiles(repo).mayHave(e, spec) {
			return false
		}
		if target := r.luaLibraryMember(e, repo, spec, name); target != "" {
			e.To, e.Origin, e.Confidence = target, graph.OriginASTInferred, 0.8
			stats.Resolved++
			return true
		}
		stats.Unresolved++
		return true
	}
	target := ""
	for _, c := range r.cachedFindNodesByNameInRepoForEdge(name, repo, e) {
		if c.FilePath != file || c.Kind != graph.KindMethod && c.Kind != graph.KindFunction || c.ID == target {
			continue
		}
		if target != "" {
			return false // two tables of the file have the name
		}
		target = c.ID
	}
	if target == "" {
		return false
	}
	e.To, e.Origin, e.Confidence = target, graph.OriginASTResolved, 0.95
	stats.Resolved++
	return true
}

// luaLibraryMember returns the one function of the repository that is put into the
// library as name, as in `local lfs = require("lfs")` and `lfs.chdir = function(d) …`.
// A require of the library elsewhere returns the same table.
func (r *Resolver) luaLibraryMember(e *graph.Edge, repo, spec, name string) string {
	if _, isRoblox := e.Meta["roblox_path"]; isRoblox || isLuauPathRequire(spec) {
		return ""
	}
	member := ""
	for _, c := range r.cachedFindNodesByNameInRepoForEdge(name, repo, e) {
		if into, _ := c.Meta[graph.LuaModuleMeta].(string); into != spec || c.ID == member {
			continue
		}
		if member != "" {
			return ""
		}
		member = c.ID
	}
	return member
}

// luaModuleMayBeOwn reports whether the module that a Lua call's receiver requires
// (see resolveLuaModuleCall) is, or could be, a file of the caller's repository.
func (cr *CrossRepoResolver) luaModuleMayBeOwn(e *graph.Edge, spec string) bool {
	files := newLuaRepoFiles(cr.luaByBase, cr.callerRepoPrefix(e))
	return files.required(e, spec) != "" || files.mayHave(e, spec)
}

func (r *Resolver) luaFiles(repo string) luaRepoFiles {
	return newLuaRepoFiles(r.luaByBase, repo)
}

func newLuaRepoFiles(byBase map[string][]graph.FileNodeIdentity, repo string) luaRepoFiles {
	files := luaRepoFiles{byBase: byBase, repo: repo}
	if repo != "" {
		files.prefix = repo + "/"
	}
	return files
}

// luaRepoFiles looks up the Lua files of one repository by their path in it.
type luaRepoFiles struct {
	byBase       map[string][]graph.FileNodeIdentity
	repo, prefix string
}

func (f luaRepoFiles) at(p string) string {
	for _, file := range f.byBase[path.Base(p)] {
		if file.RepoPrefix == f.repo && file.FilePath == f.prefix+p {
			return file.ID
		}
	}
	return ""
}

// mayHave reports whether the repository has a file that the module could be,
// for a module that resolveLuaRequire bound to none: several files match, or the
// path starts at an alias or an instance that only a config file places.
func (f luaRepoFiles) mayHave(e *graph.Edge, spec string) bool {
	anywhere, modPath := true, strings.Trim(strings.ReplaceAll(spec, ".", "/"), "/")
	if _, isRoblox := e.Meta["roblox_path"]; isRoblox {
		modPath = spec
	} else if isLuauPathRequire(spec) {
		var ok bool
		if modPath, ok = luauRequireModulePath(strings.TrimPrefix(e.FilePath, f.prefix), spec); ok {
			anywhere = false
		} else if !strings.HasPrefix(spec, "@") {
			return false // outside the repository
		} else {
			_, modPath, _ = strings.Cut(spec, "/")
		}
	}
	for _, p := range luaFileCandidates(modPath) {
		if f.at(p) != "" {
			return true
		}
		for _, file := range f.byBase[path.Base(p)] {
			if anywhere && file.RepoPrefix == f.repo && strings.HasSuffix(file.FilePath, "/"+p) {
				return true
			}
		}
	}
	return false
}

// uniqueSuffix returns the one file whose path ends with `/`+p, or "". A pass can
// list a file twice, which doesn't make it ambiguous.
func (f luaRepoFiles) uniqueSuffix(p string) string {
	match := ""
	for _, file := range f.byBase[path.Base(p)] {
		if file.RepoPrefix != f.repo || !strings.HasSuffix(file.FilePath, "/"+p) {
			continue
		}
		if match != "" && match != file.ID {
			return "" // ambiguous across package roots
		}
		match = file.ID
	}
	return match
}

// luaModuleCandidates converts a dotted/slashed Lua module path to its ordered
// candidate file paths: the `.lua` / `.luau` file, then the `init` directory
// module.
func luaModuleCandidates(modPath string) []string {
	return luaFileCandidates(strings.Trim(strings.ReplaceAll(modPath, ".", "/"), "/"))
}

func luaFileCandidates(p string) []string {
	if p == "" {
		return nil
	}
	return []string{p + ".lua", p + ".luau", p + "/init.lua", p + "/init.luau"}
}

// resolveLuaModuleRequire resolves a classic string require's dotted module
// path: the direct repo-relative candidate file wins; otherwise a unique
// path-suffix match (handling package-root-prefixed layouts) wins, refusing on
// ambiguity.
func resolveLuaModuleRequire(files luaRepoFiles, modPath string) string {
	cands := luaModuleCandidates(modPath)
	for _, c := range cands {
		if id := files.at(c); id != "" {
			return id
		}
	}
	for _, c := range cands {
		if id := files.uniqueSuffix(c); id != "" {
			return id
		}
	}
	return ""
}

// resolveLuaRobloxRequire binds a Roblox instance-path require by its leaf
// module name to the unique indexed `<leaf>.lua` / `<leaf>.luau` file, refusing
// on ambiguity.
func resolveLuaRobloxRequire(files luaRepoFiles, leaf string) string {
	match := ""
	for _, ext := range []string{".lua", ".luau"} {
		for _, file := range files.byBase[leaf+ext] {
			if file.RepoPrefix != files.repo {
				continue
			}
			if match != "" && match != file.ID {
				return "" // ambiguous module name in the repo
			}
			match = file.ID
		}
	}
	return match
}

// Luau rejects an unprefixed require path, so the prefix alone decides it.
func isLuauPathRequire(spec string) bool {
	return strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") || strings.HasPrefix(spec, "@")
}

// A relative path names one place, so a miss stays unresolved rather than
// falling back to the suffix net.
func resolveLuauPathRequire(files luaRepoFiles, fromFile, spec string) string {
	modPath, ok := luauRequireModulePath(fromFile, spec)
	if !ok {
		return ""
	}
	return luauModuleFile(files, modPath)
}

// Per Luau's amended require resolution, an `init` file stands in for its
// directory. Aliases other than `@self` need `.luaurc` or Rojo config.
func luauRequireModulePath(fromFile, spec string) (string, bool) {
	dir, file := path.Split(fromFile)
	dir = strings.TrimSuffix(dir, "/")
	stem := strings.TrimSuffix(file, path.Ext(file))
	isInit := stem == "init"

	var base, rest string
	switch {
	case spec == "@self" || strings.HasPrefix(spec, "@self/"):
		base, rest = path.Join(dir, stem), strings.TrimPrefix(spec, "@self")
		if isInit {
			base = dir
		}
	case strings.HasPrefix(spec, "@"):
		return "", false
	default:
		base, rest = dir, spec
		if isInit {
			base = path.Join(dir, "..")
		}
	}
	joined := path.Join(base, rest)
	if joined == "." || joined == ".." || strings.HasPrefix(joined, "../") {
		return "", false
	}
	return joined, true
}

// Luau errors when a path matches more than one candidate, so this refuses too.
func luauModuleFile(files luaRepoFiles, modPath string) string {
	match := ""
	for _, c := range luaFileCandidates(modPath) {
		id := files.at(c)
		if id == "" {
			continue
		}
		if match != "" {
			return ""
		}
		match = id
	}
	return match
}
