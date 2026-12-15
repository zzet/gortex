package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

func isNeluaRequire(e *graph.Edge) bool {
	return strings.HasSuffix(e.FilePath, ".nelua") || e.Meta["nelua_require"] == true
}

// Collect just the Nelua files during the existing directory scan. The
// buckets are read-only while ResolveAll workers are running.
func (r *Resolver) indexNeluaModule(file graph.FileNodeIdentity) {
	if file.Language != "nelua" {
		return
	}
	if r.neluaByBase == nil {
		r.neluaByBase = make(map[string][]graph.FileNodeIdentity)
	}
	base := path.Base(file.FilePath)
	r.neluaByBase[base] = append(r.neluaByBase[base], file)
}

// Resolve ?.nelua and ?/init.nelua within the importing repository. A
// relative specifier names one location. For a project-specific library
// root, accept only a unique suffix without executing compiler settings.
func (r *Resolver) resolveNeluaRequire(from, repo, spec string) string {
	if spec == "" || path.IsAbs(spec) {
		return ""
	}
	prefix := ""
	if repo != "" {
		prefix = repo + "/"
	}
	mod := strings.TrimSuffix(spec, ".nelua")
	relative := strings.HasPrefix(mod, "./") || strings.HasPrefix(mod, "../")
	if relative {
		mod = path.Join(path.Dir(strings.TrimPrefix(from, prefix)), mod)
	} else if !strings.Contains(mod, "/") {
		mod = strings.ReplaceAll(mod, ".", "/")
	}
	if mod == "" || path.IsAbs(mod) || mod == "." || mod == ".." || strings.HasPrefix(mod, "../") || mod != path.Clean(mod) {
		return ""
	}
	candidates := []string{mod + ".nelua", mod + "/init.nelua"}
	for _, candidate := range candidates {
		for _, file := range r.neluaByBase[path.Base(candidate)] {
			if file.RepoPrefix == repo && file.FilePath == prefix+candidate {
				return file.ID
			}
		}
	}
	if relative {
		return ""
	}
	for _, candidate := range candidates {
		match := ""
		for _, file := range r.neluaByBase[path.Base(candidate)] {
			if file.RepoPrefix == repo && strings.HasSuffix(file.FilePath, "/"+candidate) {
				if match != "" && match != file.ID {
					return ""
				}
				match = file.ID
			}
		}
		if match != "" {
			return match
		}
	}
	return ""
}
