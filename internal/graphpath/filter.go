package graphpath

import (
	"path"
	"strings"
)

// IsGlob keeps a bare bracketed directory such as routes/[id] literal.
func IsGlob(filter string) bool { return strings.ContainsAny(filter, "*?") }

func under(name, prefix string) bool {
	rest, ok := strings.CutPrefix(name, prefix)
	return prefix == "" || (ok && (rest == "" || rest[0] == '/'))
}

// Filters is a union of repo-relative literal paths and globs. Its zero value
// is unrestricted. A literal selects only that file or subtree, not basenames.
type Filters []Filter

type Filter struct {
	prefix string
	glob   Glob
}

// CompileFilters prepares normalized alternatives once, before scanning files.
func CompileFilters(paths []string) Filters {
	if len(paths) == 0 {
		return nil
	}
	filters := make(Filters, 0, len(paths))
	for _, p := range paths {
		switch p {
		case "", "*", "**", "**/*":
			return nil
		}
		f := Filter{prefix: p}
		if IsGlob(p) {
			f.glob = CompileGlob(p)
			// Bracket classes are active in wildcard patterns, not plain paths.
			f.prefix = Dir(p[:strings.IndexAny(p, "*?[")])
		}
		filters = append(filters, f)
	}
	return filters
}

// Broad reports whether an alternative can reach outside any fixed directory.
func (filters Filters) Broad() bool {
	for _, f := range filters {
		if f.prefix == "" {
			return true
		}
	}
	return len(filters) == 0
}

// Prefixes returns the safe literal narrowing for prefix-only storage. The
// result is only a candidate filter: Match still decides file membership.
func (filters Filters) Prefixes() []string {
	if filters.Broad() {
		return nil
	}
	prefixes := make([]string, len(filters))
	for i, f := range filters {
		prefixes[i] = f.prefix
	}
	return prefixes
}

func (filters Filters) Match(name string) bool {
	for _, f := range filters {
		if f.glob.pattern == "" {
			if under(name, f.prefix) {
				return true
			}
		} else if f.glob.Match(name) {
			return true
		}
	}
	return len(filters) == 0
}

// MayContain admits ancestors of matching files during directory walks.
func (filters Filters) MayContain(dir string) bool {
	for _, f := range filters {
		if f.glob.pattern == "" {
			if under(dir, f.prefix) || under(f.prefix, dir) {
				return true
			}
		} else if f.glob.mayContain(dir) {
			return true
		}
	}
	return len(filters) == 0
}

func (g Glob) mayContain(dir string) bool {
	pattern := g.pattern
	if !strings.Contains(pattern, "/") {
		return true // basename at any depth
	}
	if prefix, subtree := strings.CutSuffix(pattern, "/*"); subtree && under(dir, prefix) {
		return true
	}
	for part := range strings.SplitSeq(dir, "/") {
		segment, rest, more := strings.Cut(pattern, "/")
		if segment == "**" {
			return true // can consume any remaining directory segments
		}
		if ok, _ := path.Match(segment, part); !ok || !more {
			return false
		}
		pattern = rest
	}
	return true
}
