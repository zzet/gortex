package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// PHPIncludeIndex groups PHP files by basename during the directory scan.
// A sparse build uses the same lookup to decide which files it needs.
type PHPIncludeIndex map[string][]graph.FileNodeIdentity

// Add records a candidate before the resolve workers start.
func (idx *PHPIncludeIndex) Add(file graph.FileNodeIdentity) {
	if file.Language != "php" || !strings.EqualFold(path.Ext(file.FilePath), ".php") {
		return
	}
	if *idx == nil {
		*idx = make(PHPIncludeIndex)
	}
	file.FilePath = strings.ReplaceAll(file.FilePath, `\`, "/")
	base := path.Base(file.FilePath)
	(*idx)[base] = append((*idx)[base], file)
}

func explicitPHPPath(spec string) bool {
	return strings.HasPrefix(spec, "/") || strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../")
}

// PHPIncludePath returns the file path of a literal require/include, or ""
// for a namespace import. Preserve case when the extension is present.
func PHPIncludePath(spec string) string {
	spec = strings.ReplaceAll(spec, `\`, "/")
	if strings.EqualFold(path.Ext(spec), ".php") {
		return spec
	}
	if explicitPHPPath(spec) {
		return spec + ".php"
	}
	return ""
}

func phpIncludePath(e *graph.Edge, spec string, lookup func(string) *graph.Node) string {
	if e.Kind != graph.EdgeImports || e.Meta["fqn"] != nil {
		return ""
	}
	include := PHPIncludePath(spec)
	if include == "" {
		return ""
	}
	// Templates and Drupal files also emit includes. Trust the language
	// on shared extensions such as .inc.
	if caller := lookup(e.From); caller != nil && caller.Language != "" {
		if caller.Language == "php" {
			return include
		}
		return ""
	}
	if strings.EqualFold(path.Ext(e.From), ".php") {
		return include
	}
	return ""
}

// Keep the request even when it binds. Adding a second file can make a
// unique suffix ambiguous or provide a closer match on the next save.
func (idx PHPIncludeIndex) bind(e *graph.Edge, repo, include, spec string) bool {
	if e.Meta == nil {
		e.Meta = make(map[string]any)
	}
	e.Meta["php_include"] = include
	if target := idx.Resolve(e.From, repo, include); target != "" {
		e.To, e.Origin = target, graph.OriginASTResolved
		return true
	}
	e.To = "external::" + spec
	return false
}

// Resolve tries the caller's directory (including __DIR__ . '/x.php'),
// the repository root, then a unique suffix for non-relative paths.
func (idx PHPIncludeIndex) Resolve(from, repo, include string) string {
	prefix := ""
	if repo != "" {
		prefix = repo + "/"
	}
	// Collapse .. only after removing the repository prefix.
	from = strings.TrimPrefix(strings.ReplaceAll(from, `\`, "/"), prefix)
	dir, _ := path.Split(from)
	dir = strings.TrimSuffix(dir, "/")
	files := idx[path.Base(include)]
	for _, candidate := range []string{joinRelativePath(dir, include), joinRelativePath("", include)} {
		if candidate == "" {
			continue
		}
		for _, file := range files {
			if file.RepoPrefix == repo && file.FilePath == prefix+candidate {
				return file.ID
			}
		}
	}
	if explicitPHPPath(include) {
		return ""
	}
	var match string
	for _, file := range files {
		if file.RepoPrefix != repo || !strings.HasSuffix(strings.TrimPrefix(file.FilePath, prefix), "/"+include) {
			continue
		}
		if match != "" && match != file.ID {
			return ""
		}
		match = file.ID
	}
	return match
}
