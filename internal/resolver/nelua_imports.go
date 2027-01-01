package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

func isNeluaRequire(e *graph.Edge) bool {
	return strings.HasSuffix(e.FilePath, ".nelua") || e.Meta["nelua_require"] == true
}

// Collect just the Lua, Luau and Nelua files during the existing directory scan.
// The buckets are read-only while ResolveAll workers are running.
func (r *Resolver) indexLuaModule(file graph.FileNodeIdentity) {
	addLuaModule(&r.luaByBase, file)
}

func addLuaModule(byBase *map[string][]graph.FileNodeIdentity, file graph.FileNodeIdentity) {
	switch file.Language {
	case "lua", "luau", "nelua":
	default:
		return
	}
	if *byBase == nil {
		*byBase = make(map[string][]graph.FileNodeIdentity)
	}
	base := path.Base(file.FilePath)
	(*byBase)[base] = append((*byBase)[base], file)
}

// Resolve ?.nelua and ?/init.nelua within the importing repository. A
// relative specifier names one location. For a project-specific library
// root, accept only a unique suffix without executing compiler settings.
func (r *Resolver) resolveNeluaRequire(from, repo, spec string) string {
	spec = strings.ReplaceAll(spec, "\\", "/")
	if spec == "" || path.IsAbs(spec) || (len(spec) > 1 && spec[1] == ':') {
		return ""
	}
	prefix := ""
	if repo != "" {
		prefix = repo + "/"
	}
	mod := strings.TrimSuffix(spec, ".nelua")
	relative := strings.HasPrefix(mod, ".")
	if relative {
		file := strings.TrimPrefix(from, prefix)
		if !strings.HasPrefix(mod, "./") && !strings.HasPrefix(mod, "../") {
			// Nelua's fs.reqrelpath treats .peer as a sibling and each
			// additional leading dot as one directory up.
			rest := strings.TrimLeft(mod, ".")
			up := len(mod) - len(rest) - 1
			if rest == "" || rest[0] == '/' || up > strings.Count(file, "/") {
				return ""
			}
			mod = strings.Repeat("../", up) + strings.ReplaceAll(rest, ".", "/")
		}
		mod = path.Join(path.Dir(file), mod)
	} else if !strings.Contains(mod, "/") {
		mod = strings.ReplaceAll(mod, ".", "/")
	}
	if mod == "" || path.IsAbs(mod) || mod == "." || mod == ".." || strings.HasPrefix(mod, "../") || mod != path.Clean(mod) {
		return ""
	}
	candidates := []string{mod + ".nelua", mod + "/init.nelua"}
	for _, candidate := range candidates {
		for _, file := range r.luaByBase[path.Base(candidate)] {
			if file.RepoPrefix == repo && file.FilePath == prefix+candidate {
				return file.ID
			}
		}
	}
	if relative {
		return ""
	}
	// Compare all inferred library roots across both filename templates.
	// The direct module wins over its init file only within the same root.
	var root, match string
	for _, candidate := range candidates {
		suffix := "/" + candidate
		for _, file := range r.luaByBase[path.Base(candidate)] {
			if file.RepoPrefix != repo {
				continue
			}
			dir, ok := strings.CutSuffix(file.FilePath, suffix)
			if !ok {
				continue
			}
			if match == "" {
				root, match = dir, file.ID
			} else if dir != root {
				return ""
			}
		}
	}
	return match
}
