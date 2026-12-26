package graphpath

import (
	"path"
	"path/filepath"
	"strings"
)

// Glob is a pattern normalised and split once, so a request pays
// for that work per request rather than per candidate file, and so the
// size bound can only ever be read off the same representation the matcher
// uses. Counting separators in the raw string was a bypass: on Windows a
// native-separator pattern counts as one segment before ToSlash and as
// many after it, which admitted a 130-byte glob that expands to 65
// segments at match time.
type Glob struct {
	pattern  string   // '/'-spelled
	segments []string // nil unless a whole-segment `**` makes the walk relevant
}

// CompileGlob normalises, then bounds, then splits. The order matters:
// an over-budget pattern must not pay for the split, and nothing outside
// this function should see the un-normalised form.
func CompileGlob(pattern string) Glob {
	g := Glob{pattern: filepath.ToSlash(pattern)}
	if g.TooComplex() {
		return g
	}
	if patternHasGlobstarSegment(g.pattern) {
		g.segments = globPatternSegments(g.pattern)
	}
	return g
}

// TooComplex reports whether the normalised pattern exceeds the admission
// bounds. It is a method so that the only way to ask is to hold a
// Glob, which is by construction already normalised.
func (g Glob) TooComplex() bool {
	return len(g.pattern) > MaxGlobBytes ||
		strings.Count(g.pattern, "/")+1 > MaxGlobSegments
}

// SegmentCount reports the normalised segment count, for error messages
// that have to agree with the check that rejected the pattern.
func (g Glob) SegmentCount() int { return strings.Count(g.pattern, "/") + 1 }

// Match implements the shared search, find_files and fidelity glob dialect.
func (g Glob) Match(rel string) bool {
	pattern := g.pattern
	rel = filepath.ToSlash(rel)

	// `**` in any position, matching zero or more whole segments. The
	// branches below only ever recognised it bare, leading or trailing, so
	// a middle `**` fell through to path.Match and came back
	// segment-bounded — `internal/**/*_test.go`, the example in the
	// find_files schema, missed every file more than one directory down.
	//
	// This runs first and only ever adds a match: every branch below is
	// left exactly as it was, so the directory-prefix rules and the
	// basename fallback keep deciding everything they decided before.
	//
	// Only a real globstar reaches the walk. A trailing `/*` used to enter
	// too, on the theory that globPatternSegments might rewrite it — but
	// that rewrite is itself gated on an existing `**`, so for a pattern
	// without one the walk could never add a match and only paid for the
	// split and the working row. find_files runs this against every
	// candidate before applying the limit, so that overhead was
	// user-controlled: a 999-segment `segment/.../*` measured 99 kB per
	// call with no `**` in it at all.
	if g.segments != nil && MatchGlobSegments(g.segments, rel) {
		return true
	}

	// Trailing `/**` (or bare `**`): match the directory and the whole
	// subtree beneath it.
	if pattern == "**" {
		return true
	}
	if strings.HasSuffix(pattern, "/**") {
		prefix := strings.TrimSuffix(pattern, "/**")
		return under(rel, prefix)
	}

	// Leading `**/`: match the suffix glob at any directory depth.
	if strings.HasPrefix(pattern, "**/") {
		suffix := strings.TrimPrefix(pattern, "**/")
		if matchSegmentGlob(suffix, rel) {
			return true
		}
		// Try the suffix against every trailing path component so
		// `**/foo/*.go` matches `a/b/foo/x.go`.
		//
		// Walk the separator offsets and slice `rel` instead of rebuilding
		// each suffix: a substring shares the original bytes, while
		// splitting and re-joining allocated every suffix in turn. That was
		// quadratic in path depth for a nonmatch — 17 MB for a single
		// 2000-segment candidate, paid once per candidate file.
		for i := 0; i < len(rel); i++ {
			if rel[i] != '/' {
				continue
			}
			if matchSegmentGlob(suffix, rel[i+1:]) {
				return true
			}
		}
		return false
	}

	return matchSegmentGlob(pattern, rel)
}

// globPatternSegments splits a pattern into the segments the matcher
// consumes, with two normalisations.
//
// A trailing `*` becomes `**`, but only when some earlier segment is a
// whole-segment `**`. The rewrite exists for one job: letting the
// directory-prefix rule survive a globbed prefix, since the legacy
// fallback treats `src/**/internal` as a literal and cannot resolve it.
//
// The condition is what keeps it from being a widening. `dir/*` has
// always meant the whole subtree here, and the legacy fallback still
// says so for literal prefixes — but `**` can consume zero segments, so
// rewriting unconditionally also made `*/*` match `top.go` and
// `src/*/*` match `src/top.go`, dropping a segment that an ordinary `*`
// requires. Patterns with no globstar keep their old depth exactly.
//
// Adjacent globstars collapse. `a/**/**/b` means exactly `a/**/b`, and
// leaving the duplicates in multiplies the matcher's state space for no
// added meaning — which is how a short pattern turned into minutes of CPU.
func globPatternSegments(pattern string) []string {
	segs := strings.Split(pattern, "/")
	if n := len(segs); n > 1 && segs[n-1] == "*" && hasGlobstarSegment(segs[:n-1]) {
		segs[n-1] = "**"
	}
	out := segs[:0]
	for _, s := range segs {
		if s == "**" && len(out) > 0 && out[len(out)-1] == "**" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// hasGlobstarSegment reports whether any segment is a bare `**`. A `**`
// inside a larger segment (`a**b`) is two ordinary stars to path.Match,
// not a globstar, so it does not count.
func hasGlobstarSegment(segs []string) bool {
	for _, s := range segs {
		if s == "**" {
			return true
		}
	}
	return false
}

// patternHasGlobstarSegment is hasGlobstarSegment without the split, so the
// hot path can decide whether the globstar walk is needed at all without
// allocating. The four shapes are exhaustive: a bare `**` segment is either
// the whole pattern, its first segment, its last, or bounded by slashes on
// both sides.
func patternHasGlobstarSegment(pattern string) bool {
	return pattern == "**" ||
		strings.HasPrefix(pattern, "**/") ||
		strings.HasSuffix(pattern, "/**") ||
		strings.Contains(pattern, "/**/")
}

// Bounds on a user-supplied glob, applied before anything scans files. The
// walk is linear in pattern segments times path segments, so an unbounded
// pattern is unbounded work per candidate. A repo-relative path glob does
// not legitimately reach these; they exist to stop one request from turning
// a file scan into a CPU sink.
const (
	MaxGlobBytes    = 1024
	MaxGlobSegments = 64
)

// matchSegmentGlob applies the single-segment glob semantics shared
// with matchPathPattern: a glob match against the full path and the
// basename, plus a bare directory-prefix shortcut.
//
// path.Match, not filepath.Match. Both callers hand this function a
// forward-slash path, and filepath.Match's separator is the platform's:
// on Windows '/' is an ordinary character there, so `*` crosses it and
// `internal/*.go` matches `internal/sub/x.go`. path.Match's separator is
// always '/', which is the semantics this file's `**` handling — and its
// own doc-comment — already assume.
//
// The two prefix shortcuts below are deliberately not glob matching, and
// they are what makes `internal/*` recursive: `dir/*` and a bare `dir`
// both match the directory and everything beneath it, the same reach as
// `dir/**`. That predates the path.Match change and callers depend on
// it, so it stays — but it means "a single `*` never crosses `/`"
// describes the glob rule, not this function's whole verdict.
// TestMatchFidelityGlob_DirStarStaysRecursive pins it.
func matchSegmentGlob(pattern, rel string) bool {
	if ok, _ := path.Match(pattern, rel); ok {
		return true
	}
	if ok, _ := path.Match(pattern, path.Base(rel)); ok {
		return true
	}
	if strings.HasSuffix(pattern, "/*") {
		prefix := strings.TrimSuffix(pattern, "/*")
		if under(rel, prefix) {
			return true
		}
	}
	return under(rel, pattern)
}

// MatchGlobSegments matches a split pattern against a slash-delimited path.
// A whole ** consumes zero or more segments. Keep one row of reachable
// pattern prefixes, so repeated globstars cannot cause exponential backtracking.
func MatchGlobSegments(pattern []string, name string) bool {
	row := make([]bool, len(pattern)+1)
	row[0] = true
	for i, segment := range pattern {
		row[i+1] = row[i] && segment == "**"
	}
	for part := range strings.SplitSeq(name, "/") {
		prev := row[0]
		row[0] = false
		for i, segment := range pattern {
			old := row[i+1]
			switch {
			case segment == "**":
				row[i+1] = row[i] || old
			case prev:
				row[i+1], _ = path.Match(segment, part)
			default:
				row[i+1] = false
			}
			prev = old
		}
	}
	return row[len(pattern)]
}
