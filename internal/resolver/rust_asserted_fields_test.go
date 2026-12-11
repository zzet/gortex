package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRustAssertedFieldsResolveThroughAwaitAndOption(t *testing.T) {
	const protocol = "demo/tests/protocol.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `mod lifecycle;
pub use lifecycle::Lifecycle;`,
		"demo/src/lifecycle.rs": `pub struct Lifecycle<'a> { state: &'a str }
pub struct Outcome { pub rollback: Option<Rollback>, pub complete: bool }
pub struct Rollback { pub attempted: bool, pub restored: bool, pub survivor: u32 }
pub struct Replacement { pub attempted: bool, pub restored: bool, pub survivor: u32 }
impl<'a> Lifecycle<'a> {
    pub async fn run(&self) -> Outcome { todo!() }
}`,
		"demo/src/other.rs": `pub struct Outcome { pub rollback: Option<Rollback>, pub complete: bool }
pub struct Rollback { pub attempted: bool, pub restored: bool, pub survivor: u32 }`,
		protocol: `use demo::Lifecycle as Session;
fn lifecycle<'a>(input: &'a str) -> Session<'a> { todo!() }
#[tokio::test]
async fn verifies_rollback() {
    let outcome = lifecycle("state").run().await;
    assert!(outcome.complete);
    let rollback = outcome.rollback.expect("rollback");
    assert!(rollback.attempted && rollback.restored);
    assert_eq!(rollback.survivor, 123);
}
async fn ignores_tokens() {
    let mut rollback = lifecycle("state").run().await.rollback.expect("rollback");
    unknown!(rollback.attempted);
    assert_eq!("rollback.attempted", "literal");
    assert!(rollback.attempted);
}
async fn refuses_unproven_values() {
    let unknown = external().run().await;
    assert!(unknown.complete);
    let outcome = lifecycle("state").run().await;
    let outcome = external();
    assert!(outcome.complete);
}
async fn ignores_assertion_message() {
    let r = lifecycle("state").run().await.rollback.unwrap();
    assert!(false, "{}", r.attempted);
    assert_eq!(stringify!(r.restored), "literal");
}
async fn ignores_shadow_macro() {
    macro_rules! assert { ($($t:tt)*) => { } }
    let r = lifecycle("state").run().await.rollback.unwrap();
    assert!(r.attempted);
}`,
	})
	manifest, err := languages.NewTOMLExtractor().Extract("demo/Cargo.toml", []byte("[package]\nname = \"demo\"\n"))
	require.NoError(t, err)
	addRustExtraction(g, manifest)
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	fn := requireRustNode(t, g, "verifies_rollback", protocol, graph.KindFunction)
	for _, field := range []string{"Outcome.complete", "Rollback.attempted", "Rollback.restored", "Rollback.survivor"} {
		requireEdge(t, g, fn.ID, "demo/src/lifecycle.rs::"+field, graph.EdgeReferences, "assertion proves the field use")
		for _, e := range g.GetOutEdges(fn.ID) {
			require.NotEqual(t, "demo/src/other.rs::"+field, e.To)
		}
	}
	for _, name := range []string{"ignores_tokens", "refuses_unproven_values", "ignores_assertion_message", "ignores_shadow_macro"} {
		fn := requireRustNode(t, g, name, protocol, graph.KindFunction)
		for _, e := range g.GetOutEdges(fn.ID) {
			if node := g.GetNode(e.To); node != nil {
				require.NotEqual(t, graph.KindField, node.Kind)
			}
		}
	}
	// The assertion is unchanged, but the provider's optional field now
	// carries a different type. Previously bound references must move too.
	intermediate := *g.GetNode("demo/src/lifecycle.rs::Outcome.rollback")
	intermediate.Meta = map[string]any{"field_type": "Option<Replacement>"}
	g.AddNode(&intermediate)
	ResolveRustScopeCalls(g)
	for _, field := range []string{"attempted", "restored", "survivor"} {
		requireEdge(t, g, fn.ID, "demo/src/lifecycle.rs::Replacement."+field, graph.EdgeReferences, "recheck the intermediate type")
		for _, e := range g.GetOutEdges(fn.ID) {
			require.NotEqual(t, "demo/src/lifecycle.rs::Rollback."+field, e.To)
		}
	}
}

func TestRustAssertedFieldsDoNotAssumeCustomOption(t *testing.T) {
	const file = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{file: `struct Option<T>(T);
struct Rollback { survivor: bool }
struct Outcome { rollback: Option<Rollback> }
impl<T> Option<T> { fn unwrap(self) -> T { self.0 } }
fn check() {
    let outcome: Outcome = todo!();
    let rollback = outcome.rollback.unwrap();
    assert!(rollback.survivor);
}`})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	fn := requireRustNode(t, g, "check", file, graph.KindFunction)
	for _, edge := range g.GetOutEdges(fn.ID) {
		require.NotEqual(t, file+"::Rollback.survivor", edge.To)
	}
}

func TestRustAssertedFieldsIgnoreUsesOutsideTheFileRoot(t *testing.T) {
	const lib = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		lib: `mod other;
pub struct Outcome { pub rollback: bool }
fn make() -> Outcome { todo!() }
fn sibling() { use crate::other::Outcome; }
mod inline { use crate::other::Outcome; }
#[test]
fn check() { let outcome = make(); assert!(outcome.rollback); }`,
		"demo/src/other.rs": `pub struct Outcome { pub rollback: bool }`,
	})
	require.Equal(t, 1, resolveRustAssertedFields(g, nil))
	got := ""
	for edge := range g.EdgesByKind(graph.EdgeReferences) {
		if edge.From == lib+"::check" && edge.Meta["via"] == rustAssertedFieldVia {
			got = edge.To
		}
	}
	require.Equal(t, lib+"::Outcome.rollback", got)
}

func TestRustAssertedFieldsDoNotTreatBinariesAsLibraryModules(t *testing.T) {
	const lib = "demo/src/lib.rs"
	const bin = "demo/src/main.rs"
	const child = "demo/src/bin/tool/action.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		lib: `pub struct Outcome { pub rollback: bool }
fn make() -> crate::Outcome { todo!() }
#[test]
fn check() { let outcome = make(); assert!(outcome.rollback); }`,
		bin: `struct Outcome { rollback: bool }
fn make() -> crate::Outcome { todo!() }
#[test]
fn check() { let outcome = make(); assert!(outcome.rollback); }`,
		"demo/src/bin/tool/main.rs": `mod action;
pub struct Outcome { pub rollback: bool }`,
		child: `use crate::Outcome;
fn make() -> Outcome { todo!() }
#[test]
fn check() { let outcome = make(); assert!(outcome.rollback); }`,
	})
	require.Equal(t, 1, resolveRustAssertedFields(g, nil))
	got := make(map[string]string)
	for edge := range g.EdgesByKind(graph.EdgeReferences) {
		if edge.Meta["via"] == rustAssertedFieldVia {
			got[edge.From] = edge.To
		}
	}
	require.Equal(t, map[string]string{
		lib + "::check":   lib + "::Outcome.rollback",
		bin + "::check":   "unresolved::rust_assert_field/crate::Outcome/field:rollback",
		child + "::check": "unresolved::rust_assert_field/Outcome/field:rollback",
	}, got)
}

// In a child module a `use` path is relative to that module, or names an
// external crate; only `self::` and `crate::` prove a local owner. A leading
// `::` always names an external crate.
func TestRustAssertedFieldsKeepImportScope(t *testing.T) {
	const child = "demo/src/a.rs"
	const lib = "demo/src/lib.rs"
	const outcome = "pub struct Outcome { pub rollback: bool }"
	g, _, _ := extractRustFixture(t, map[string]string{
		lib: `pub mod a; pub mod b; pub mod inner; pub mod foreign;
use ::foreign::Outcome;
fn make() -> Outcome { todo!() }
#[test]
fn absolute() { let o = make(); assert!(o.rollback); }`,
		child: `pub mod inner;
use self::inner::Outcome;
fn make() -> Outcome { todo!() }
#[test]
fn relative() { let o = make(); assert!(o.rollback); }`,
		"demo/src/b.rs": `use foreign::Outcome;
fn make() -> Outcome { todo!() }
#[test]
fn bare() { let o = make(); assert!(o.rollback); }`,
		"demo/src/a/inner.rs": outcome,
		"demo/src/inner.rs":   outcome,
		"demo/src/foreign.rs": outcome,
	})
	resolveRustAssertedFields(g, nil)
	got := make(map[string]string)
	for edge := range g.EdgesByKind(graph.EdgeReferences) {
		if edge.Meta["via"] == rustAssertedFieldVia {
			got[edge.From] = edge.To
		}
	}
	require.Equal(t, "demo/src/a/inner.rs::Outcome.rollback", got[child+"::relative"])
	require.True(t, strings.HasPrefix(got["demo/src/b.rs::bare"], "unresolved::"), got["demo/src/b.rs::bare"])
	require.True(t, strings.HasPrefix(got[lib+"::absolute"], "unresolved::"), got[lib+"::absolute"])
}
