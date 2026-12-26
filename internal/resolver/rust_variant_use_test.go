package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRustVariantPayloadReferences(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `pub mod error;
pub use error::Failure;`,
		"demo/src/error.rs": `#[derive(Debug, PartialEq, Eq)]
pub enum Failure { TooOld { required: &'static str } }
pub enum Other { TooOld { required: &'static str } }`,
		"demo/tests/oracle.rs": `use demo::Failure as ApiFailure;
use foreign::Failure as ForeignFailure;
#[test]
fn checks_payload() {
    assert_ne!(None, Some(&ApiFailure::TooOld { required: "1.25" }));
}
fn checks_pattern(error: ApiFailure) -> &'static str {
    match error { ApiFailure::TooOld { required } => required }
}
fn not_a_reference() {
    assert_ne!(None, Some(&ForeignFailure::TooOld { required: "1.25" }));
    stringify!(ApiFailure::TooOld { required: "1.25" });
    unrelated::quote!(ApiFailure::TooOld { required: "1.25" });
    assert_eq!("ApiFailure::TooOld { required: 1 }", "literal");
    assert_eq!(stringify!(ApiFailure::TooOld { required: "1.25" }), "literal");
}`,
	})
	manifest, err := languages.NewTOMLExtractor().Extract("demo/Cargo.toml", []byte("[package]\nname = \"demo\"\n"))
	require.NoError(t, err)
	addRustExtraction(g, manifest)
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, name := range []string{"checks_payload", "checks_pattern"} {
		fn := requireRustNode(t, g, name, "demo/tests/oracle.rs", graph.KindFunction)
		requireEdge(t, g, fn.ID, "demo/src/error.rs::Failure.TooOld", graph.EdgeReferences, "variant use names its declaration")
		requireEdge(t, g, fn.ID, "demo/src/error.rs::Failure", graph.EdgeReferences, "variant use retains its parent enum")
		requireEdge(t, g, fn.ID, "demo/src/error.rs::Failure.TooOld.required", graph.EdgeReferences, "payload use names its field")
		for _, e := range g.GetOutEdges(fn.ID) {
			require.NotEqual(t, "demo/src/error.rs::Other.TooOld", e.To)
			require.NotEqual(t, "demo/src/error.rs::Other.TooOld.required", e.To)
		}
	}
	ignored := requireRustNode(t, g, "not_a_reference", "demo/tests/oracle.rs", graph.KindFunction)
	for _, e := range g.GetOutEdges(ignored.ID) {
		require.NotEqual(t, "demo/src/error.rs::Failure.TooOld", e.To)
		require.NotEqual(t, "demo/src/error.rs::Failure.TooOld.required", e.To)
	}
}

func TestRustVariantReferencesDoNotUseSiblingOrAbsoluteImport(t *testing.T) {
	const lib = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		lib: `pub mod other;
pub mod foreign;
use ::foreign::Payload as External;
pub enum Payload { Present { x: u8 } }
fn binds_root() {
    let _value = Payload::Present { x: 1 };
}
fn has_local_shadow() {
    use crate::other::Payload;
    let _value = Payload::Present { x: 1 };
}
fn external_alias() {
    let _value = External::Present { x: 1 };
}`,
		"demo/src/other.rs":   `pub enum Payload { Present { x: u8 } }`,
		"demo/src/foreign.rs": `pub enum Payload { Present { x: u8 } }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	fn := requireRustNode(t, g, "binds_root", lib, graph.KindFunction)
	requireEdge(t, g, fn.ID, lib+"::Payload.Present.x", graph.EdgeReferences, "a sibling's scoped import does not affect the root binding")
	for _, n := range []string{"binds_root", "has_local_shadow", "external_alias"} {
		fn := requireRustNode(t, g, n, lib, graph.KindFunction)
		for _, e := range g.GetOutEdges(fn.ID) {
			require.NotEqual(t, "demo/src/foreign.rs::Payload.Present.x", e.To)
			if n == "binds_root" {
				require.NotEqual(t, "demo/src/other.rs::Payload.Present.x", e.To)
			} else {
				require.NotEqual(t, lib+"::Payload.Present.x", e.To)
			}
		}
	}
}

func TestRustVariantReferencesKeepChildImportScope(t *testing.T) {
	const child = "demo/src/a.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `pub mod a;
pub mod inner;
pub mod foreign;`,
		child: `pub mod inner;
use self::{inner::Payload};
use crate::inner::Payload as RootPayload;
use foreign::Payload as External;
fn relative() { let _ = Payload::Present { x: 1 }; }
fn crate_relative() { let _ = RootPayload::Present { x: 1 }; }
fn ambiguous() { let _ = External::Present { x: 1 }; }`,
		"demo/src/a/inner.rs": `pub enum Payload { Present { x: u8 } }`,
		"demo/src/inner.rs":   `pub enum Payload { Present { x: u8 } }`,
		"demo/src/foreign.rs": `pub enum Payload { Present { x: u8 } }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, tc := range []struct{ name, target, wrong, enumTarget string }{
		{"relative", "demo/src/a/inner.rs::Payload.Present", "demo/src/inner.rs::Payload.Present", "demo/src/a/inner.rs::Payload"},
		{"crate_relative", "demo/src/inner.rs::Payload.Present", "demo/src/a/inner.rs::Payload.Present", "demo/src/inner.rs::Payload"},
		{"ambiguous", "unresolved::rust_variant::External::Present", "demo/src/foreign.rs::Payload.Present", "unresolved::rust_variant_enum::External"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn := requireRustNode(t, g, tc.name, child, graph.KindFunction)
			requireEdge(t, g, fn.ID, tc.enumTarget, graph.EdgeReferences, "the variant form retains its parent enum through the same import")
			for _, suffix := range []string{"", ".x"} {
				requireEdge(t, g, fn.ID, tc.target+suffix, graph.EdgeReferences, "a relative import must not be interpreted as a crate-root path")
				for _, e := range g.GetOutEdges(fn.ID) {
					require.NotEqual(t, tc.wrong+suffix, e.To)
				}
			}
		})
	}
}

func TestRustVariantReferencesDoNotBindAbsoluteMacroPath(t *testing.T) {
	const lib = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		lib: `pub mod foreign;
fn absolute() {
    assert_ne!(None, Some(::foreign::Payload::Present { x: 1 }));
    assert_ne!(None, ::foreign::Payload::Present { x: 1 });
    let _ = ::foreign::Payload::Present { x: 1 };
}
fn local() {
    assert_ne!(None, Some(crate::foreign::Payload::Present { x: 1 }));
    assert_ne!(None, Some(&foreign::Payload::Present { x: 1 }));
}`,
		"demo/src/foreign.rs": `pub enum Payload { Present { x: u8 } }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	fn := requireRustNode(t, g, "absolute", lib, graph.KindFunction)
	for _, e := range g.GetOutEdges(fn.ID) {
		if e.Kind == graph.EdgeReferences {
			require.NotContains(t, e.To, "rust_variant::", "an absolute external path must not be captured as a local enum path")
			require.NotContains(t, e.To, "Payload.Present", "a same-named local variant must not receive credit")
		}
	}
	local := requireRustNode(t, g, "local", lib, graph.KindFunction)
	requireEdge(t, g, local.ID, "demo/src/foreign.rs::Payload", graph.EdgeReferences, "a qualified local macro use retains its parent enum")
	requireEdge(t, g, local.ID, "demo/src/foreign.rs::Payload.Present", graph.EdgeReferences, "a qualified local macro use is still recognised")
	requireEdge(t, g, local.ID, "demo/src/foreign.rs::Payload.Present.x", graph.EdgeReferences, "a qualified local macro payload is still recognised")
}
