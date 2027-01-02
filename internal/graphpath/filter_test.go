package graphpath

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSearchPathFilters(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		match, walk   bool
	}{
		{"pkg", "pkg/a.go", true, true},
		{"pkg", "pkg2/a.go", false, false},
		{"pkg", "nested/pkg/a.go", false, false},
		{"pkg/**/*.go", "pkg/a.go", true, true},
		{"pkg/**/*.go", "pkg/a/b/c.go", true, true},
		{"pkg/**", "pkg/a/b/c.txt", true, true},
		{"pkg/*", "pkg/a/b/c.txt", true, true},
		{"pkg/*.go", "pkg/sub/a.go", false, false},
		{"*_test.go", "pkg/sub/a_test.go", true, true},
		{"*_test.go", "pkg/sub/a.go", false, true},
		{"routes/[id]", "routes/[id]/a.ts", true, true},
		{"routes/[id]/*.ts", "routes/i/a.ts", true, true},
		{"routes/[id]/*.ts", "routes/[id]/a.ts", false, false},
		{"routes/[[]id]/*.ts", "routes/[id]/a.ts", true, true},
		{"a/" + strings.Repeat("**/", 40) + "b", "a/x/b", true, true},
	} {
		t.Run(tc.pattern+"/"+tc.name, func(t *testing.T) {
			filters := CompileFilters([]string{tc.pattern})
			require.Equal(t, tc.match, filters.Match(tc.name))
			require.Equal(t, tc.walk, filters.MayContain(Dir(tc.name)))
			if IsGlob(tc.pattern) {
				require.Equal(t, CompileGlob(tc.pattern).Match(tc.name), filters.Match(tc.name))
			}
		})
	}
	for _, pattern := range []string{"*", "**", "**/*"} {
		filters := CompileFilters([]string{"pkg", pattern})
		require.True(t, filters.Match("other/deep/file.md"))
		require.True(t, filters.MayContain("other/deep"))
		require.True(t, filters.Broad())
	}
}

func TestExpandBraces_FlatAlternatives(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		want    []string
	}{
		{"src/{api,web}/*.{go,js}", []string{"src/api/*.go", "src/api/*.js", "src/web/*.go", "src/web/*.js"}},
		{"{a/b,c/d}/x.go", []string{"a/b/x.go", "c/d/x.go"}},
		{"src/{api, web}/*.go", []string{"src/api/*.go", "src/web/*.go"}},
		{"*.{go,js}", []string{"*.go", "*.js"}},
		// No brace group outside a bracket class: unchanged, so literal
		// [id] paths, bracket classes (commas included) and plain commas
		// keep their existing meaning.
		{"routes/[id]", []string{"routes/[id]"}},
		{"routes/[id]/*.ts", []string{"routes/[id]/*.ts"}},
		{"src/[a,b]/*.go", []string{"src/[a,b]/*.go"}},
		{"a[{]b", []string{"a[{]b"}},
		{"plain/x.go", []string{"plain/x.go"}},
		// No comma: ordinary literal text, not a group.
		{"src/{id}", []string{"src/{id}"}},
		{"src/{}", []string{"src/{}"}},
		{"{{name}}/x.py", []string{"{{name}}/x.py"}},
		{"tmpl/{{cookiecutter.project_slug}}/setup.py", []string{"tmpl/{{cookiecutter.project_slug}}/setup.py"}},
		{"a}b.go", []string{"a}b.go"}},
		{"a{b.go", []string{"a{b.go"}},
		{"{", []string{"{"}},
	} {
		got, err := ExpandBraces(tc.pattern)
		require.NoError(t, err, tc.pattern)
		require.Equal(t, tc.want, got, tc.pattern)
	}

	for _, tc := range []struct{ pattern, wantErr string }{
		{"src/{api,{web}}", "nested"},
		{"src/{api,,web}", "empty"},
		{"src/{api,}", "empty"},
		{"src/{api,web", "unclosed"},
		{strings.Repeat("{a,b}", 7), "exceeds"},
		{strings.Repeat("{a,b}", 300), "too large"},
	} {
		_, err := ExpandBraces(tc.pattern)
		require.Error(t, err, tc.pattern)
		require.Contains(t, err.Error(), tc.wantErr, tc.pattern)
	}
}

func TestExpandCSVAndPaths(t *testing.T) {
	// CSV strings split (brace/bracket-aware) and expand.
	got, err := ExpandCSV("src/{api,web}/*.go, docs/[a,b].md, plain/x.go")
	require.NoError(t, err)
	require.Equal(t, []string{"src/api/*.go", "src/web/*.go", "docs/[a,b].md", "plain/x.go"}, got)

	// Literal entries expand groups but never comma-split.
	got, err = ExpandPaths([]string{"a,b", "src/{api,web}"})
	require.NoError(t, err)
	require.Equal(t, []string{"a,b", "src/api", "src/web"}, got)

	// Ceilings: 256 total paths pass, 257 refuse, per list kind.
	got, err = ExpandCSV(strings.Repeat("a,", 255) + "a")
	require.NoError(t, err)
	require.Len(t, got, 256)
	_, err = ExpandCSV(strings.Repeat("a,", 256) + "a")
	require.Error(t, err)
	require.ErrorIs(t, err, ErrTooManyPaths)
	require.Contains(t, err.Error(), "exceeds 256")
	// A per-pattern refusal is a different fault from the total cap.
	_, perPattern := ExpandBraces(strings.Repeat("{a,b}", 7))
	require.Error(t, perPattern)
	require.NotErrorIs(t, perPattern, ErrTooManyPaths)
	many := make([]string, 257)
	for i := range many {
		many[i] = "a"
	}
	_, err = ExpandPaths(many)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds 256")

	// Reviewer case: four 64-expansions pass (256), five refuse (320).
	entry := strings.Repeat("{a,b}", 6)
	got, err = ExpandCSV(strings.Join([]string{entry, entry, entry, entry}, ","))
	require.NoError(t, err)
	require.Len(t, got, 256)
	_, err = ExpandCSV(strings.Join([]string{entry, entry, entry, entry, entry}, ","))
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds 256")
}

func TestSearchPathFilters_BraceAlternatives(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		match, walk   bool
	}{
		{"src/{api,web}/*.go", "src/api/a.go", true, true},
		{"src/{api,web}/*.go", "src/web/a.go", true, true},
		{"src/{api,web}/*.{go,js}", "src/web/a.js", true, true},
		{"src/{api,web}/*.go", "src/other/a.go", false, false},
		{"src/{api,web}/*.go", "src/web/deep/a.go", false, false},
		{"src/{api,web}/*.{go,js}", "src/api/a.txt", false, true},
		{"src/{api,web}", "src/api/x/y.go", true, true},
		{"src/{api,web}", "src/webx/y.go", false, false},
	} {
		t.Run(tc.pattern+"/"+tc.name, func(t *testing.T) {
			// Expansion happens once at the input boundary; CompileFilters
			// only ever sees the expanded spellings.
			expanded, err := ExpandBraces(tc.pattern)
			require.NoError(t, err)
			filters := CompileFilters(expanded)
			require.Equal(t, tc.match, filters.Match(tc.name))
			require.Equal(t, tc.walk, filters.MayContain(Dir(tc.name)))
		})
	}
}

func TestMatchGlobSegments(t *testing.T) {
	pattern := []string{"pkg", "**", "[ab]?.go"}
	for _, input := range []string{"pkg/a1.go", "pkg/x/y/b2.go"} {
		require.True(t, MatchGlobSegments(pattern, input), input)
	}
	require.False(t, MatchGlobSegments(pattern, "pkg/x/y/c1.go"))
}

// TestGlob_RepeatedGlobstarsStayBounded is the regression
// test for a denial-of-service, not a performance nicety.
//
// The matcher walks the pattern against the path, and a plain recursion
// re-derives the same (pattern suffix, path suffix) pair once for every
// way of reaching it — so each additional `**` multiplies the work. This
// exact input ran for over a hundred seconds before the memo; `glob` is
// user input and find_files evaluates it against every candidate file
// before applying the result limit, so one request could hold a daemon
// core indefinitely.
//
// The globstars are separated by a literal segment on purpose. Adjacent
// ones collapse in globPatternSegments before the matcher ever sees them,
// so a run of `**/**/**/…` reduces to a single `**` and exercises none of
// the memo — an earlier version of this test used exactly that and stayed
// green with the memo deleted. Alternating `**/x/` survives the collapse
// and is what forces the repeated subproblems.
//
// The size is measured, not guessed. Removing the memo and leaving the
// collapse in place, on this machine:
//
//	globstars  path segments   calls          unmemoised
//	        8             20     803,860           10 ms
//	        8             40 246,777,526          7.48 s
//	       10             30 151,946,378          8.04 s
//	       10             40 3,189,663,472     1 m 53.8 s
//
// The memoised matcher answers every one of those in under a
// millisecond. Ten and forty gives the deadline a margin of more than
// twenty times against the exponential path while sitting several orders
// of magnitude above the memoised one, so a loaded runner cannot trip it
// and a lost memo cannot pass it. Smaller inputs — including 8 and 20 —
// prove the memo matters by call count but finish far inside any
// wall-clock bound, which is how the previous version of this test came
// to be green against a matcher with no memo at all.
func TestGlob_RepeatedGlobstarsStayBounded(t *testing.T) {
	pattern := "a/" + strings.Repeat("**/x/", 10) + "never"
	rel := "a/" + strings.Repeat("x/", 40) + "q"

	// Guard the guard: if a future change makes these collapse too, the
	// timing assertion below stops testing anything.
	segs := globPatternSegments(pattern)
	globstars := 0
	for _, s := range segs {
		if s == "**" {
			globstars++
		}
	}
	require.Greaterf(t, globstars, 4,
		"the adversarial pattern collapsed to %v — it no longer reaches the memo", segs)

	done := make(chan bool, 1)
	start := time.Now()
	go func() { done <- CompileGlob(pattern).Match(rel) }()

	select {
	case got := <-done:
		assert.False(t, got, "the path does not end in `never`, so this must not match")
		assert.Lessf(t, time.Since(start), 5*time.Second,
			"CompileGlob(%q).Match(...) took %s — the globstar walk is enumerating again",
			pattern, time.Since(start))
	case <-time.After(5 * time.Second):
		t.Fatalf("CompileGlob(%q).Match(...) did not finish within 5s — "+
			"a user-supplied glob can pin a daemon core", pattern)
	}
}

// TestGlob_GlobstarGateIgnoresNonSegmentStars pins what counts
// as a globstar for the entry gate. `a**b` is two ordinary stars to
// path.Match, not a whole-segment `**`, so it must not pull a pattern into
// the walk — the gate has to agree with globPatternSegments about that or
// the two disagree on which patterns the rewrite applies to.
func TestGlob_GlobstarGateIgnoresNonSegmentStars(t *testing.T) {
	for _, pattern := range []string{"**", "**/x.go", "a/**", "a/**/b"} {
		assert.Truef(t, patternHasGlobstarSegment(pattern),
			"%q carries a whole-segment globstar", pattern)
		assert.Truef(t, hasGlobstarSegment(strings.Split(pattern, "/")),
			"%q: the gate and the split must agree", pattern)
	}
	for _, pattern := range []string{"a**b", "a**b/c", "*", "a/*", "a/*.go", "a**"} {
		assert.Falsef(t, patternHasGlobstarSegment(pattern),
			"%q has no whole-segment globstar", pattern)
		assert.Falsef(t, hasGlobstarSegment(strings.Split(pattern, "/")),
			"%q: the gate and the split must agree", pattern)
	}

	// `a**b` still behaves as an ordinary segment glob.
	assert.True(t, CompileGlob("a**b").Match("axxb"))
	assert.False(t, CompileGlob("a**b").Match("a/x/b"))
}

// TestGlob_NonGlobstarPatternDoesNotEnterTheWalk binds what
// the benchmark above only reports. A benchmark is not run by CI and
// nothing fails when its numbers regress, so the gate itself is asserted here.
// The fixture must be within the admission bounds; otherwise CompileGlob
// rejects it before the globstar gate is reached.
func TestGlob_NonGlobstarPatternDoesNotEnterTheWalk(t *testing.T) {
	pattern := strings.Repeat("segment/", 63) + "*"
	rel := strings.Repeat("segment/", 39) + "leaf.go"

	require.False(t, patternHasGlobstarSegment(pattern),
		"the fixture must have no whole-segment globstar, or it proves nothing")
	compiled := CompileGlob(pattern)
	require.False(t, compiled.TooComplex(),
		"the fixture must be admitted so the globstar gate is exercised")
	assert.Nil(t, compiled.segments,
		"a pattern with no whole-segment globstar must not compile a segment walk")
	require.False(t, CompileGlob(pattern).Match(rel),
		"the deliberately shallower path must not match")
}
