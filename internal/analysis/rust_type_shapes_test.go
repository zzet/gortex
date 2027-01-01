package analysis

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/resolver"
)

func rustShapeFixture(t *testing.T, src, name string) func(string) *VerifyResult {
	t.Helper()
	verify := rustShapeFiles(t, map[string]string{"src/lib.rs": src})
	return func(proposal string) *VerifyResult {
		return verify("src/lib.rs::"+name, proposal)
	}
}

func rustShapeFiles(t *testing.T, files map[string]string) func(string, string) *VerifyResult {
	t.Helper()
	g := graph.New()
	for path, src := range files {
		extracted, err := languages.NewRustExtractor().Extract(path, []byte(src))
		require.NoError(t, err)
		if extracted.Tree != nil {
			defer extracted.Tree.Close()
		}
		g.AddBatch(extracted.Nodes, extracted.Edges)
	}
	resolver.New(g).ResolveAll()
	resolver.ResolveRustScopeCalls(g)
	engine := query.NewEngine(g)
	return func(id, proposal string) *VerifyResult {
		return VerifyChanges(g, engine, []SignatureChange{{SymbolID: id, NewSignature: proposal}})
	}
}

func rustShapeViolations(t *testing.T, r *VerifyResult) []string {
	t.Helper()
	require.False(t, r.Clean)
	require.Len(t, r.Errors, 1)
	require.Contains(t, r.Errors[0], "incomplete")
	require.Contains(t, r.Errors[0], "relations.references")
	var sites []string
	for _, v := range r.Violations {
		require.Equal(t, "src/lib.rs", v.FilePath)
		sites = append(sites, fmt.Sprintf("%s:%d %s", v.Name, v.Line, v.Kind))
	}
	return sites
}

func TestVerifyChanges_RustShapeStruct(t *testing.T) {
	verify := rustShapeFixture(t, `pub struct Packet { pub tag: u8, pub data: (u8, u8) }
impl Packet {
    fn new(tag: u8) -> Self { Self { tag, data: (0, 0) } }
}
fn make(tag: u8) -> Packet {
    let _a = Packet { tag, data: (1, 2) };
    Packet { tag: 3, data: (4, 5) }
}
fn read(packet: Packet) {
    let Packet { tag: _, data: (.., _) } = packet;
    let Packet { tag, .. } = packet;
    let _copy = Packet { tag, ..packet };
    let _factory = Packet::new(tag);
}
fn unrelated(tag: u8) -> u8 { tag }`, "Packet")
	r := verify(`pub struct Packet {
    pub tag: u8, pub data: (u8, u8),
    #[serde(default)] pub extra: Option<Result<(u8, u8), String>>,
}`)
	require.ElementsMatch(t, []string{"new:3 rust_construction", "make:6 rust_construction", "make:7 rust_construction", "read:10 rust_pattern"}, rustShapeViolations(t, r), "%+v", r)
	for _, v := range r.Violations {
		require.Contains(t, v.Description, "missing required field extra")
	}
	r = verify("pub struct Packet { pub data: (u8, u8) }")
	require.ElementsMatch(t, []string{"new:3 rust_construction", "make:6 rust_construction", "make:7 rust_construction", "read:10 rust_pattern", "read:11 rust_pattern", "read:12 rust_construction"}, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "removed field tag")
}

func TestVerifyChanges_RustShapeGlob(t *testing.T) {
	verify := rustShapeFiles(t, map[string]string{
		"src/shapes.rs": `pub struct Point { pub x: u8 }`,
		"src/lib.rs": `mod shapes;
use crate::shapes::*;
fn make() -> Point { Point { x: 1 } }
fn read(p: Point) -> u8 { let Point { x } = p; x }`,
	})
	r := verify("src/shapes.rs::Point", "struct Point { x: u8, y: u8 }")
	require.ElementsMatch(t, []string{"make:3 rust_construction", "read:4 rust_pattern"}, rustShapeViolations(t, r))
}

func TestVerifyChanges_RustShapeMixedGlobs(t *testing.T) {
	verify := rustShapeFixture(t, `struct Point { x: u8 }
#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;
    #[test] fn exact() { let p = Point { x: 1 }; let Point { x } = p; }
    fn update(p: Point) { let Point { x } = Point { ..p }; }
    fn ignore() { let Point { .. } = Point { x: 2 }; }
}
mod more {
    use rstest::*;
    use super::*;
    fn reversed() { let Point { x } = Point { x: 3 }; }
    fn alias() { use crate::Point as P; let P { x } = Point { x: 4 }; }
}`, "Point")
	want := []string{
		"exact:6 rust_construction", "exact:6 rust_pattern",
		"update:7 rust_pattern", "ignore:8 rust_construction",
		"reversed:13 rust_construction", "reversed:13 rust_pattern",
		"alias:14 rust_construction", "alias:14 rust_pattern",
	}
	for _, proposal := range []string{"struct Point { x: u8, y: u8 }", "struct Point {}"} {
		r := verify(proposal)
		require.ElementsMatch(t, want, rustShapeViolations(t, r), proposal)
		require.NotContains(t, r.Errors[0], "unclassified literal")
	}
}

func TestVerifyChanges_RustShapeCompetingGlobs(t *testing.T) {
	verify := rustShapeFiles(t, map[string]string{
		"src/lib.rs": `mod left;
mod right;
use crate::left::*;
use rstest::*;
use crate::right::*;
mod nested { use crate::left::*; use crate::right::*; use rstest::*; fn ambiguous() { let Point { x } = Point { x: 1 }; } }
fn selected() { use crate::right::Point; let Point { x } = Point { x: 2 }; }
struct Point { x: u8 }
fn local() { let Point { x } = Point { x: 3 }; }`,
		"src/left.rs":  `pub struct Point { pub x: u8 }`,
		"src/right.rs": `pub struct Point { pub x: u8 }`,
	})
	const proposal = "pub struct Point { pub x: u8, pub y: u8 }"
	require.Empty(t, rustShapeViolations(t, verify("src/left.rs::Point", proposal)))
	require.ElementsMatch(t, []string{"local:9 rust_construction", "local:9 rust_pattern"},
		rustShapeViolations(t, verify("src/lib.rs::Point", proposal)))
	require.ElementsMatch(t, []string{"selected:7 rust_construction", "selected:7 rust_pattern"},
		rustShapeViolations(t, verify("src/right.rs::Point", proposal)))
}

func TestVerifyChanges_RustShapeUnclassifiedLiteral(t *testing.T) {
	const proposal = "struct Point { x: u8, y: u8 }"
	const item = `struct Point { x: u8 }
impl Point { fn new() -> Self { todo!() } }
fn via_method() -> Point { Point::new() }`
	method := rustShapeFixture(t, item, "Point")(proposal)
	require.Empty(t, rustShapeViolations(t, method))
	require.NotContains(t, method.Errors[0], "unclassified literal")
	require.NotContains(t, method.Errors[0], "possible construction")

	// A generic instantiation can resolve even when two anchored globs
	// preclude assigning a shape site to either source at extraction time.
	r := rustShapeFixture(t, item+`
mod extra {}
mod tests {
    use super::*;
    use crate::extra::*;
    fn build() { let _ = Point { x: 1 }; }
}`, "Point")(proposal)
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "unclassified literal at src/lib.rs:8")
}

func TestVerifyChanges_RustShapeScopedBindings(t *testing.T) {
	verify := rustShapeFiles(t, map[string]string{
		"src/shapes.rs": `pub struct Point { pub x: u8 }`,
		"src/lib.rs": `mod shapes;
mod inner {
    struct Point { x: u8 }
    fn here() -> Point { Point { x: 1 } }
    fn local() { use crate::shapes::Point; let _ = Point { x: 2 }; }
    mod nested {
        use super::*;
        fn read(p: Point) -> u8 { let Point { x } = p; x }
    }
}
mod imported {
    fn via_alias(p: P) -> u8 { let P { x } = p; x }
    use crate::shapes::Point as P;
}
mod globbed {
    use crate::shapes::*;
    fn via_glob() -> Point { Point { x: 3 } }
}
fn block(p: shapes::Point) { use crate::shapes::{*}; let Point { x } = p; }`,
	})
	const proposal = "struct Point { x: u8, y: u8 }"
	local := verify("src/lib.rs::Point", proposal)
	require.ElementsMatch(t, []string{"here:4 rust_construction", "read:8 rust_pattern"}, rustShapeViolations(t, local))
	imported := verify("src/shapes.rs::Point", proposal)
	require.ElementsMatch(t, []string{
		"local:5 rust_construction", "via_alias:12 rust_pattern", "via_glob:17 rust_construction", "block:19 rust_pattern",
	}, rustShapeViolations(t, imported))
}

func TestVerifyChanges_RustShapeEnum(t *testing.T) {
	verify := rustShapeFixture(t, `enum Event { Stop, Data { byte: u8 }, Count(u8) }
enum Other { Stop, Data { byte: u8 } }
fn data(byte: u8) -> Event { Event::Data { byte } }
fn unrelated(byte: u8) -> Other { Other::Data { byte } }
fn stop() -> Event { Event::Stop }
fn count() -> Event { Event::Count(2) }
fn exact(e: Event) -> u8 {
    match e {
        Event::Stop => 0,
        Event::Data { byte } => byte,
        Event::Count(n) => n,
    }
}
fn fallback(e: Event) -> u8 {
    match e { Event::Data { .. } => 1, _ => 0 }
}
fn partial(e: Event) { if let Event::Data { byte } = e { let _ = byte; } }`, "Event")
	r := verify("enum Event { Stop, Data { byte: u8 }, Count(u8), Pause }")
	require.Equal(t, []string{"exact:8 rust_match"}, rustShapeViolations(t, r), "%+v", r)
	require.Contains(t, r.Violations[0].Description, "Pause")
	r = verify("enum Event { Stop, Data { byte: u8, flag: bool }, Count(u8) }")
	require.ElementsMatch(t, []string{"data:3 rust_construction", "exact:10 rust_pattern", "partial:17 rust_pattern"}, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "Event.Data added required field flag")
	r = verify("enum Event { Data { byte: u8 }, Count(u8, (u8, u8)) }")
	require.ElementsMatch(t, []string{"stop:5 rust_construction", "count:6 rust_construction", "exact:9 rust_pattern", "exact:11 rust_pattern"}, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "removed variant src/lib.rs::Event.Stop")
	require.Contains(t, r.Errors[0], "Event.Count payload changed from tuple/1 to tuple/2")
}

func TestVerifyChanges_RustShapeTupleStruct(t *testing.T) {
	verify := rustShapeFixture(t, `pub struct Index(pub u8);
fn make(i: u8) -> Index { Index(i) }
fn exact(Index(i): Index) -> u8 { i }
fn partial(Index(..): Index) {}
fn shadow() { use other::Index; let _ = Index(0); }`, "Index")
	r := verify("pub struct Index(pub u8, pub (u8, u8));")
	require.ElementsMatch(t, []string{"make:2 rust_construction", "exact:3 rust_pattern"}, rustShapeViolations(t, r), "%+v", r)
}

func TestVerifyChanges_RustShapeImportedEnumAlias(t *testing.T) {
	verify := rustShapeFixture(t, `fn choose(order: Ordering) -> Ordering {
    match order {
        Ordering::Less => Ordering::Equal,
        Ordering::Equal => Ordering::Less,
    }
}
use crate::Rank as Ordering;
enum Rank { Less, Equal }`, "Rank")
	r := verify("enum Rank { Less, Equal, Greater }")
	require.Equal(t, []string{"choose:2 rust_match"}, rustShapeViolations(t, r))
	r = verify("enum Rank { Equal }")
	require.ElementsMatch(t, []string{"choose:3 rust_pattern", "choose:4 rust_construction"}, rustShapeViolations(t, r))
}

func TestVerifyChanges_RustShapeSameLineRest(t *testing.T) {
	verify := rustShapeFixture(t, `struct Pair(u8, u8);
fn read(pair: Pair) { let Pair(..) = pair; let Pair(x, y) = pair; }`, "Pair")
	r := verify("struct Pair(u8, u8, u8);")
	require.Equal(t, []string{"read:2 rust_pattern"}, rustShapeViolations(t, r))
}

func TestVerifyChanges_RustShapeUnknown(t *testing.T) {
	const item = "struct Packet { code: u8 }"
	verify := rustShapeFixture(t, item, "Packet")
	require.True(t, verify(item).Clean)
	for _, proposal := range []string{
		"struct Other { code: u8 }", "enum Packet { Code }", "struct Packet { code:",
		"struct Packet { code: u8, code: u8 }", item + " struct Other;",
		"struct Packet { code: u8, #[cfg(test)] flag: bool }",
	} {
		r := verify(proposal)
		require.Empty(t, rustShapeViolations(t, r), proposal)
		require.Contains(t, r.Errors[0], "expected one complete struct Packet", proposal)
	}
	r := verify("struct Packet { code: u8, flag: bool }")
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "added required field flag")
	r = verify("struct Packet { code: i32 }")
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "field code type")
}

// Adding variants must not turn an unchanged tuple variant's slot
// into a removed field 0.
func TestVerifyChanges_RustShapeEnumAddedVariantsKeepTuplePayload(t *testing.T) {
	verify := rustShapeFixture(t, `enum ConnectionNeed { Action(Key), Other }
struct Key(u8);
fn act() -> ConnectionNeed { ConnectionNeed::Action(Key(1)) }
fn route(n: ConnectionNeed) -> u8 {
    match n { ConnectionNeed::Action(_) => 1, ConnectionNeed::Other => 0 }
}`, "ConnectionNeed")
	r := verify("enum ConnectionNeed { Action(Key), Other, Ping, Pong, Stop, Reset, Idle }")
	sites := rustShapeViolations(t, r)
	require.Len(t, sites, 1, "%+v", r)
	require.Contains(t, sites[0], "route:")
	require.Contains(t, sites[0], "rust_match")
	require.Contains(t, r.Violations[0].Description, "Ping")
	require.NotContains(t, r.Errors[0], "removed field 0")
	require.NotContains(t, r.Errors[0], "field 0")
}

// A tuple slot whose type changes is retyped, never removed — for
// tuple structs and tuple variants alike.
func TestVerifyChanges_RustShapeTupleFieldRetype(t *testing.T) {
	verify := rustShapeFixture(t, `pub struct Index(pub u8);
fn make(i: u8) -> Index { Index(i) }
fn exact(Index(i): Index) -> u8 { i }`, "Index")
	r := verify("pub struct Index(pub u16);")
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "field 0 type needs review: u8 -> u16")
	require.NotContains(t, r.Errors[0], "removed field 0")
	require.NotContains(t, r.Errors[0], "payload changed")

	enumVerify := rustShapeFixture(t, `enum Event { Stop, Count(u8) }
fn count() -> Event { Event::Count(2) }
fn read(e: Event) -> u8 { match e { Event::Count(n) => n, Event::Stop => 0 } }`, "Event")
	r = enumVerify("enum Event { Stop, Count(u16) }")
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "field 0 type needs review: u8 -> u16")
	require.NotContains(t, r.Errors[0], "removed field 0")
	require.NotContains(t, r.Errors[0], "payload changed")
}

// Generic and array field types that differ only by whitespace
// are the same types — a whitespace-only proposal is the same
// declaration outright, and reflow beside a real change earns no retype
// note.
func TestVerifyChanges_RustShapeWhitespaceOnlyTypes(t *testing.T) {
	verify := rustShapeFixture(t, `pub struct Packet { pub data: Vec<Vec<u8>>, pub arr: [u8; 3] }
fn make() -> Packet { Packet { data: vec![], arr: [0; 3] } }`, "Packet")
	r := verify("pub struct Packet {\n    pub data: Vec < Vec < u8 > >,\n    pub arr: [ u8 ; 3 ]\n}")
	require.True(t, r.Clean, "%+v", r.Errors)
	require.Empty(t, r.Violations)

	tuple := rustShapeFixture(t, `pub struct Index(pub Vec<u8>);
fn make() -> Index { Index(vec![]) }`, "Index")
	r = tuple("pub struct Index(\n    pub Vec < u8 >\n);")
	require.True(t, r.Clean, "%+v", r.Errors)
	require.Empty(t, r.Violations)

	r = verify("pub struct Packet { pub data: Vec < Vec < u8 > >, pub arr: [ u8 ; 3 ], pub extra: bool }")
	sites := rustShapeViolations(t, r)
	require.Len(t, sites, 1, "%+v", r)
	require.Contains(t, sites[0], "make:")
	require.Contains(t, r.Errors[0], "added required field extra")
	require.NotContains(t, r.Errors[0], "type needs review")
}

// A tuple arity change reports the form change only, never a
// required/removed field diff against the slots.
func TestVerifyChanges_RustShapeTupleArityChangeOnly(t *testing.T) {
	pair := rustShapeFixture(t, `struct Pair(u8, u8);
fn make() -> Pair { Pair(1, 2) }`, "Pair")
	r := pair("struct Pair( u8 , u8 , u8 );")
	require.NotEmpty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "payload changed from tuple/2 to tuple/3")
	require.NotContains(t, r.Errors[0], "added required field")
	require.NotContains(t, r.Errors[0], "removed field")
	require.NotContains(t, r.Errors[0], "type needs review")

	// Across other form changes the named-field diff is real: a tuple
	// struct restated as a named struct reports its added field, and
	// so does a unit struct gaining named fields.
	index := rustShapeFixture(t, `pub struct Index(pub u8);
fn make(i: u8) -> Index { Index(i) }`, "Index")
	r = index("pub struct Index { pub i: u8 }")
	require.NotEmpty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "payload changed from tuple/1 to named")
	require.Contains(t, r.Errors[0], "added required field i")

	marker := rustShapeFixture(t, `pub struct Marker;
fn make() -> Marker { Marker }`, "Marker")
	r = marker("pub struct Marker { pub x: u8 }")
	rustShapeViolations(t, r) // the added-field finding, however its sites classify
	require.Contains(t, r.Errors[0], "payload changed from unit to named")
	require.Contains(t, r.Errors[0], "added required field x")
}

// Literal contents are not whitespace: a string literal whose spaces
// moved is a different type, while reflow around it is not.
func TestVerifyChanges_RustShapeLiteralWhitespaceIsNotEquivalent(t *testing.T) {
	verify := rustShapeFixture(t, `struct Buf { data: [u8; "ab".len()] }
fn make() -> Buf { Buf { data: [0; 2] } }`, "Buf")
	r := verify("struct Buf { data: [ u8 ; \"ab\".len() ] }")
	require.True(t, r.Clean, "%+v", r.Errors)
	r = verify("struct Buf { data: [u8; \"a b\".len()] }")
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "field data type needs review")
}

// Doc comments on fields (and comments inside their types) are not
// part of the declaration's shape: editing only them is a no-op.
func TestVerifyChanges_RustShapeDocCommentOnlyChange(t *testing.T) {
	verify := rustShapeFixture(t, `pub struct Packet {
    /// the tag
    pub tag: u8,
    /** the data */
    pub data: Vec<u8>,
}
fn make() -> Packet { Packet { tag: 1, data: vec![] } }`, "Packet")
	r := verify(`pub struct Packet {
    /// renamed tag docs
    pub tag: u8,
    /** completely different data docs */
    pub data: Vec</* element type */ u8>,
}`)
	require.True(t, r.Clean, "%+v", r.Errors)
	require.Empty(t, r.Violations)
}

// An item-level visibility-only change is classified by
// direction, and is never reported clean/safe — widening included.
// Only the item modifier moves in these cases; field modifiers stay.
func TestVerifyChanges_RustShapeVisibilityOnlyItem(t *testing.T) {
	cases := []struct {
		indexed, proposal string
		category, dir     string
	}{
		{"struct Packet { tag: u8 }", "pub struct Packet { tag: u8 }", "widened only", "visibility widened (private -> pub)"},
		{"pub struct Packet { pub tag: u8 }", "struct Packet { pub tag: u8 }", "narrowed only", "visibility narrowed (pub -> private)"},
		{"pub(crate) struct Packet { pub(crate) tag: u8 }", "pub struct Packet { pub(crate) tag: u8 }", "widened only", "visibility widened (pub(crate) -> pub)"},
		{"pub(crate) struct Packet { pub(crate) tag: u8 }", "pub(super) struct Packet { pub(crate) tag: u8 }", "scope-undetermined", "visibility changed (pub(crate) -> pub(super))"},
		{"pub(super) struct Packet { pub(super) tag: u8 }", "pub(crate) struct Packet { pub(super) tag: u8 }", "scope-undetermined", "visibility changed (pub(super) -> pub(crate))"},
		{"pub(super) struct Packet { pub(super) tag: u8 }", "pub(in crate::net) struct Packet { pub(super) tag: u8 }", "scope-undetermined", "visibility changed (pub(super) -> pub(in crate::net))"},
		{"pub(super) struct Packet { pub(super) tag: u8 }", "pub(in super::super) struct Packet { pub(super) tag: u8 }", "widened only", "visibility widened (pub(super) -> pub(in super::super))"},
		{"pub(super) struct Packet { pub(super) tag: u8 }", "pub(in super::sub) struct Packet { pub(super) tag: u8 }", "narrowed only", "visibility narrowed (pub(super) -> pub(in super::sub))"},
		{"pub struct Packet { pub tag: u8 }", "struct Packet { pub tag : u8 }", "narrowed only", "visibility narrowed (pub -> private)"},
	}
	for _, tc := range cases {
		verify := rustShapeFixture(t, tc.indexed+`
fn make() -> Packet { Packet { tag: 1 } }`, "Packet")
		r := verify(tc.proposal)
		require.Empty(t, rustShapeViolations(t, r), tc.proposal)
		require.False(t, r.Clean, tc.proposal)
		require.Contains(t, r.Errors[0], "visibility-only change ("+tc.category+")", tc.proposal)
		require.Contains(t, r.Errors[0], tc.dir, tc.proposal)
		require.NotContains(t, r.Errors[0], "removed field", tc.proposal)
		require.NotContains(t, r.Errors[0], "added required field", tc.proposal)
	}

	// Direct child of the crate root: pub(super) reaches the root
	// itself, so it is the same scope as pub(crate) there — the
	// direction cannot be claimed from the spellings alone.
	direct := rustShapeFixture(t, `mod direct {
    pub(super) struct Packet { pub(super) tag: u8 }
    fn make() -> Packet { Packet { tag: 1 } }
}`, "Packet")
	r := direct("pub(crate) struct Packet { pub(super) tag: u8 }")
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "visibility-only change (scope-undetermined)")
	require.Contains(t, r.Errors[0], "visibility changed (pub(super) -> pub(crate))")
	require.NotContains(t, r.Errors[0], "widened")

	enumVerify := rustShapeFixture(t, `pub enum Event { Stop, Data { byte: u8 } }
fn make() -> Event { Event::Data { byte: 1 } }`, "Event")
	r = enumVerify("enum Event { Stop, Data { byte: u8 } }")
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "visibility-only change (narrowed only)")
	require.Contains(t, r.Errors[0], "visibility narrowed (pub -> private)")
}

// Outer attributes are hashed identically on both sides: retaining
// #[repr(C)] keeps a visibility change visibility-only, removing it
// beside the visibility change is mixed, and an exact restatement
// (attributes included) is a no-op.
func TestVerifyChanges_RustShapeVisibilityWithAttributes(t *testing.T) {
	verify := rustShapeFixture(t, `#[repr(C)]
pub struct Packet { pub tag: u8 }
fn make() -> Packet { Packet { tag: 1 } }`, "Packet")

	r := verify("#[repr(C)]\npub struct Packet { pub tag: u8 }")
	require.True(t, r.Clean, "%+v", r.Errors)

	r = verify("#[repr(C)]\nstruct Packet { pub tag: u8 }")
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "visibility-only change (narrowed only)")
	require.Contains(t, r.Errors[0], "visibility narrowed (pub -> private)")

	r = verify("struct Packet { pub tag: u8 }")
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "visibility narrowed (pub -> private)")
	require.Contains(t, r.Errors[0], "other declaration text changed")
	require.NotContains(t, r.Errors[0], "visibility-only")

	tuple := rustShapeFixture(t, `#[repr(C)]
pub struct Packet(pub u8);
fn make(v: u8) -> Packet { Packet(v) }`, "Packet")
	r = tuple("#[repr(C)]\npub struct Packet(pub u8);")
	require.True(t, r.Clean, "%+v", r.Errors)
	r = tuple("struct Packet(pub u8);")
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "visibility narrowed (pub -> private)")
	require.Contains(t, r.Errors[0], "other declaration text changed")
	require.NotContains(t, r.Errors[0], "visibility-only")
}

// An item visibility change beside any other change is mixed, not
// visibility-only: the field findings stand on their own.
func TestVerifyChanges_RustShapeVisibilityMixedChanges(t *testing.T) {
	verify := rustShapeFixture(t, `pub struct Packet { pub tag: u8 }
fn make() -> Packet { Packet { tag: 1 } }`, "Packet")
	r := verify("struct Packet { pub tag: u8, pub extra: u16 }")
	sites := rustShapeViolations(t, r)
	require.Len(t, sites, 1, "%+v", r)
	require.Contains(t, sites[0], "make:")
	require.Contains(t, r.Errors[0], "added required field extra")
	require.Contains(t, r.Errors[0], "visibility narrowed (pub -> private)")
	require.NotContains(t, r.Errors[0], "visibility-only")

	r = verify("struct Packet { pub tag: u16 }")
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "field tag type needs review: u8 -> u16")
	require.Contains(t, r.Errors[0], "visibility narrowed (pub -> private)")
	require.NotContains(t, r.Errors[0], "visibility-only")

	// A bound change beside a visibility change carries the caveat
	// that other declaration text moved, even with no field finding.
	bounds := rustShapeFixture(t, `pub struct Packet<T> { pub tag: u8 }
fn make() -> Packet<u8> { Packet { tag: 1 } }`, "Packet")
	r = bounds("struct Packet<T: Clone> { pub tag: u8 }")
	require.Empty(t, rustShapeViolations(t, r))
	require.Contains(t, r.Errors[0], "visibility narrowed (pub -> private)")
	require.Contains(t, r.Errors[0], "other declaration text changed")
	require.NotContains(t, r.Errors[0], "visibility-only")
}
