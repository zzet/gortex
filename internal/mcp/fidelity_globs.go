package mcp

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/elide"
	"github.com/zzet/gortex/internal/graphpath"
)

// fidelityGlobsParamDescription documents the fidelity_globs param for
// read_file / get_editing_context. Kept as a constant so both tool
// registrations share one source of truth.
const fidelityGlobsParamDescription = "Per-glob fidelity tiers, applied when compress_bodies is set: a comma-separated, ordered list of `glob:fidelity` rules where fidelity is one of full | compress | omit (e.g. \"internal/**:full,*_test.go:omit,vendor/**:compress\"). The first rule whose glob matches the file's repo-relative path wins; a file matching no rule falls back to the compress_bodies boolean (compress). Glob semantics: `*` stays within one path segment, basenames are matched too (so `*_test.go` works without a `**/` prefix), a trailing `/**`, a bare prefix (`internal`) and a trailing `/*` each match a directory and everything below it; a leading `**/` matches at any depth. An over-size rule, or more than 64 rules, is an error, not a silent drop — a first-match policy is never quietly weakened. The per-symbol `keep` predicate still composes: a kept symbol stays full even when its file's rule says compress or omit."

// fidelityRule is one parsed `glob:fidelity` clause. Rules are matched
// in declaration order; the first matching glob wins.
type fidelityRule struct {
	glob     string
	compiled graphpath.Glob
	fidelity elide.Fidelity
}

// Admission bounds for a whole fidelity_globs value. The rules are an
// ordered list scanned per file, so both the total size and the count are
// per-request multipliers on a per-file loop: 1.3 MB of spec parsed into
// 100,001 rules before these existed.
const (
	maxFidelitySpecBytes = 8192
	maxFidelityRules     = 64
)

// parseFidelityGlobs parses the fidelity_globs param value into an
// ordered rule list.
//
// Two failure modes, deliberately different:
//
//   - A malformed clause is skipped. A typo has never aborted a read and
//     still does not.
//   - A clause that breaks an admission bound returns an error, and the
//     caller must refuse the request. Dropping it would silently rewrite
//     the caller's policy: the rules are first-match, so an over-budget
//     `omit` disappearing lets a later `full` win and the content the
//     request asked to hide comes back instead. That is not a typo the
//     user can see in the output — it looks like a successful read.
//
// Returns nil rules when the value yields none, so the caller falls back
// to the plain compress_bodies boolean.
func parseFidelityGlobs(spec string) ([]fidelityRule, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	if len(spec) > maxFidelitySpecBytes {
		return nil, fmt.Errorf(
			"fidelity_globs is too large (%d bytes); the limit is %d",
			len(spec), maxFidelitySpecBytes)
	}
	var rules []fidelityRule
	for _, clause := range strings.Split(spec, ",") {
		clause = strings.TrimSpace(clause)
		if clause == "" {
			continue
		}
		// Split on the LAST colon so a Windows-style or
		// colon-bearing glob keeps its colons; the fidelity token is
		// always the trailing field.
		idx := strings.LastIndex(clause, ":")
		if idx <= 0 || idx == len(clause)-1 {
			continue
		}
		glob := strings.TrimSpace(clause[:idx])
		fid, ok := parseFidelity(clause[idx+1:])
		if glob == "" || !ok {
			continue
		}
		compiled := graphpath.CompileGlob(glob)
		if compiled.TooComplex() {
			return nil, fmt.Errorf(
				"fidelity_globs rule %q is too large (%d bytes, %d segments); "+
					"the limits are %d bytes and %d segments",
				glob, len(glob), compiled.SegmentCount(),
				graphpath.MaxGlobBytes, graphpath.MaxGlobSegments)
		}
		if len(rules) == maxFidelityRules {
			return nil, fmt.Errorf(
				"fidelity_globs has more than %d rules", maxFidelityRules)
		}
		rules = append(rules, fidelityRule{glob: glob, compiled: compiled, fidelity: fid})
	}
	return rules, nil
}

// parseFidelity maps a fidelity token to the elide enum.
func parseFidelity(tok string) (elide.Fidelity, bool) {
	switch strings.ToLower(strings.TrimSpace(tok)) {
	case "full":
		return elide.FidelityFull, true
	case "compress", "compressed":
		return elide.FidelityCompress, true
	case "omit", "omitted":
		return elide.FidelityOmit, true
	default:
		return elide.FidelityCompress, false
	}
}

// fidelityDecideForPath builds an elide.Decide that applies the first
// matching rule's fidelity to every declaration in the file at relPath.
// Returns nil when no rule matches (the caller then falls back to plain
// compress). The verdict is per-file, not per-declaration: all decls in
// one file share the file's tier. The per-symbol keep predicate is
// layered on separately by elide.Options.verdict.
func fidelityDecideForPath(rules []fidelityRule, relPath string) func(elide.Decl) elide.Fidelity {
	if len(rules) == 0 {
		return nil
	}
	rel := filepath.ToSlash(relPath)
	for _, r := range rules {
		// The compiled form was built once at parse time; matching here
		// per file must not re-normalise or re-split the pattern.
		if r.compiled.Match(rel) {
			fid := r.fidelity
			return func(elide.Decl) elide.Fidelity { return fid }
		}
	}
	return nil
}
