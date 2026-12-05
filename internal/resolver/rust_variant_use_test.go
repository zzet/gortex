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
