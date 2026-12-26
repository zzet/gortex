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
