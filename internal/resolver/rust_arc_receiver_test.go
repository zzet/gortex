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
		// A foreign import anywhere in a file refuses its Arc proofs, so the
		// shadowing wrapper lives in its own file.
		"demo/tests/foreign.rs": `use std::sync::Arc as Shared;
use demo::Signal;
fn foreign_wrapper() {
    use other::Arc as Shared;
    let signal = Shared::new(Signal::new());
    assert!(signal.is_pending());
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
		file := testFile
		if name == "foreign_wrapper" {
			file = "demo/tests/foreign.rs"
		}
		fn := requireRustNode(t, g, name, file, graph.KindFunction)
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

func TestRustStandardArcRefusesStdTraitMethodNames(t *testing.T) {
	const file = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{file: `use std::sync::Arc;
use std::error::Error;
#[derive(Debug, Eq, Ord, PartialEq, PartialOrd)]
struct Signal;
impl std::fmt::Display for Signal {
    fn fmt(&self, out: &mut std::fmt::Formatter<'_>) -> std::fmt::Result { write!(out, "signal") }
}
impl std::error::Error for Signal {}
impl Signal {
    fn new() -> Self { Self }
    fn source(&self) -> bool { true }
    fn description(&self) -> bool { true }
    fn cause(&self) -> bool { true }
    fn max(&self, _other: Arc<Signal>) -> bool { true }
    fn min(&self, _other: Arc<Signal>) -> bool { true }
    fn clamp(&self, _min: Arc<Signal>, _max: Arc<Signal>) -> bool { true }
}
#[test]
#[allow(deprecated)]
fn checks_wrapper() {
    let signal = Arc::new(Signal::new());
    assert!(signal.source().is_none());
    assert_eq!(signal.description(), "description() is deprecated; use Display");
    assert!(signal.cause().is_none());
    let max = Arc::new(Signal::new());
    assert_eq!(*max.max(signal.clone()), Signal);
    let min = Arc::new(Signal::new());
    assert_eq!(*min.min(signal.clone()), Signal);
    let clamp = Arc::new(Signal::new());
    assert_eq!(*clamp.clamp(signal.clone(), signal.clone()), Signal);
}`})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	fn := requireRustNode(t, g, "checks_wrapper", file, graph.KindFunction)
	for _, name := range []string{"source", "description", "cause", "max", "min", "clamp"} {
		require.Contains(t, callTargetsFromRust(g, fn.ID), "unresolved::rust_assert_arc/Signal/"+name)
		require.NotContains(t, callTargetsFromRust(g, fn.ID), file+"::Signal."+name)
	}
}

func TestRustStandardArcPlaceholderBypassesGenericAndLSPResolution(t *testing.T) {
	const file = "demo/src/lib.rs"
	const stub = "rust_assert_arc/Signal/is_pending"
	g, _, _ := extractRustFixture(t, map[string]string{file: `use std::sync::Arc;
struct Signal;
impl Signal {
    fn new() -> Self { Self }
    fn is_pending(&self) -> bool { true }
}
fn checks_wrapper() {
    let signal = Arc::new(Signal::new());
    assert!(signal.is_pending());
}`})
	caller := requireRustNode(t, g, "checks_wrapper", file, graph.KindFunction)
	method := requireRustNode(t, g, "is_pending", file, graph.KindMethod)
	g.AddNode(&graph.Node{ID: file + "::decoy", Kind: graph.KindFunction, Name: stub, FilePath: file, Language: "rust"})
	helper := &fakeLSPHelper{defs: map[lspKey]lspAnswer{{path: file, line: 9, name: stub}: {defPath: file, defLine: method.StartLine}}}
	r := New(g)
	r.SetLSPHelper(helper)
	r.ResolveAll()
	require.Contains(t, callTargetsFromRust(g, caller.ID), graph.UnresolvedMarker+stub)
	require.NotContains(t, callTargetsFromRust(g, caller.ID), file+"::decoy")
	ResolveRustScopeCalls(g)
	require.Contains(t, callTargetsFromRust(g, caller.ID), method.ID)
}

// A trait from a crate outside the repository can have a blanket impl whose
// method is found on the Arc before autoderef reaches the inner type. Its
// methods are not indexed, so any such import or glob refuses the proof.
func TestRustStandardArcRefusesUnprovenImports(t *testing.T) {
	const lib = `pub struct Signal;
impl Signal {
    pub fn new() -> Self { Self }
    pub fn is_pending(&self) -> bool { true }
}`
	const body = `
#[test]
fn actual_receiver() {
    let signal = Arc::new(Signal::new());
    assert!(signal.is_pending());
}`
	for _, tc := range []struct{ name, imports, want string }{
		{"proven", "use std::sync::Arc;\nuse demo::Signal;", "demo/src/lib.rs::Signal.is_pending"},
		{"external trait", "use std::sync::Arc;\nuse demo::Signal;\nuse ext::Ext;", ""},
		{"external trait in a group", "use std::sync::Arc;\nuse demo::Signal;\nuse ext::{Ext as _};", ""},
		{"glob", "use std::sync::Arc;\nuse demo::*;", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const testFile = "demo/tests/check.rs"
			g, _, _ := extractRustFixture(t, map[string]string{"demo/src/lib.rs": lib, testFile: tc.imports + body})
			manifest, err := languages.NewTOMLExtractor().Extract("demo/Cargo.toml", []byte("[package]\nname = \"demo\"\n"))
			require.NoError(t, err)
			addRustExtraction(g, manifest)
			New(g).ResolveAll()
			ResolveRustScopeCalls(g)
			fn := requireRustNode(t, g, "actual_receiver", testFile, graph.KindFunction)
			targets := callTargetsFromRust(g, fn.ID)
			if tc.want != "" {
				require.Contains(t, targets, tc.want)
				return
			}
			require.NotContains(t, targets, "demo/src/lib.rs::Signal.is_pending")
		})
	}
}

func TestRustStandardArcRefusesStdBlanketTraitMethods(t *testing.T) {
	const file = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{file: `use std::sync::Arc;
use std::borrow::BorrowMut;
struct Signal;
impl Signal {
    fn new() -> Self { Self }
    fn borrow_mut(&self) -> bool { true }
    fn clone_into(&self) -> bool { true }
}
#[test]
fn checks_wrapper() {
    let signal = Arc::new(Signal::new());
    assert!(signal.borrow_mut());
    assert!(signal.clone_into());
}`})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	fn := requireRustNode(t, g, "checks_wrapper", file, graph.KindFunction)
	for _, name := range []string{"borrow_mut", "clone_into"} {
		require.NotContains(t, callTargetsFromRust(g, fn.ID), file+"::Signal."+name)
	}
}
