package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// rustCallTargetCounts counts EdgeCalls per target; rustCallTargets
// collapses duplicates into a map, which cannot show them.
func rustCallTargetCounts(t *testing.T, src string) map[string]int {
	t.Helper()
	e := NewRustExtractor()
	result, err := e.Extract("probe.rs", []byte(src))
	require.NoError(t, err)
	out := map[string]int{}
	for _, ed := range result.Edges {
		if ed.Kind == graph.EdgeCalls {
			out[ed.To]++
		}
	}
	return out
}

func TestRsExtractor_MatchesMacroExtractsExpressionCall(t *testing.T) {
	calls := rustCallTargets(t, `fn do_it() -> Option<u32> { None }
fn f() {
    let _ = matches!(do_it(), Some(_));
}
`)
	require.Contains(t, calls, "unresolved::do_it",
		"the expression of matches! is evaluated, so its call must be recorded")
	assert.Equal(t, "matches", calls["unresolved::do_it"].Meta["via_macro"],
		"the site is labelled with the macro it was recovered from")
	assert.NotContains(t, calls, "unresolved::Some",
		"Some(_) in the pattern is a constructor, not a call")
}

func TestRsExtractor_AssertMatchesVariantsExtractExpressionCalls(t *testing.T) {
	calls := rustCallTargets(t, `fn do_it() -> Option<u32> { None }
fn f() {
    assert_matches!(do_it(), Some(_));
    debug_assert_matches!(do_it(), Some(_));
}
`)
	require.Contains(t, calls, "unresolved::do_it")
	assert.NotContains(t, calls, "unresolved::Some",
		"the pattern of an assert variant is not scanned for calls")
	assert.NotContains(t, calls, "unresolved::Ok")
}

func TestRsExtractor_MatchMacroGuardCalls(t *testing.T) {
	calls := rustCallTargets(t, `struct S;
fn ready(v: u32) -> bool { v > 0 }
fn f(x: Option<u32>, s: &S) {
    let _ = matches!(x, Some(v) if ready(v) && s.is_ready());
}
`)
	require.Contains(t, calls, "unresolved::ready",
		"a plain call in the guard is a real call")
	assert.Equal(t, "matches", calls["unresolved::ready"].Meta["via_macro"])
	require.Contains(t, calls, "unresolved::*.is_ready",
		"a method call in the guard keeps its selector shape")
	assert.Equal(t, "matches", calls["unresolved::*.is_ready"].Meta["via_macro"])
	assert.NotContains(t, calls, "unresolved::Some")
}

func TestRsExtractor_MatchMacroNestedInsideAssert(t *testing.T) {
	calls := rustCallTargets(t, `fn do_it() -> Option<u32> { None }
fn f() {
    assert!(matches!(do_it(), Some(_)));
    debug_assert!(matches!(do_it(), Some(_)));
}
`)
	require.Contains(t, calls, "unresolved::do_it",
		"a matches! nested in an assertion macro still yields its expression call")
	assert.Equal(t, "matches", calls["unresolved::do_it"].Meta["via_macro"],
		"provenance names the innermost macro the site was recovered from")
	require.Contains(t, calls, "unresolved::matches",
		"the nested matches! invocation itself is recorded")
	assert.NotContains(t, calls, "unresolved::Some")

	counts := rustCallTargetCounts(t, `fn do_it() -> Option<u32> { None }
fn f() { assert!(matches!(do_it(), Some(_))); }
`)
	assert.Equal(t, 1, counts["unresolved::do_it"],
		"descending into the nested macro must not record the site twice")
}

func TestRsExtractor_MatchMacroQualifiedPathCall(t *testing.T) {
	calls := rustCallTargets(t, `fn f() {
    let _ = matches!(crate::helpers::do_it(), Some(_));
    let _ = matches!(helpers::make(), Some(_));
}
`)
	require.Contains(t, calls, "unresolved::do_it")
	assert.Equal(t, "crate::helpers::do_it", calls["unresolved::do_it"].Meta["rust_path"],
		"the full qualified path survives recovery from the token tree")
	require.Contains(t, calls, "unresolved::make")
	assert.Equal(t, "helpers::make", calls["unresolved::make"].Meta["rust_path"])
}

func TestRsExtractor_MatchMacroGenericAndScopedCalls(t *testing.T) {
	calls := rustCallTargets(t, `fn f() {
    let _ = matches!(parse::<Vec<u32>, String>("3"), Some(_));
    let _ = matches!(<Wrapper<String, u32>>::build(), Some(_));
}
`)
	require.Contains(t, calls, "unresolved::parse",
		"a turbofish call whose generic arguments contain a comma is one call")
	require.Contains(t, calls, "unresolved::build",
		"a scoped call whose self type contains a comma is still reached")
	assert.NotContains(t, calls, "unresolved::Vec")
	assert.NotContains(t, calls, "unresolved::String",
		"generic arguments are types, not calls")
	assert.NotContains(t, calls, "unresolved::Wrapper")
	assert.NotContains(t, calls, "unresolved::Some")
}

func TestRsExtractor_MatchMacroPatternConstructorsAreNotCalls(t *testing.T) {
	calls := rustCallTargets(t, `fn f(x: Option<Result<u32, u32>>) {
    let _ = matches!(x, Some(Ok(_)));
    let _ = matches!(x, Some(Wrapper(Inner(_))));
    let _ = cfg!(any(unix, windows));
}
`)
	assert.NotContains(t, calls, "unresolved::Some")
	assert.NotContains(t, calls, "unresolved::Ok")
	assert.NotContains(t, calls, "unresolved::Wrapper",
		"a tuple-struct pattern constructor is not a call")
	assert.NotContains(t, calls, "unresolved::Inner",
		"a nested pattern constructor is not a call")
	assert.NotContains(t, calls, "unresolved::any",
		"cfg! still holds a predicate, not expressions")
}

func TestRsExtractor_UnrelatedMacrosStillScannedAlongsideMatches(t *testing.T) {
	calls := rustCallTargets(t, `fn helper() -> u32 { 1 }
fn f(x: Option<u32>) {
    let _ = matches!(x, Some(_));
    let v = vec![helper()];
    println!("{}", helper());
    assert_eq!(helper(), 1);
}
`)
	require.Contains(t, calls, "unresolved::helper",
		"ordinary expression macros keep their recovered calls")
}

func TestRsExtractor_MatchMacroShadowedCalleeStaysLocal(t *testing.T) {
	calls := rustCallTargets(t, `fn f(do_it: fn() -> Option<u32>) {
    let _ = matches!(do_it(), Some(_));
}
`)
	assert.NotContains(t, calls, "unresolved::do_it",
		"a parameter shadowing the callee name must not resolve to a global function")
	require.Contains(t, calls, "unresolved::rust_local_callable::do_it",
		"the shadowed call is kept as a local-callable site")
}

func TestRsExtractor_MatchMacroPatternBoundGuardCalleeNotGlobal(t *testing.T) {
	calls := rustCallTargets(t, `fn check() -> bool { true }
fn ready(b: bool) -> bool { b }
fn other() -> bool { true }
fn f(x: Option<fn() -> bool>) {
    let _ = matches!(x, Some(check) if check() && ready(check()) && other());
}
`)
	assert.NotContains(t, calls, "unresolved::check",
		"check in the guard is the pattern binding, not the global function, at any nesting")
	assert.NotContains(t, calls, "unresolved::rust_local_callable::check",
		"no edge at all is minted for the shadowed guard callee")
	require.Contains(t, calls, "unresolved::ready")
	require.Contains(t, calls, "unresolved::other",
		"an unshadowed guard callee is still recorded")
}

func TestRsExtractor_AssertMatchesFormatArgumentsAreScanned(t *testing.T) {
	calls := rustCallTargets(t, `fn do_it() -> Option<u32> { None }
fn describe() -> u32 { 0 }
fn f() {
    assert_matches!(do_it(), Some(_) if ready(), "got {:?}", describe());
}
fn ready() -> bool { true }
`)
	require.Contains(t, calls, "unresolved::do_it")
	require.Contains(t, calls, "unresolved::ready",
		"the guard of an assert variant is scanned")
	require.Contains(t, calls, "unresolved::describe",
		"format arguments after the guard are expressions")
	assert.NotContains(t, calls, "unresolved::Some")
}

func TestRsExtractor_MatchMacroCastGenericComma(t *testing.T) {
	// A cast to a generic type in the expression: the comma inside
	// Wrap<A, B> is not the expression/pattern separator, so the
	// pattern constructor Wrap(_) must not be scanned as a call.
	calls := rustCallTargets(t, `fn do_it() -> u32 { 0 }
fn f(x: u32) {
    let _ = matches!(do_it() as Wrap<A, B>, Wrap(_));
}
`)
	require.Contains(t, calls, "unresolved::do_it",
		"the cast expression's call is recorded")
	assert.NotContains(t, calls, "unresolved::Wrap",
		"the pattern constructor after a generic cast is not a call")

	// Scoped cast path, with and without generic arguments on the
	// associated segment.
	calls = rustCallTargets(t, `fn do_it() -> u32 { 0 }
fn f(x: u32) {
    let _ = matches!(do_it() as <Wrap<A, B>>::Out, Wrap(_));
    let _ = matches!(do_it() as <Wrap>::Out<A, B>, Wrap(_));
}
`)
	require.Contains(t, calls, "unresolved::do_it")
	assert.NotContains(t, calls, "unresolved::Wrap",
		"a scoped cast path does not expose the pattern constructor")

	// Distinct from a comparison applied to a cast result: the `<`
	// here compares, so limit() is in the expression segment and the
	// separator comma after it still ends the expression.
	calls = rustCallTargets(t, `fn limit() -> u32 { 0 }
fn f(x: u32) {
    let _ = matches!(x as Wrap < limit(), Wrap(_));
}
`)
	require.Contains(t, calls, "unresolved::limit",
		"a comparison after a cast keeps the following call in the expression")
	assert.NotContains(t, calls, "unresolved::Wrap",
		"the pattern constructor after a cast comparison is not a call")
}
