package semantic

import (
	"path"
	"path/filepath"
	"strings"
)

// vendoredSegments are path segments whose contents are third-party /
// dependency code that is low value to enrich semantically.
var vendoredSegments = []string{"/vendor/", "/third_party/", "/node_modules/", "/.git/"}

// generatedSuffixes are filename suffixes for machine-generated sources.
var generatedSuffixes = []string{".pb.go", ".pb.cc", ".pb.h", ".pb.py", "_pb2.py", "_generated.go", ".gen.go"}

// IsLowValueForEnrichment reports whether a file should be skipped for
// semantic enrichment because it is machine-generated or vendored. Such
// files — vendored dependencies, and especially huge generated parsers like
// tree-sitter's src/parser.c plus the tree_sitter runtime headers — are low
// value to enrich and dominate language-server background-indexing time
// (clangd indexing a generated parser.c is by far the slowest part of a
// fresh index). Detection is a built-in generated/vendored heuristic plus
// any user-configured exclude globs.
func IsLowValueForEnrichment(filePath string, userGlobs []string) bool {
	if filePath == "" {
		return false
	}
	p := filepath.ToSlash(filePath)
	lower := "/" + strings.ToLower(p)

	for _, seg := range vendoredSegments {
		if strings.Contains(lower, seg) {
			return true
		}
	}
	// Tree-sitter runtime headers (src/tree_sitter/{alloc,array,parser}.h) and
	// generated grammar parsers/scanners.
	if strings.Contains(lower, "/tree_sitter/") {
		return true
	}
	switch strings.ToLower(path.Base(p)) {
	case "parser.c", "parser.h", "scanner.c", "scanner.cc", "grammar.json":
		return true
	}
	for _, suf := range generatedSuffixes {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	for _, g := range userGlobs {
		if matchExcludeGlob(g, p) {
			return true
		}
	}
	return false
}

// fixtureCensusSegments are path segments whose contents are test corpora —
// a parser's sample files, a tool's fixture repositories — not product code.
var fixtureCensusSegments = []string{
	"/testdata/",
	"/test/resources/",
	"/fixtures/",
	"/test_repositories/",
}

// IsFixtureCensusPath reports whether a file lives in a test-fixture tree.
// It gates ONLY the enrichment admission census (which languages a repo is
// considered to contain), never indexing, search, or per-file enrichment: a
// Go repo that carries TypeScript parser fixtures must not admit a whole
// TypeScript type-inference pass on their evidence alone.
func IsFixtureCensusPath(filePath string) bool {
	if filePath == "" {
		return false
	}
	lower := "/" + strings.ToLower(filepath.ToSlash(filePath))
	for _, seg := range fixtureCensusSegments {
		if strings.Contains(lower, seg) {
			return true
		}
	}
	return false
}

// matchExcludeGlob matches a user-supplied glob against a slash path.
// Supports `*` / `?` / `[...]` within a segment via path.Match. Only a
// standalone `**` spans segments. In `src/**.ts` it stays within the filename.
// A pattern with no glob metacharacters matches as a path substring
// or an exact basename.
func matchExcludeGlob(pattern, p string) bool {
	pattern = filepath.ToSlash(pattern)
	if pattern == "" {
		return false
	}
	if strings.Contains(pattern, "**") {
		pattern = strings.Trim(strings.TrimPrefix(pattern, "./"), "/")
		segments := strings.Split(p, "/")
		// matched[i] means the pattern so far matches the first i segments.
		matched := make([]bool, len(segments)+1)
		// Graph keys can carry a repo prefix, so allow the match to start
		// at any segment boundary. It must still reach the end of the path.
		for i := range matched {
			matched[i] = true
		}
		for part := range strings.SplitSeq(pattern, "/") {
			if part == "" {
				continue
			}
			if part == "**" {
				// Consume zero or more whole segments.
				for i := range segments {
					matched[i+1] = matched[i+1] || matched[i]
				}
				continue
			}
			for i := len(segments) - 1; i >= 0; i-- {
				ok, _ := path.Match(part, segments[i])
				matched[i+1] = matched[i] && ok
			}
			matched[0] = false
		}
		return matched[len(segments)]
	}
	if !strings.ContainsAny(pattern, "*?[") {
		return strings.Contains(p, pattern) || path.Base(p) == pattern
	}
	if ok, _ := path.Match(pattern, p); ok {
		return true
	}
	ok, _ := path.Match(pattern, path.Base(p))
	return ok
}
