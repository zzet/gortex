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
	files := luaRepoFiles{byBase: r.luaByBase, repo: repo}
	if repo != "" {
		files.prefix = repo + "/"
	}
	if _, isRoblox := e.Meta["roblox_path"]; isRoblox {
		return resolveLuaRobloxRequire(files, spec)
	}
	if isLuauPathRequire(spec) {
		return resolveLuauPathRequire(files, strings.TrimPrefix(e.From, files.prefix), spec)
	}
	return resolveLuaModuleRequire(files, spec)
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
