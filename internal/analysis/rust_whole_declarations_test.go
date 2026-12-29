package analysis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/resolver"
)

// Fixtures are real extracted Rust: trait_decl members, trait_override
// edges bound by ResolveRustScopeCalls (inside rustTraitGraph), and
// generic-bound callers bound to the trait declaration, the same shape
// resolver/rust_scope_seed_test.go pins for measure<T: Named>.

const rustWholeTraitSource = `pub trait Store {
    fn get(&self, id: u64) -> String;
    fn label(&self) -> String { String::new() }
}
pub struct Mem;
pub struct Disk;
impl Store for Mem {
    fn get(&self, id: u64) -> String { String::new() }
}
impl Store for Disk {
    fn get(&self, id: u64) -> String { String::new() }
}
pub fn fetch<S: Store>(s: S, id: u64) -> String { s.get(id) }
pub fn fetch_label<S: Store>(s: S) -> String { s.label() }
`

// Derive evidence hangs off resolved type-use edges (typed_as / returns /
// references), which only the generic resolver rebinds to the type node;
// mirror the production pipeline for that fixture.
func verifyRustWholeResolved(t *testing.T, src string) func(string, string) *VerifyResult {
	t.Helper()
	g := graph.New()
	extracted, err := languages.NewRustExtractor().Extract("src/lib.rs", []byte(src))
	require.NoError(t, err)
	if extracted.Tree != nil {
		defer extracted.Tree.Close()
	}
	g.AddBatch(extracted.Nodes, extracted.Edges)
	resolver.New(g).ResolveAll()
	resolver.ResolveRustScopeCalls(g)
	engine := query.NewEngine(g)
	return func(id, proposal string) *VerifyResult {
		return VerifyChanges(g, engine, []SignatureChange{{SymbolID: id, NewSignature: proposal}})
	}
}

func verifyRustWholeTrait(t *testing.T, src string) func(string, string) *VerifyResult {
	t.Helper()
	g := rustTraitGraph(t, map[string]string{"src/lib.rs": src})
	engine := query.NewEngine(g)
	return func(id, proposal string) *VerifyResult {
		return VerifyChanges(g, engine, []SignatureChange{{SymbolID: id, NewSignature: proposal}})
	}
}

func rustWholeViolations(r *VerifyResult, kind string) []ContractViolation {
	var out []ContractViolation
	for _, v := range r.Violations {
		if v.Kind == kind {
			out = append(out, v)
		}
	}
	return out
}

func TestVerifyChanges_RustWholeTraitRequiredAddition(t *testing.T) {
	verify := verifyRustWholeTrait(t, rustWholeTraitSource)
	const traitID = "src/lib.rs::Store"

	r := verify(traitID, `pub trait Store {
    fn get(&self, id: u64) -> String;
    fn label(&self) -> String { String::new() }
    fn size(&self) -> usize;
}`)
	impls := rustWholeViolations(r, "interface_violation")
	require.Len(t, impls, 2, "%+v", r.Violations)
	for _, v := range impls {
		require.Contains(t, v.Description, "new required method size")
	}
	require.False(t, r.Clean)
	require.GreaterOrEqual(t, r.CheckedImpls, 2)

	// A default-provided addition breaks no implementor.
	r = verify(traitID, `pub trait Store {
    fn get(&self, id: u64) -> String;
    fn label(&self) -> String { String::new() }
    fn name(&self) -> String { String::new() }
}`)
	require.Empty(t, r.Violations, "%+v", r.Violations)
	require.Empty(t, r.Errors, "%v", r.Errors)
	require.True(t, r.Clean, "%+v", r)
}

func TestVerifyChanges_RustWholeTraitDefaultTransitions(t *testing.T) {
	verify := verifyRustWholeTrait(t, rustWholeTraitSource)
	const traitID = "src/lib.rs::Store"

	// Default -> required: neither implementor overrides label.
	r := verify(traitID, `pub trait Store {
    fn get(&self, id: u64) -> String;
    fn label(&self) -> String;
}`)
	impls := rustWholeViolations(r, "interface_violation")
	require.Len(t, impls, 2, "%+v", r.Violations)
	for _, v := range impls {
		require.Contains(t, v.Description, "relied on the default method label")
	}
	require.False(t, r.Clean)

	// Required -> default with unchanged parameters breaks nobody.
	r = verify(traitID, `pub trait Store {
    fn get(&self, id: u64) -> String { String::new() }
    fn label(&self) -> String { String::new() }
}`)
	require.Empty(t, r.Violations, "%+v", r.Violations)
	require.Empty(t, r.Errors, "%v", r.Errors)
	require.True(t, r.Clean, "%+v", r)
}

func TestVerifyChanges_RustWholeTraitSignatureChange(t *testing.T) {
	verify := verifyRustWholeTrait(t, rustWholeTraitSource)
	const traitID = "src/lib.rs::Store"

	r := verify(traitID, `pub trait Store {
    fn get(&self, id: u32) -> String;
    fn label(&self) -> String { String::new() }
}`)
	require.Len(t, rustWholeViolations(r, "interface_violation"), 2, "%+v", r.Violations)
	callers := rustWholeViolations(r, "caller_mismatch")
	require.Len(t, callers, 1, "%+v", r.Violations)
	require.Equal(t, "src/lib.rs::fetch", callers[0].SymbolID)
	require.Contains(t, callers[0].Description, "parameter 1 type changed from u64 to u32")
	require.False(t, r.Clean)

	r = verify(traitID, `pub trait Store {
    fn get(&self, id: u64, shard: u8) -> String;
    fn label(&self) -> String { String::new() }
}`)
	require.Len(t, rustWholeViolations(r, "interface_violation"), 2, "%+v", r.Violations)
	callers = rustWholeViolations(r, "caller_mismatch")
	require.Len(t, callers, 1, "%+v", r.Violations)
	require.Contains(t, callers[0].Description, "parameter count changed from 1 to 2")
}

func TestVerifyChanges_RustWholeTraitRemoval(t *testing.T) {
	verify := verifyRustWholeTrait(t, rustWholeTraitSource)
	const traitID = "src/lib.rs::Store"

	// Removing the default method breaks its trait-bound caller; the
	// implementors never overrode it, so they are not flagged.
	r := verify(traitID, `pub trait Store {
    fn get(&self, id: u64) -> String;
}`)
	require.Empty(t, rustWholeViolations(r, "interface_violation"), "%+v", r.Violations)
	callers := rustWholeViolations(r, "caller_mismatch")
	require.Len(t, callers, 1, "%+v", r.Violations)
	require.Equal(t, "src/lib.rs::fetch_label", callers[0].SymbolID)
	require.Contains(t, callers[0].Description, "calls removed trait method label")

	// Removing a required method breaks every implementor providing it
	// plus the declaration's callers.
	r = verify(traitID, `pub trait Store {
    fn label(&self) -> String { String::new() }
}`)
	require.Len(t, rustWholeViolations(r, "interface_violation"), 2, "%+v", r.Violations)
	for _, v := range rustWholeViolations(r, "interface_violation") {
		require.Contains(t, v.Description, "no longer declares method get")
	}
	callers = rustWholeViolations(r, "caller_mismatch")
	require.Len(t, callers, 1, "%+v", r.Violations)
	require.Contains(t, callers[0].Description, "calls removed trait method get")
	require.False(t, r.Clean)
}

func TestVerifyChanges_RustWholeTraitUnverifiedEvidence(t *testing.T) {
	// Required addition with zero verified implementors is unverified,
	// never a clean pass.
	verify := verifyRustWholeTrait(t, "pub trait Solo { fn run(&self); }\npub fn use_solo<S: Solo>(s: S) { s.run(); }\n")
	r := verify("src/lib.rs::Solo", "pub trait Solo { fn run(&self); fn extra(&self); }")
	require.Empty(t, r.Violations, "%+v", r.Violations)
	require.False(t, r.Clean)
	require.Contains(t, strings.Join(r.Errors, "\n"), "no indexed implementors were verified")

	// Return-only change: parameters still match every implementor and
	// caller, but return compatibility is not verified by this pass.
	verify = verifyRustWholeTrait(t, rustWholeTraitSource)
	r = verify("src/lib.rs::Store", `pub trait Store {
    fn get(&self, id: u64) -> u32;
    fn label(&self) -> String { String::new() }
}`)
	require.Empty(t, r.Violations, "%+v", r.Violations)
	require.False(t, r.Clean)
	require.Contains(t, strings.Join(r.Errors, "\n"), "return type of method get changed")
}

func TestVerifyChanges_RustWholeTraitUnchangedAndMalformed(t *testing.T) {
	verify := verifyRustWholeTrait(t, rustWholeTraitSource)
	const traitID = "src/lib.rs::Store"

	r := verify(traitID, `pub trait Store {
    fn get(&self, id: u64) -> String;
    fn label(&self) -> String { String::new() }
}`)
	require.Empty(t, r.Violations, "%+v", r.Violations)
	require.Empty(t, r.Errors, "%v", r.Errors)
	require.True(t, r.Clean, "%+v", r)

	for _, proposal := range []string{
		"pub trait Store { fn get(&self, id: u64) -> String;",
		"pub trait Other { fn get(&self, id: u64) -> String; }",
		"fn get(&self, id: u64) -> String;",
		"",
	} {
		r := verify(traitID, proposal)
		require.Empty(t, r.Violations, proposal)
		require.False(t, r.Clean, proposal)
		require.NotEmpty(t, r.Errors, proposal)
		require.Contains(t, r.Errors[0], "whole-trait verification incomplete", proposal)
	}
}

// Hand-built graphs pin the incomplete-evidence paths real extraction
// cannot produce once the parser stamp exists: declarations recorded
// before rust_trait_has_default was stamped, and duplicate member names.
func TestVerifyChanges_RustWholeTraitAmbiguousEvidence(t *testing.T) {
	verify := func(g *graph.Graph, proposal string) *VerifyResult {
		return VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: "src/lib.rs::Store", NewSignature: proposal}})
	}
	newGraph := func() *graph.Graph {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "src/lib.rs::Store", Kind: graph.KindInterface, Name: "Store", Language: "rust", FilePath: "src/lib.rs"})
		g.AddNode(&graph.Node{ID: "src/lib.rs::Store.run", Kind: graph.KindMethod, Name: "run", Language: "rust", FilePath: "src/lib.rs",
			Meta: map[string]any{"trait_decl": "true", "receiver": "Store", "signature": "fn run(&self)"}})
		g.AddEdge(&graph.Edge{From: "src/lib.rs::Store.run", To: "src/lib.rs::Store", Kind: graph.EdgeMemberOf})
		g.AddNode(&graph.Node{ID: "src/lib.rs::A", Kind: graph.KindType, Name: "A", Language: "rust", FilePath: "src/lib.rs"})
		g.AddNode(&graph.Node{ID: "src/lib.rs::A.run", Kind: graph.KindMethod, Name: "run", Language: "rust", FilePath: "src/lib.rs",
			Meta: map[string]any{"receiver": "A", "signature": "fn run(&self)"}})
		g.AddEdge(&graph.Edge{From: "src/lib.rs::A.run", To: "src/lib.rs::A", Kind: graph.EdgeMemberOf})
		g.AddEdge(&graph.Edge{From: "src/lib.rs::A.run", To: "src/lib.rs::Store.run", Kind: graph.EdgeOverrides, Meta: map[string]any{"rust_resolution": "trait_override"}})
		g.AddNode(&graph.Node{ID: "src/lib.rs::B", Kind: graph.KindType, Name: "B", Language: "rust", FilePath: "src/lib.rs"})
		g.AddEdge(&graph.Edge{From: "src/lib.rs::B", To: "src/lib.rs::Store", Kind: graph.EdgeImplements, Meta: map[string]any{"via": "impl"}})
		return g
	}

	// No stamp on the indexed declaration: an implementor without an
	// override may rely on a default, so this is incomplete, not proven.
	r := verify(newGraph(), "pub trait Store { fn run(&self); }")
	require.Empty(t, r.Violations, "%+v", r.Violations)
	require.False(t, r.Clean)
	require.Contains(t, strings.Join(r.Errors, "\n"), "no recorded required/default status")

	// A derive-generated implementor cannot be enumerated: a required
	// addition over it is incomplete evidence, not a clean pass and not
	// an invented violation.
	g := newGraph()
	g.AddNode(&graph.Node{ID: "src/lib.rs::C", Kind: graph.KindType, Name: "C", Language: "rust", FilePath: "src/lib.rs"})
	g.AddEdge(&graph.Edge{From: "src/lib.rs::C", To: "src/lib.rs::Store", Kind: graph.EdgeImplements, Meta: map[string]any{"via": "derive"}})
	r = verify(g, "pub trait Store { fn run(&self); fn extra(&self); }")
	require.Contains(t, strings.Join(r.Errors, "\n"), "derive-generated implementations are not enumerated")
	require.False(t, r.Clean)
	for _, v := range r.Violations {
		require.NotContains(t, v.Description, "src/lib.rs::C")
	}

	// Duplicate indexed member names are ambiguous evidence.
	g = newGraph()
	g.AddNode(&graph.Node{ID: "src/lib.rs::Store.run#2", Kind: graph.KindMethod, Name: "run", Language: "rust", FilePath: "src/lib.rs",
		Meta: map[string]any{"trait_decl": "true", "receiver": "Store", "signature": "fn run(&self)"}})
	g.AddEdge(&graph.Edge{From: "src/lib.rs::Store.run#2", To: "src/lib.rs::Store", Kind: graph.EdgeMemberOf})
	r = verify(g, "pub trait Store { fn run(&self); }")
	require.False(t, r.Clean)
	require.Contains(t, strings.Join(r.Errors, "\n"), "duplicate indexed trait method names")
	require.Empty(t, r.Violations, "%+v", r.Violations)
}

const rustWholeDeriveSource = `#[derive(Debug, Clone)]
pub struct Point { pub x: u8 }
#[derive(Debug)]
pub enum Mode { On, Off }
pub fn copy_it(p: &Point) -> Point { <Point as Clone>::clone(p) }
pub fn show<T: std::fmt::Debug>(x: T) {}
pub fn use_mode(m: Mode) { show(m) }
`

func deriveErrors(r *VerifyResult) string {
	var msgs []string
	for _, e := range r.Errors {
		if strings.Contains(e, "proposal removes #[derive") {
			msgs = append(msgs, e)
		}
	}
	return strings.Join(msgs, "\n")
}

func TestVerifyChanges_RustDeriveRemoval(t *testing.T) {
	verify := verifyRustWholeResolved(t, rustWholeDeriveSource)
	const pointID = "src/lib.rs::Point"

	// Proven use of Clone, unproven Debug: one violation, one incomplete.
	r := verify(pointID, "pub struct Point { pub x: u8 }")
	sites := rustWholeViolations(r, "derive_removal")
	require.Len(t, sites, 1, "%+v", r.Violations)
	require.Equal(t, "src/lib.rs::copy_it", sites[0].SymbolID)
	require.Contains(t, sites[0].Description, "#[derive(Clone)]")
	require.Contains(t, deriveErrors(r), "Debug")
	require.False(t, r.Clean)

	// Partial removal with a proven use of the removed trait only: the
	// retained derive produces no derive note at all.
	r = verify(pointID, "#[derive(Debug)]\npub struct Point { pub x: u8 }")
	require.Len(t, rustWholeViolations(r, "derive_removal"), 1, "%+v", r.Violations)
	require.Empty(t, deriveErrors(r), "%v", r.Errors)

	// Retained derives (either order) record nothing, and the fallthrough
	// note says the derives were checked rather than nothing was checked.
	for _, proposal := range []string{
		"#[derive(Debug, Clone)]\npub struct Point { pub x: u8 }",
		"#[derive(Clone, Debug)]\npub struct Point { pub x: u8 }",
		"#[derive(Debug)]\n#[derive(Clone)]\npub struct Point { pub x: u8 }",
	} {
		r := verify(pointID, proposal)
		require.Empty(t, rustWholeViolations(r, "derive_removal"), proposal)
		require.Empty(t, deriveErrors(r), proposal)
		require.NotContains(t, strings.Join(r.Errors, "\n"), "nothing was checked", proposal)
		joined := strings.Join(r.Errors, "\n")
		require.True(t, strings.Contains(joined, "derived traits in the proposal were checked") || strings.Contains(joined, "shape verification incomplete"), proposal)
	}

	// A generic-bound use cannot be proven from call edges: removing the
	// derive is incomplete evidence, never clean, never a guessed site.
	r = verify("src/lib.rs::Mode", "pub enum Mode { On, Off }")
	require.Empty(t, rustWholeViolations(r, "derive_removal"), "%+v", r.Violations)
	require.Contains(t, deriveErrors(r), "Debug")
	require.False(t, r.Clean)

	// Unparseable proposals keep the existing incomplete handling and
	// record no derive verdict.
	r = verify(pointID, "pub struct Point {")
	require.Empty(t, rustWholeViolations(r, "derive_removal"))
	require.False(t, r.Clean)
	require.NotEmpty(t, r.Errors)
}

// A qualified derive (`thiserror::Error`) is indexed under its written
// path: it never binds to the unrelated same-named local `Error` struct,
// and derive-removal verification still recognizes it by its base name.
func TestVerifyChanges_RustQualifiedDeriveRemoval(t *testing.T) {
	src := `#[derive(thiserror::Error)]
pub struct Failure { msg: String }
pub struct Error { day: u32 }
pub fn describe(f: &Failure) -> String { f.msg.clone() }
`
	g := graph.New()
	extracted, err := languages.NewRustExtractor().Extract("src/lib.rs", []byte(src))
	require.NoError(t, err)
	if extracted.Tree != nil {
		defer extracted.Tree.Close()
	}
	g.AddBatch(extracted.Nodes, extracted.Edges)
	resolver.New(g).ResolveAll()
	resolver.ResolveRustScopeCalls(g)

	const failureID = "src/lib.rs::Failure"
	var deriveTo string
	for _, e := range g.GetOutEdges(failureID) {
		if e.Kind == graph.EdgeImplements && e.Meta["via"] == "derive" {
			require.Equal(t, "thiserror::Error", e.Meta["rust_type_path"])
			deriveTo = e.To
		}
	}
	require.True(t, graph.IsUnresolvedTarget(deriveTo),
		"qualified derive must not bind the unrelated local Error struct")

	verify := func(proposal string) *VerifyResult {
		return VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: failureID, NewSignature: proposal}})
	}

	// Retaining the qualified derive records no removal verdict.
	r := verify("#[derive(thiserror::Error)]\npub struct Failure { msg: String }")
	require.Empty(t, rustWholeViolations(r, "derive_removal"), "%+v", r.Violations)
	require.Empty(t, deriveErrors(r), "%v", r.Errors)

	// Removing it is still recognized as a derive removal (incomplete
	// evidence here: no proven use of the Error trait).
	r = verify("pub struct Failure { msg: String }")
	require.Contains(t, deriveErrors(r), "#[derive(Error)]", "%v", r.Errors)
	require.False(t, r.Clean)
}

// A struct with no derives keeps the pre-existing unsupported behaviour
// standalone; this pass must not claim it (the shape check owns it).
func TestVerifyChanges_RustWholeDeclarationPreservesUnsupported(t *testing.T) {
	verify := verifyRustWholeTrait(t, "pub struct Plain { pub x: u8 }\npub fn f(p: Plain) -> u8 { p.x }\n")
	r := verify("src/lib.rs::Plain", "pub struct Plain { pub x: u8, pub y: u8 }")
	require.Empty(t, rustWholeViolations(r, "derive_removal"))
	require.False(t, r.Clean)
	require.NotEmpty(t, r.Errors)

	// Non-Rust interfaces and missing symbols are untouched.
	g := graph.New()
	g.AddNode(&graph.Node{ID: "go.go::Store", Kind: graph.KindInterface, Name: "Store", Language: "go"})
	r = VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: "go.go::Store", NewSignature: "type Store interface{}"}})
	require.False(t, r.Clean)
	require.Contains(t, strings.Join(r.Errors, "\n"), "does not support")
	r = VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: "missing", NewSignature: "pub trait Store {}"}})
	require.Contains(t, strings.Join(r.Errors, "\n"), "symbol not found: missing")
}

func TestVerifyChanges_RustWholeTraitHeaderChanges(t *testing.T) {
	verify := verifyRustWholeTrait(t, `pub trait Store: Clone {
    fn get(&self, id: u64) -> String;
}
pub struct Mem;
impl Store for Mem {
    fn get(&self, id: u64) -> String { String::new() }
}
pub fn fetch<S: Store>(s: S, id: u64) -> String { s.get(id) }
`)
	const traitID = "src/lib.rs::Store"
	r := verify(traitID, "pub trait Store: Clone { fn get(&self, id: u64) -> String; }")
	require.Empty(t, r.Errors, "%v", r.Errors)
	require.True(t, r.Clean, "%+v", r)

	for _, tc := range []struct{ proposal, want string }{
		{"pub trait Store { fn get(&self, id: u64) -> String; }", "trait header changed"},
		{"trait Store: Clone { fn get(&self, id: u64) -> String; }", "trait header changed"},
		{"pub unsafe trait Store: Clone { fn get(&self, id: u64) -> String; }", "trait header changed"},
	} {
		r := verify(traitID, tc.proposal)
		require.Empty(t, r.Violations, tc.proposal)
		require.False(t, r.Clean, tc.proposal)
		joined := strings.Join(r.Errors, "\n")
		require.Contains(t, joined, tc.want, tc.proposal)
		require.NotContains(t, joined, "\x00", tc.proposal)
		require.Contains(t, joined, "pub trait Store", tc.proposal)
	}

	verifyGen := verifyRustWholeTrait(t, `pub trait Gen<T> { fn get(&self, id: T); }
pub struct M;
impl Gen<u64> for M { fn get(&self, id: u64) {} }
`)
	r = verifyGen("src/lib.rs::Gen", "pub trait Gen<T> { fn get(&self, id: T); }")
	require.Empty(t, r.Errors, "%v", r.Errors)
	require.True(t, r.Clean, "%+v", r)
	r = verifyGen("src/lib.rs::Gen", "pub trait Gen { fn get(&self, id: u64); }")
	require.False(t, r.Clean)
	require.Contains(t, strings.Join(r.Errors, "\n"), "trait header changed")

	// Removing a where clause is a header change too; keeping it is clean.
	verifyWhere := verifyRustWholeTrait(t, `pub trait Put<T> where T: Send { fn put(&self, t: T); }
pub struct M;
impl Put<u64> for M { fn put(&self, t: u64) {} }
`)
	r = verifyWhere("src/lib.rs::Put", "pub trait Put<T> where T: Send { fn put(&self, t: T); }")
	require.Empty(t, r.Errors, "%v", r.Errors)
	require.True(t, r.Clean, "%+v", r)
	r = verifyWhere("src/lib.rs::Put", "pub trait Put<T> { fn put(&self, t: T); }")
	require.False(t, r.Clean)
	require.Contains(t, strings.Join(r.Errors, "\n"), "trait header changed")
}

func TestVerifyChanges_RustWholeTraitMethodTextChanges(t *testing.T) {
	verify := verifyRustWholeTrait(t, rustWholeTraitSource)
	const traitID = "src/lib.rs::Store"
	for _, proposal := range []string{
		"pub trait Store { fn get(&mut self, id: u64) -> String; fn label(&self) -> String { String::new() } }",
		"pub trait Store { fn get(self, id: u64) -> String; fn label(&self) -> String { String::new() } }",
		"pub trait Store { unsafe fn get(&self, id: u64) -> String; fn label(&self) -> String { String::new() } }",
		"pub trait Store { async fn get(&self, id: u64) -> String; fn label(&self) -> String { String::new() } }",
		"pub trait Store { fn get(&self, id: u64) -> String where Self: Sized; fn label(&self) -> String { String::new() } }",
	} {
		r := verify(traitID, proposal)
		require.Empty(t, r.Violations, "%s: %+v", proposal, r.Violations)
		require.False(t, r.Clean, proposal)
		require.Contains(t, strings.Join(r.Errors, "\n"), "declaration text changed outside its parameter types", proposal)
	}

	verifyPut := verifyRustWholeTrait(t, `pub trait Put { fn put<T>(&self, t: T); }
pub struct M;
impl Put for M { fn put<T>(&self, t: T) {} }
`)
	r := verifyPut("src/lib.rs::Put", "pub trait Put { fn put<T: Send>(&self, t: T); }")
	require.Empty(t, r.Violations, "%+v", r.Violations)
	require.Contains(t, strings.Join(r.Errors, "\n"), "declaration text changed outside its parameter types")

	r = verifyPut("src/lib.rs::Put", "pub trait Put { fn put<const N: usize>(&self, t: [u8; N]); }")
	require.False(t, r.Clean, "%+v", r)
}

func TestVerifyChanges_RustWholeTraitWhereClauseReturn(t *testing.T) {
	verify := verifyRustWholeTrait(t, `pub trait Put {
    fn put<T>(&self, t: T) where T: Send;
    fn val(&self) -> u64 where Self: Sized;
}
pub struct M;
impl Put for M {
    fn put<T>(&self, t: T) where T: Send {}
    fn val(&self) -> u64 where Self: Sized { 0 }
}
`)
	const proposal = `pub trait Put {
    fn put<T>(&self, t: T) where T: Send;
    fn val(&self) -> u64 where Self: Sized;
}`
	r := verify("src/lib.rs::Put", proposal)
	require.Empty(t, r.Errors, "%v", r.Errors)
	require.True(t, r.Clean, "%+v", r)
}

func TestVerifyChanges_RustWholeTraitAssociatedItemChange(t *testing.T) {
	verify := verifyRustWholeTrait(t, `pub trait Bag {
    type Item;
    fn get(&self) -> u64;
}
pub struct M;
impl Bag for M {
    type Item = u8;
    fn get(&self) -> u64 { 0 }
}
`)
	r := verify("src/lib.rs::Bag", "pub trait Bag { type Item; fn get(&self) -> u64; }")
	require.Empty(t, r.Errors, "%v", r.Errors)
	require.True(t, r.Clean, "%+v", r)

	r = verify("src/lib.rs::Bag", "pub trait Bag { type Item: Clone; fn get(&self) -> u64; }")
	require.Empty(t, r.Violations, "%+v", r.Violations)
	require.False(t, r.Clean)
	require.Contains(t, strings.Join(r.Errors, "\n"), "associated item Item declaration changed")
}
