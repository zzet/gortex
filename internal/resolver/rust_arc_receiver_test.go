package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRustStandardArcPreservesNamedAssertionReceiver(t *testing.T) {
	const testFile = "demo/tests/check.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `pub struct Signal;
impl Signal {
    pub fn new() -> Self { Self }
    pub fn is_pending(&self) -> bool { true }
    pub fn clone(&self) -> Self { Self }
}
pub struct Other;
impl Other {
    pub fn new() -> Self { Self }
    pub fn is_absent(&self) -> bool { true }
}
pub struct Factory;
impl Factory { pub fn new() -> Signal { Signal } }`,
		testFile: `use std::sync::Arc as Shared;
use demo::{Factory, Other, Signal};
#[test]
fn actual_receiver() {
    let signal = Shared::new(Signal::new());
    assert!(signal.is_pending());
}
fn nested_shadow() {
    let signal = Shared::new(Signal::new());
    let (signal,) = (Other::new(),);
    assert!(signal.is_absent());
}
fn foreign_wrapper() {
    use other::Arc as Shared;
    let signal = Shared::new(Signal::new());
    assert!(signal.is_pending());
}
fn wrapper_method() {
    let signal = Shared::new(Signal::new());
    assert!(signal.clone().is_pending());
}
fn wrong_owner() {
    let signal = Shared::new(Factory::new());
    assert!(signal.is_pending());
}
fn custom_assertion() {
    let signal = Shared::new(Signal::new());
    other::assert!(signal.is_pending());
}`,
	})
	manifest, err := languages.NewTOMLExtractor().Extract("demo/Cargo.toml", []byte("[package]\nname = \"demo\"\n"))
	require.NoError(t, err)
	addRustExtraction(g, manifest)
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	fn := requireRustNode(t, g, "actual_receiver", testFile, graph.KindFunction)
	const pending = "demo/src/lib.rs::Signal.is_pending"
	requireEdge(t, g, fn.ID, pending, graph.EdgeCalls, "standard Arc dereferences to the declared constructor's owner")
	for _, name := range []string{"nested_shadow", "foreign_wrapper", "wrapper_method", "wrong_owner", "custom_assertion"} {
		fn := requireRustNode(t, g, name, testFile, graph.KindFunction)
		for _, edge := range g.GetOutEdges(fn.ID) {
			require.NotEqual(t, "rust_std_arc_deref", edge.Meta["resolution"], name)
		}
	}
}

func TestRustStandardArcRefusesCompetingTraitMethod(t *testing.T) {
	const file = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{file: `use std::sync::Arc;
struct Signal;
impl Signal {
    fn new() -> Self { Self }
    fn is_pending(&self) -> bool { true }
}
trait Pending { fn is_pending(&self) -> bool; }
impl Pending for Arc<Signal> { fn is_pending(&self) -> bool { false } }
#[test]
fn checks_wrapper() {
    let signal = Arc::new(Signal::new());
    assert!(!signal.is_pending());
}`})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	fn := requireRustNode(t, g, "checks_wrapper", file, graph.KindFunction)
	requireEdge(t, g, fn.ID, "unresolved::rust_assert_arc/Signal/is_pending", graph.EdgeCalls, "an outer trait method may win before autoderef")
	for _, e := range g.GetOutEdges(fn.ID) {
		require.NotEqual(t, file+"::Signal.is_pending", e.To)
	}
}
