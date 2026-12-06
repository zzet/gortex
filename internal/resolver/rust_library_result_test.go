package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRustLibraryResultReceiver(t *testing.T) {
	const lib = `mod service;
pub use service::{EffectsError, Service};`
	const source = `pub struct Service;
pub struct EffectsError;
pub trait Lifecycle { fn prune(&self); }
impl Service {
    pub fn from_transport() -> Result<Self, EffectsError> { Ok(Self) }
    pub fn prune(&self) {}
}
impl Lifecycle for Service { fn prune(&self) { self.prune() } }`
	const test = `use demo_fx::{EffectsError, Service};
fn exercise() {
    for _ in [0, 1] {
        let service = Service::from_transport().expect("service");
        let report = service.prune();
    }
}`
	const manifest = "[package]\nname = 'demo-fx'\n[lib]\nname = 'demo_fx'\npath = 'src/lib.rs'\n"
	const testFile = "demo/tests/exercise.rs"
	scenarios := []struct {
		name, manifest, lib, source, test string
		want                              bool
	}{
		{"proven", manifest, lib, source, test, true},
		{"renamed Cargo library", strings.Replace(manifest, "name = 'demo_fx'", "name = 'other'", 1), lib, source, test, false},
		{"no explicit Cargo root", strings.Replace(manifest, "path = 'src/lib.rs'\n", "", 1), lib, source, test, false},
		{"custom Cargo root", strings.Replace(manifest, "src/lib.rs", "src/other.rs", 1), lib, source, test, false},
		{"private re-export", manifest, strings.Replace(lib, "pub use", "use", 1), source, test, false},
		{"path override", manifest, "#[path=\"other.rs\"]\n" + lib, source, test, false},
		{"undeclared module", manifest, strings.Replace(lib, "mod service;", "", 1), source, test, false},
		{"conditional re-export", manifest, strings.Replace(lib, "pub use", "#[cfg(any())]\npub use", 1), source, test, false},
		{"nonstandard Result", manifest, lib, "type Result<T, E> = Vendor<T, E>;\n" + source, test, false},
		{"different Result payload", manifest, lib, strings.Replace(source, "Result<Self,", "Result<Other,", 1), test, false},
		{"trait by value", manifest, lib, strings.ReplaceAll(source, "fn prune(&self)", "fn prune(self)"), test, false},
		{"block import shadows owner", manifest, lib, source, strings.Replace(test, "let service =", "use external::Service;\n        let service =", 1), false},
		{"mutable local", manifest, lib, source, strings.Replace(test, "let service =", "let mut service =", 1), false},
	}
	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, map[string]string{
				"demo/src/lib.rs": tc.lib, "demo/src/service.rs": tc.source, testFile: tc.test,
				"decoy/src/lib.rs": "pub struct Service; impl Service { fn prune(&self) {} }",
			})
			cargo, err := languages.NewTOMLExtractor().Extract("demo/Cargo.toml", []byte(tc.manifest))
			require.NoError(t, err)
			for _, n := range cargo.Nodes {
				// The manifest indexer may replace this file node with a stub;
				// its extracted [lib] declaration must still prove the library.
				if n.Kind == graph.KindFile {
					n.Meta = nil
				}
				g.AddNode(n)
			}
			New(g).ResolveAll()
			ResolveRustScopeCalls(g)
			const target = "demo/src/service.rs::Service.prune"
			var proved []string
			for _, e := range g.GetOutEdges(testFile + "::exercise") {
				if e.Kind == graph.EdgeCalls && e.Meta["resolution"] == "rust_library_result_receiver" {
					proved = append(proved, e.To)
				}
			}
			if tc.want {
				require.Equal(t, []string{target}, proved)
				// Simulate an unchanged integration test over an edited factory.
				ctor := g.GetNode("demo/src/service.rs::Service.from_transport")
				require.NotNil(t, ctor)
				delete(ctor.Meta, "rust_library_result_self")
				ResolveRustScopeCalls(g)
				require.Contains(t, callTargetsFromRust(g, testFile+"::exercise"), "unresolved::rust_library_result/Service/from_transport/prune")
				require.NotContains(t, callTargetsFromRust(g, testFile+"::exercise"), target)
			} else {
				require.Empty(t, proved)
				require.Contains(t, callTargetsFromRust(g, testFile+"::exercise"), "unresolved::rust_library_result/Service/from_transport/prune")
			}
		})
	}
}
