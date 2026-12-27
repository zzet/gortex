package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func rustVerusExtract(t *testing.T, src, file string) (*parser.ExtractionResult, map[string]*graph.Node) {
	t.Helper()
	e := NewRustExtractor()
	result, err := e.Extract(file, []byte(src))
	require.NoError(t, err)
	byID := map[string]*graph.Node{}
	for _, n := range result.Nodes {
		byID[n.ID] = n
	}
	return result, byID
}

func verusLineOf(src, substr string) int {
	idx := strings.Index(src, substr)
	if idx < 0 {
		return -1
	}
	return strings.Count(src[:idx], "\n") + 1
}

// verusMetaNorm compares clause metadata up to whitespace: the
// stored text is the trimmed original clause, so layout inside it
// is not part of the contract.
func verusMetaNorm(n *graph.Node, key string) string {
	s, _ := n.Meta[key].(string)
	return strings.Join(strings.Fields(s), " ")
}

func verusCallEdge(edges []*graph.Edge, from, to string, line int) *graph.Edge {
	for _, ed := range edges {
		if ed.From == from && ed.To == to && ed.Line == line && ed.Kind == graph.EdgeCalls {
			return ed
		}
	}
	return nil
}

func verusFileNode(t *testing.T, result *parser.ExtractionResult) *graph.Node {
	t.Helper()
	for _, n := range result.Nodes {
		if n.Kind == graph.KindFile {
			return n
		}
	}
	t.Fatal("no file node")
	return nil
}

// Spec/proof/exec functions inside verus! are ordinary declarations
// with ordinary Rust signatures; their mode and contracts ride
// along as metadata, and references to and from them resolve at
// their true lines.
func TestRsVerus_SpecProofExecFunctionsAreDeclarations(t *testing.T) {
	src := `use vstd::prelude::*;

verus! {

pub spec const MAX: u64 = 100;

spec fn is_small(x: u64) -> bool {
    x <= MAX
}

proof fn lemma_small(x: u64)
    requires x <= MAX,
    ensures is_small(x),
{
    assert(is_small(x));
}

exec fn compute(x: u64) -> u64
    requires x < MAX,
    ensures result <= MAX,
    ensures is_small(result),
{
    x + 1
}

pub fn plain(x: u64) -> u64
    requires x > 0,
{
    x
}

}
fn main() {
    let r = compute(5);
}
`
	result, byID := rustVerusExtract(t, src, "checked.rs")
	require.True(t, result.ParseChecked, "fully projected verus! input must stay a checked parse")

	maxConst := byID["checked.rs::MAX"]
	require.NotNil(t, maxConst, "spec const inside verus! must be a node")
	assert.Equal(t, graph.KindConstant, maxConst.Kind)
	assert.Equal(t, "spec", maxConst.Meta["verus"])
	assert.Equal(t, "const", maxConst.Meta["decl"])

	isSmall := byID["checked.rs::is_small"]
	require.NotNil(t, isSmall, "spec fn inside verus! must be a node")
	assert.Equal(t, graph.KindFunction, isSmall.Kind)
	assert.Equal(t, "spec", isSmall.Meta["verus"])
	assert.Equal(t, "fn is_small(x: u64) -> bool", isSmall.Meta["signature"],
		"the stamped signature must be plain Rust so rustparams/VerifyChanges can read it")
	_, hasReturnType := isSmall.Meta["return_type"]
	assert.False(t, hasReturnType,
		"stock Rust extraction does not stamp primitive return types (bool included); Verus fns must match")
	assert.Equal(t, verusLineOf(src, "spec fn is_small"), isSmall.StartLine)
	assert.Equal(t, verusLineOf(src, "x <= MAX")+1, isSmall.EndLine)

	lemma := byID["checked.rs::lemma_small"]
	require.NotNil(t, lemma)
	assert.Equal(t, "proof", lemma.Meta["verus"])
	assert.Equal(t, "fn lemma_small(x: u64)", lemma.Meta["signature"])
	assert.Equal(t, "x <= MAX", verusMetaNorm(lemma, "requires"))
	assert.Equal(t, "is_small(x)", verusMetaNorm(lemma, "ensures"))

	compute := byID["checked.rs::compute"]
	require.NotNil(t, compute, "exec fn inside verus! must be a node")
	assert.Equal(t, "exec", compute.Meta["verus"])
	assert.Equal(t, "fn compute(x: u64) -> u64", compute.Meta["signature"])
	assert.Equal(t, VisibilityPrivate, compute.Meta["visibility"])
	assert.Equal(t, "x < MAX", verusMetaNorm(compute, "requires"))
	assert.Equal(t, "result <= MAX, is_small(result)", verusMetaNorm(compute, "ensures"))

	plain := byID["checked.rs::plain"]
	require.NotNil(t, plain, "an unprefixed fn inside verus! is an ordinary declaration")
	assert.Equal(t, VisibilityPublic, plain.Meta["visibility"])
	assert.Equal(t, "fn plain(x: u64) -> u64", plain.Meta["signature"])
	assert.Equal(t, "x > 0", verusMetaNorm(plain, "requires"))

	param := byID["checked.rs::compute#param:x@0"]
	require.NotNil(t, param, "verus fn parameters must mint param nodes via the stock walk")
	assert.Equal(t, "u64", param.Meta["type"])

	// The spec fn called from the ensures clause: the clause is
	// blanked in the projection, so the call is re-emitted as
	// evidence from the contract range at its true line.
	ensuresLine := verusLineOf(src, "ensures is_small(result)")
	edge := verusCallEdge(result.Edges, "checked.rs::compute", "unresolved::is_small", ensuresLine)
	require.NotNil(t, edge, "a spec fn called from an ensures clause must record a call edge")
	assert.Equal(t, "verus", edge.Meta["via_macro"])

	// A body call inside a proof fn is a stock call edge.
	assertLine := verusLineOf(src, "assert(is_small(x))")
	require.NotNil(t, verusCallEdge(result.Edges, "checked.rs::lemma_small", "unresolved::is_small", assertLine))

	// Ordinary code outside verus! binds to the verus declaration.
	mainLine := verusLineOf(src, "compute(5)")
	require.NotNil(t, verusCallEdge(result.Edges, "checked.rs::main", "unresolved::compute", mainLine),
		"main calling a verus exec fn must record the call")
}

func TestRsVerus_StructTraitImplInsideVerus(t *testing.T) {
	src := `verus! {
pub struct Counter {
    pub n: u64,
    tag: u64,
}

pub trait Bounded {
    spec fn bound(&self) -> u64;
    fn size(&self) -> u64 { self.bound() }
}

impl Counter {
    pub exec fn new() -> Counter
        ensures result.n == 0,
    {
        Counter { n: 0, tag: 0 }
    }
    pub fn incr(&mut self)
        ensures self.n >= 0,
    {
        self.n = self.n + 1;
    }
}

impl Bounded for Counter {
    exec fn bound(&self) -> u64 {
        self.n
    }
}
}
`
	result, byID := rustVerusExtract(t, src, "counter.rs")
	require.True(t, result.ParseChecked)

	counter := byID["counter.rs::Counter"]
	require.NotNil(t, counter, "a struct inside verus! must be a node")
	assert.Equal(t, graph.KindType, counter.Kind)
	assert.Equal(t, VisibilityPublic, counter.Meta["visibility"])

	for _, field := range []string{"n", "tag"} {
		f := byID["counter.rs::Counter."+field]
		require.NotNil(t, f, "struct field %s inside verus! must be a node", field)
		assert.Equal(t, graph.KindField, f.Kind)
		assert.Equal(t, "u64", f.Meta["field_type"])
	}

	bounded := byID["counter.rs::Bounded"]
	require.NotNil(t, bounded, "a trait inside verus! must be a node")
	assert.Equal(t, graph.KindInterface, bounded.Kind)
	// Stock Rust behavior: Meta["methods"] lists trait signature
	// declarations (function_signature_item) only; default methods
	// get their own method nodes but are not listed here.
	assert.Equal(t, []string{"bound"}, bounded.Meta["methods"])

	boundDecl := byID["counter.rs::Bounded.bound"]
	require.NotNil(t, boundDecl, "a trait spec fn declaration must be a method node")
	assert.Equal(t, graph.KindMethod, boundDecl.Kind)
	assert.Equal(t, "true", boundDecl.Meta["trait_decl"])
	assert.Equal(t, "spec", boundDecl.Meta["verus"])
	assert.Equal(t, "fn bound(&self) -> u64", boundDecl.Meta["signature"])

	require.NotNil(t, byID["counter.rs::Bounded.size"], "a trait default fn inside verus! must be a method node")

	newFn := byID["counter.rs::Counter.new"]
	require.NotNil(t, newFn, "an exec constructor inside a verus impl must be a method node")
	assert.Equal(t, graph.KindMethod, newFn.Kind)
	assert.Equal(t, "Counter", newFn.Meta["receiver"])
	assert.Equal(t, "fn new() -> Counter", newFn.Meta["signature"])
	assert.Equal(t, "exec", newFn.Meta["verus"])
	assert.Equal(t, "result.n == 0", verusMetaNorm(newFn, "ensures"))

	incr := byID["counter.rs::Counter.incr"]
	require.NotNil(t, incr)
	assert.Equal(t, "self.n >= 0", verusMetaNorm(incr, "ensures"))

	sizeLine := verusLineOf(src, "self.bound()")
	var sel *graph.Edge
	for _, ed := range result.Edges {
		if ed.From == "counter.rs::Bounded.size" && ed.Kind == graph.EdgeCalls && ed.Line == sizeLine {
			sel = ed
		}
	}
	require.NotNil(t, sel, "self.bound() in a verus trait default must record a selector call")
	assert.Equal(t, "self", sel.Meta["rust_recv"])

	litLine := verusLineOf(src, "Counter { n: 0")
	foundInst := false
	for _, ed := range result.Edges {
		if ed.From == "counter.rs::Counter.new" && ed.Kind == graph.EdgeInstantiates &&
			ed.To == "unresolved::Counter" && ed.Line == litLine {
			foundInst = true
		}
	}
	assert.True(t, foundInst, "a struct literal inside a verus body must record construction")

	foundOverrides, foundImplements := false, false
	for _, ed := range result.Edges {
		if ed.From == "counter.rs::Counter.bound" && ed.Kind == graph.EdgeOverrides &&
			ed.To == "unresolved::Bounded.bound" {
			foundOverrides = true
		}
		if ed.From == "counter.rs::Counter" && ed.Kind == graph.EdgeImplements &&
			ed.To == "unresolved::Bounded" {
			foundImplements = true
		}
	}
	assert.True(t, foundOverrides, "a verus trait impl method must override the trait declaration")
	assert.True(t, foundImplements, "a verus trait impl must record the implements edge")
}

// Verus-only body syntax the projection masks: extensional equality
// and implication operators, assert-by, quantifiers, tracked
// bindings and loop-header invariants. All of it must still parse
// as ordinary Rust so the stock walk sees the declarations and the
// real calls underneath.
func TestRsVerus_BodySyntaxProjection(t *testing.T) {
	src := `verus! {
spec fn helper(x: u64) -> bool { x > 0 }

proof fn lemma(tracked x: u64)
    ensures x === x ==> true,
{
    assert(x === x) by { helper(x); }
    assert(forall|y: u64| y >= 0);
}

exec fn sum(n: u64) -> u64
    ensures result >= 0,
{
    let mut s: u64 = 0;
    for i in 0..n
        invariant s >= 0,
        decreases n - i,
    {
        s = s + i;
    }
    s
}
}
`
	result, byID := rustVerusExtract(t, src, "body.rs")
	require.True(t, result.ParseChecked,
		"masked body syntax must leave a clean Rust parse, file meta: %v", verusFileNode(t, result).Meta)
	require.NotNil(t, byID["body.rs::lemma"])
	require.NotNil(t, byID["body.rs::sum"])
	require.NotNil(t, byID["body.rs::helper"])

	helperLine := verusLineOf(src, "helper(x); }")
	require.NotNil(t, verusCallEdge(result.Edges, "body.rs::lemma", "unresolved::helper", helperLine),
		"the proof call inside assert-by must be attributed to the proof fn")
}

// Contract text is metadata, not signature: the signature stays
// plain Rust while the ensures text — the part a downstream shape
// fold reads — changes with the clause.
func TestRsVerus_ContractTextIsMetadata(t *testing.T) {
	base := `verus! {
exec fn f(x: u64) -> u64
    ensures result == x,
{
    x
}
}
`
	changed := `verus! {
exec fn f(x: u64) -> u64
    ensures result == x + 1,
{
    x
}
}
`
	_, before := rustVerusExtract(t, base, "f.rs")
	_, after := rustVerusExtract(t, changed, "f.rs")
	bf := before["f.rs::f"]
	af := after["f.rs::f"]
	require.NotNil(t, bf)
	require.NotNil(t, af)
	assert.Equal(t, bf.Meta["signature"], af.Meta["signature"],
		"contracts are hidden from the header, so the Rust signature is unchanged")
	assert.Equal(t, "result == x", verusMetaNorm(bf, "ensures"))
	assert.Equal(t, "result == x + 1", verusMetaNorm(af, "ensures"))
}

// Extensional equality (`=~=`/`=~~=`) in spec bodies, and contract
// clauses with `<`/`>` and no trailing comma: the clauses must be
// preserved as metadata, and neither the fn body nor the following
// declaration may be eaten by clause blanking.
func TestRsVerus_ExtensionalEqualityAndClauseBoundaries(t *testing.T) {
	src := `verus! {
pub open spec fn agrees(x: u64) -> bool { x =~= 1 }
spec fn agrees2(x: u64) -> bool { x =~~= 2 }
spec fn bounded(x: u64) -> bool
    requires x > 0
    ensures x < limit
{
    x < limit
}
spec fn check(x: u64) -> bool
    ensures agrees(x)
{
    agrees(x)
}
spec const limit: u64 = 10;
}
`
	result, byID := rustVerusExtract(t, src, "agree.rs")
	require.True(t, result.ParseChecked,
		"extensional equality and comma-less clauses must project cleanly, file meta: %v", verusFileNode(t, result).Meta)

	agrees := byID["agree.rs::agrees"]
	require.NotNil(t, agrees, "pub open spec fn must be a declaration")
	assert.Equal(t, "spec", agrees.Meta["verus"])
	assert.Equal(t, "fn agrees(x: u64) -> bool", agrees.Meta["signature"])
	require.NotNil(t, byID["agree.rs::agrees2"], "=~~= must project like =~=")

	bounded := byID["agree.rs::bounded"]
	require.NotNil(t, bounded, "a fn whose last clause has no trailing comma must survive")
	assert.Equal(t, "x > 0", verusMetaNorm(bounded, "requires"))
	assert.Equal(t, "x < limit", verusMetaNorm(bounded, "ensures"))

	check := byID["agree.rs::check"]
	require.NotNil(t, check, "the declaration after a comma-less clause must not be eaten")
	assert.Equal(t, "agrees(x)", verusMetaNorm(check, "ensures"))

	limit := byID["agree.rs::limit"]
	require.NotNil(t, limit, "the declaration after the clause-bearing fns must survive")
	assert.Equal(t, "spec", limit.Meta["verus"])

	ensuresLine := verusLineOf(src, "ensures agrees(x)")
	require.NotNil(t, verusCallEdge(result.Edges, "agree.rs::check", "unresolved::agrees", ensuresLine),
		"the contract call must be evidence at the ensures line")
	// The body call site is the `agrees(x)` line inside check's
	// block (the "{" line plus one).
	bodyLine := verusLineOf(src, "{\n    agrees(x)") + 1
	require.NotNil(t, verusCallEdge(result.Edges, "agree.rs::check", "unresolved::agrees", bodyLine))
}

func TestRsVerus_NegativeControls(t *testing.T) {
	src := `verus! {
// spec fn ghost_comment() {}
spec fn is_nonneg(x: i64) -> bool {
    x >= 0
}

proof fn lemma(x: i64)
    ensures forall|y: i64| y >= 0 ==> is_nonneg(y),
{
    let s = "spec fn ghost_string() {}";
    lemma();
}

some_macro! {
    fn ghost_macro() {}
}
}
fn normal() {}
`
	result, _ := rustVerusExtract(t, src, "neg.rs")
	require.True(t, result.ParseChecked)

	names := map[string]bool{}
	for _, n := range result.Nodes {
		names[n.Name] = true
	}
	assert.True(t, names["is_nonneg"])
	assert.True(t, names["lemma"])
	assert.True(t, names["normal"], "ordinary Rust outside verus! must be unaffected")
	for _, ghost := range []string{"ghost_comment", "ghost_string", "ghost_macro"} {
		assert.False(t, names[ghost], "%s must not become a declaration", ghost)
	}

	lemmaLine := verusLineOf(src, "lemma();")
	require.NotNil(t, verusCallEdge(result.Edges, "neg.rs::lemma", "unresolved::lemma", lemmaLine),
		"a call inside a proof body must be attributed to the proof fn at its own line")

	// The quantifier's body call inside the ensures clause is
	// contract evidence from lemma.
	ensuresLine := verusLineOf(src, "is_nonneg(y)")
	require.NotNil(t, verusCallEdge(result.Edges, "neg.rs::lemma", "unresolved::is_nonneg", ensuresLine),
		"calls inside a quantified ensures clause must be attributed to the declaring fn")
}

// A verus! that is not a brace block at item level is not projected:
// its contents stay invisible and the file is flagged incomplete
// instead of looking clean.
func TestRsVerus_UnsupportedVerusFormFlagsIncomplete(t *testing.T) {
	src := `verus!(spec fn bad() {})
fn normal() {}
`
	result, byID := rustVerusExtract(t, src, "unsup.rs")
	assert.False(t, result.ParseChecked, "an unprojected verus! block must not look like a clean parse")
	assert.NotEqual(t, nil, byID["unsup.rs::normal"], "ordinary Rust outside verus! is still extracted")
	_, bad := byID["unsup.rs::bad"]
	assert.False(t, bad, "declarations inside an unprojected verus! must not be invented")

	fileNode := verusFileNode(t, result)
	assert.Equal(t, true, fileNode.Meta["rust_verus_incomplete"])
	assert.Equal(t, "partial", fileNode.Meta["parse_health"])
}

func TestRsVerus_LocalVerusInBodyIsNotProjected(t *testing.T) {
	src := `fn main() {
    verus! {
        spec fn inner() {}
    }
}
`
	result, byID := rustVerusExtract(t, src, "nested.rs")
	_, inner := byID["nested.rs::inner"]
	assert.False(t, inner, "a verus! block inside a function body holds statements, not file declarations")
	assert.False(t, result.ParseChecked, "a local verus! block must flag the file incomplete")
	assert.Equal(t, true, verusFileNode(t, result).Meta["rust_verus_incomplete"])
}

func TestRsVerus_ArbitraryMacroBlockIsNotProjected(t *testing.T) {
	src := `other_macro! {
    fn phantom() {}
}
fn real_fn() {}
`
	result, byID := rustVerusExtract(t, src, "other.rs")
	_, phantom := byID["other.rs::phantom"]
	assert.False(t, phantom, "only a macro literally named verus may be projected")
	assert.NotNil(t, byID["other.rs::real_fn"])
	assert.True(t, result.ParseChecked, "an ordinary macro block must not taint the file verdict")
}

func TestRsVerus_TwoFunctionsOnOneLine(t *testing.T) {
	_, byID := rustVerusExtract(t, `verus!{ spec fn a() {} spec fn b() {} }`, "oneline.rs")
	assert.NotNil(t, byID["oneline.rs::a"])
	assert.NotNil(t, byID["oneline.rs::b"],
		"two verus functions sharing a line must both be extracted")
}

// Both legitimate spellings project: the fully qualified
// `vstd::prelude::verus!` with an optional leading `::`, including
// formatting gaps around the path separators.
func TestRsVerus_QualifiedSpellingsAccepted(t *testing.T) {
	src := `::vstd::prelude::verus! {
    spec fn qualified_a(x: u64) -> bool { x > 0 }
}
vstd :: prelude :: verus ! {
    spec fn qualified_b(x: u64) -> bool { x > 0 }
}
`
	result, byID := rustVerusExtract(t, src, "qualified.rs")
	require.True(t, result.ParseChecked,
		"both vstd::prelude spellings must project cleanly, file meta: %v", verusFileNode(t, result).Meta)
	a := byID["qualified.rs::qualified_a"]
	require.NotNil(t, a, "leading-:: vstd::prelude::verus! must be projected")
	assert.Equal(t, "spec", a.Meta["verus"])
	assert.Equal(t, "fn qualified_a(x: u64) -> bool", a.Meta["signature"])
	b := byID["qualified.rs::qualified_b"]
	require.NotNil(t, b, "spaced vstd :: prelude :: verus ! must be projected")
	assert.Equal(t, "spec", b.Meta["verus"])
	assert.Equal(t, "fn qualified_b(x: u64) -> bool", b.Meta["signature"])
}

// An unrelated crate's `verus!` is not Verus: its payload stays an
// opaque macro body whether it looks like valid items or not, no
// declarations are recovered from it, and the file is not flagged.
func TestRsVerus_UnrelatedQualifiedVerusRejected(t *testing.T) {
	src := `other_crate::verus! {
    spec fn phantom(x: u64) -> bool { x > 0 }
}
other_crate::verus! {
    fn broken(->) { x => }
}
fn real_fn() {}
`
	result, byID := rustVerusExtract(t, src, "rejected.rs")
	assert.True(t, result.ParseChecked,
		"an unrelated ::verus! macro must keep ordinary macro behavior, file meta: %v", verusFileNode(t, result).Meta)
	_, phantom := byID["rejected.rs::phantom"]
	assert.False(t, phantom, "valid-looking items inside other_crate::verus! must not become declarations")
	_, broken := byID["rejected.rs::broken"]
	assert.False(t, broken, "malformed payload inside other_crate::verus! must not become declarations")
	assert.NotNil(t, byID["rejected.rs::real_fn"], "ordinary Rust in the same file must be extracted normally")
	_, incomplete := verusFileNode(t, result).Meta["rust_verus_incomplete"]
	assert.False(t, incomplete, "rejecting an unrelated macro must not flag the file incomplete")
}

// A single named return must be indistinguishable from the
// ordinary unnamed form: same signature, same return_type meta,
// same return edges, same start line. Tuple named returns keep
// their parens, so only their type tokens are compared.
func TestRsVerus_NamedReturnMatchesOrdinary(t *testing.T) {
	verusSrc := `verus! {
spec fn named_prim(x: u64) -> (r: bool) { x > 0 }
spec fn named_type(x: u64) -> (result: Counter) { Counter { n: x } }
spec fn named_tuple(x: u64) -> (a: u64, b: bool) { (x, true) }
spec fn named_trailing(x: u64) -> (r: u64,) { x }
}
struct Counter { n: u64 }
`
	ordinarySrc := `
fn named_prim(x: u64) -> bool { x > 0 }
fn named_type(x: u64) -> Counter { Counter { n: x } }
fn named_tuple(x: u64) -> (u64, bool) { (x, true) }
fn named_trailing(x: u64) -> u64 { x }

struct Counter { n: u64 }
`
	verusResult, verusByID := rustVerusExtract(t, verusSrc, "named.rs")
	ordinaryResult, ordinaryByID := rustVerusExtract(t, ordinarySrc, "named.rs")
	require.True(t, verusResult.ParseChecked, "named-return projection must parse cleanly")
	require.True(t, ordinaryResult.ParseChecked)

	returnTargets := func(result *parser.ExtractionResult, fromID string) []string {
		var targets []string
		for _, ed := range result.Edges {
			if ed.From == fromID && ed.Kind == graph.EdgeReturns {
				targets = append(targets, ed.To)
			}
		}
		return targets
	}
	stripSpace := func(s string) string {
		return strings.Join(strings.Fields(s), "")
	}

	for _, name := range []string{"named_prim", "named_type", "named_trailing"} {
		v := verusByID["named.rs::"+name]
		o := ordinaryByID["named.rs::"+name]
		require.NotNil(t, v, "%s must be extracted from the verus block", name)
		require.NotNil(t, o, "%s must be extracted from ordinary Rust", name)
		assert.Equal(t, o.Meta["signature"], v.Meta["signature"],
			"%s: verus signature must match the ordinary form", name)
		assert.Equal(t, o.Meta["return_type"], v.Meta["return_type"],
			"%s: return_type metadata must match the ordinary form", name)
		assert.Equal(t, returnTargets(ordinaryResult, o.ID), returnTargets(verusResult, v.ID),
			"%s: return edges must match the ordinary form", name)
		assert.Equal(t, o.StartLine, v.StartLine,
			"%s: start line must be the true declaration line in both forms", name)
		assert.Equal(t, o.EndLine, v.EndLine, "%s: end line must match", name)
	}

	// Explicit expectations for the interesting cases.
	assert.Equal(t, "fn named_type(x: u64) -> Counter", verusByID["named.rs::named_type"].Meta["signature"])
	assert.Equal(t, "Counter", verusByID["named.rs::named_type"].Meta["return_type"])
	assert.Equal(t, []string{"unresolved::Counter"},
		returnTargets(verusResult, "named.rs::named_type"))

	tuple := verusByID["named.rs::named_tuple"]
	require.NotNil(t, tuple, "tuple named return must be extracted")
	tupleSig, _ := tuple.Meta["signature"].(string)
	assert.Equal(t, stripSpace("fn named_tuple(x: u64) -> (u64, bool)"),
		stripSpace(tupleSig),
		"tuple named return keeps parens; only whitespace may differ from the ordinary form")
}

func TestRsVerus_OrdinaryRustUntouched(t *testing.T) {
	_, byID := rustVerusExtract(t, "fn greet(name: &str) -> String { String::new() }\n", "plain.rs")
	greet := byID["plain.rs::greet"]
	require.NotNil(t, greet)
	assert.Equal(t, "fn greet(name: &str) -> String", greet.Meta["signature"])
	_, hasVerus := greet.Meta["verus"]
	assert.False(t, hasVerus, "ordinary Rust functions must not gain verus metadata")
}
