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
		{"default Cargo root without path", strings.Replace(manifest, "path = 'src/lib.rs'\n", "", 1), lib, source, test, true},
		{"default Cargo root without lib table", "[package]\nname = 'demo-fx'\n", lib, source, test, true},
		{"disabled Cargo library discovery", "[package]\nname = 'demo-fx'\nautolib = false\n", lib, source, test, false},
		{"custom Cargo root", strings.Replace(manifest, "src/lib.rs", "src/other.rs", 1), lib, source, test, false},
		{"private re-export", manifest, strings.Replace(lib, "pub use", "use", 1), source, test, false},
		{"path override", manifest, "#[path=\"other.rs\"]\n" + lib, source, test, false},
		{"undeclared module", manifest, strings.Replace(lib, "mod service;", "", 1), source, test, false},
		{"conditional re-export", manifest, strings.Replace(lib, "pub use", "#[cfg(any())]\npub use", 1), source, test, false},
		{"nonstandard Result", manifest, lib, "type Result<T, E> = Vendor<T, E>;\n" + source, test, false},
		{"different Result payload", manifest, lib, strings.Replace(source, "Result<Self,", "Result<Other,", 1), test, false},
		{"standard by-value trait name", manifest, lib, strings.ReplaceAll(source, "prune", "into"), strings.ReplaceAll(test, "prune", "into"), false},
		{"trait by value", manifest, lib, strings.ReplaceAll(source, "fn prune(&self)", "fn prune(self)"), test, false},
		{"external trait import", manifest, lib, source, "use external::Consume;\n" + test, false},
		{"anonymous external trait import", manifest, lib, source, "use external::Consume as _;\n" + test, false},
		{"block external trait import", manifest, lib, source, strings.Replace(test, "let service =", "use external::Consume;\n        let service =", 1), false},
		{"blanket trait in own library", manifest, lib + "\npub trait Consume { fn prune(self); } impl<T> Consume for T { fn prune(self) {} }", source, "use demo_fx::Consume;\n" + test, false},
		{"test-local trait by value", manifest, lib, source, test + "\ntrait Consume { fn prune(self); } impl Consume for Service { fn prune(self) {} }", false},
		{"test-local default by value", manifest, lib, source, test + "\ntrait Consume { fn prune(self) where Self: Sized {} } impl Consume for Service {}", false},
		{"test-local trait by reference", manifest, lib, source, test + "\ntrait Consume { fn prune(&self); } impl Consume for Service { fn prune(&self) {} }", true},
		{"block import shadows owner", manifest, lib, source, strings.Replace(test, "let service =", "use external::Service;\n        let service =", 1), false},
		{"mutable local", manifest, lib, source, strings.Replace(test, "let service =", "let mut service =", 1), false},
		{"generic test function", manifest, lib, source, "use demo_fx::{EffectsError, Service};\nfn exercise<T>() {\n    let service = Service::from_transport().expect(\"service\");\n    let report = service.prune();\n}\n", false},
		{"inline test module", manifest, lib, source, "use demo_fx::{EffectsError, Service};\nmod inner {\n    pub fn exercise() {\n        let service = Service::from_transport().expect(\"service\");\n        let report = service.prune();\n    }\n}\n", false},
		{"attribute on the binding", manifest, lib, source, "use demo_fx::{EffectsError, Service};\nfn exercise() {\n    #[allow(unused)]\n    let service = Service::from_transport().expect(\"service\");\n    let report = service.prune();\n}\n", false},
		{"glob import of the library", manifest, lib, source, "use demo_fx::*;\nfn exercise() {\n    let service = Service::from_transport().expect(\"service\");\n    let report = service.prune();\n}\n", false},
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
				g.AddNode(n)
			}
			New(g).ResolveAll()
			ResolveRustScopeCalls(g)
			const target = "demo/src/service.rs::Service.prune"
			if tc.want {
				require.Equal(t, []string{target}, rustLibraryProvedTargets(g, testFile+"::exercise"))
				// Simulate an unchanged integration test over an edited factory.
				ctor := g.GetNode("demo/src/service.rs::Service.from_transport")
				require.NotNil(t, ctor)
				delete(ctor.Meta, "rust_library_result_self")
				ResolveRustScopeCalls(g)
				require.NotContains(t, callTargetsFromRust(g, testFile+"::exercise"), "unresolved::rust_library_result/Service/from_transport/prune")
				require.Empty(t, rustLibraryProvedTargets(g, testFile+"::exercise"))
			} else {
				require.Empty(t, rustLibraryProvedTargets(g, testFile+"::exercise"))
				require.NotContains(t, callTargetsFromRust(g, testFile+"::exercise"), "unresolved::rust_library_result/Service/from_transport/prune")
			}
		})
	}
}

func TestRustLibraryResultReceiverPreservesExistingTypeEvidence(t *testing.T) {
	const caller = "demo/tests/exercise.rs::exercise"
	const owner = "demo/src/lib.rs::Service.prune"
	for _, tc := range []struct{ name, lib, binding string }{
		{"typed imported binding", `pub struct Service;
impl Service {
    pub fn from_transport() -> Result<Self, ()> { Ok(Self) }
    pub fn prune(&self) {}
}`, "let service: Service = Service::from_transport().unwrap();"},
		{"typed mutable imported binding", `pub struct Service;
impl Service {
    pub fn from_transport() -> Result<Self, ()> { Ok(Self) }
    pub fn prune(&self) {}
}`, "let mut service: Service = Service::from_transport().unwrap();"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, map[string]string{
				"demo/src/lib.rs": tc.lib, "demo/tests/exercise.rs": "use demo::Service; fn exercise() { " + tc.binding + " service.prune(); }",
			})
			New(g).ResolveAll()
			ResolveRustScopeCalls(g)
			require.Contains(t, callTargetsFromRust(g, caller), owner)
			for _, e := range g.GetOutEdges(caller) {
				require.NotEqual(t, "rust_library_result", e.Meta["via"])
			}
		})
	}
}

func TestRustLibraryResultReceiverPreservesLocalFallibleInference(t *testing.T) {
	const file = "demo/tests/it.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		file: `mod other { pub struct Store; }
use other::Store as OtherStore;
struct Store;
impl Store {
    fn open() -> Result<Self, ()> { Ok(Self) }
    fn prune(&self) {}
}
fn exercise() { let mut store = Store::open().unwrap(); store.prune(); }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	require.Contains(t, callTargetsFromRust(g, file+"::exercise"), file+"::Store.prune")
	for _, e := range g.GetOutEdges(file + "::exercise") {
		require.NotEqual(t, "rust_library_result", e.Meta["via"])
	}
}

func TestRustLibraryResultReceiverIgnoresTestsBelowSrc(t *testing.T) {
	const file = "demo/src/tests/helpers.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		file: `use demo::Service;
fn exercise() { let service = Service::open().unwrap(); service.prune(); }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, e := range g.GetOutEdges(file + "::exercise") {
		require.NotEqual(t, "rust_library_result", e.Meta["via"])
	}
}

func rustLibraryProvedTargets(g graph.Store, caller string) []string {
	var proved []string
	for _, edge := range g.GetOutEdges(caller) {
		if edge.Kind == graph.EdgeCalls && edge.Meta["resolution"] == rustLibraryResultResolution {
			proved = append(proved, edge.To)
		}
	}
	return proved
}

func TestRustLibraryResultReceiverPreservesGenericFallback(t *testing.T) {
	const caller = "demo/tests/exercise.rs::exercise"
	const target = "demo/src/service.rs::Service.prune"
	const file = "demo/Cargo.toml"
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": "mod service; pub use service::Service;",
		"demo/src/service.rs": `pub struct Service;
impl Service {
    pub fn from_transport() -> Result<Self, ()> { Ok(Self) }
    pub fn prune(&self) {}
}`,
		"demo/tests/exercise.rs": `use demo::Service;
fn exercise() { let service = Service::from_transport().unwrap(); service.prune(); }`,
	})
	cargo, err := languages.NewTOMLExtractor().Extract(file, []byte("[package]\nname = 'demo'\n"))
	require.NoError(t, err)
	for _, n := range cargo.Nodes {
		g.AddNode(n)
	}
	manifest := g.GetNode(file)
	// Use a package-only manifest and temporarily deny the conventional root.
	// The library candidate must already carry the ordinary wildcard target.
	delete(manifest.Meta, "cargo_default_library_root")
	var original graph.Edge
	for _, e := range g.GetOutEdges(caller) {
		if e.To == "unresolved::*.prune" {
			original = *e
		}
	}
	require.Equal(t, rustLibraryResultVia, original.Meta["via"])
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	get := func() *graph.Edge {
		for _, e := range g.GetOutEdges(caller) {
			if e.To == target {
				return e
			}
		}
		return nil
	}
	ordinary := get()
	require.NotNil(t, ordinary, "a failed proof must preserve the generic unique method link")
	origin, confidence, resolution := ordinary.Origin, ordinary.Confidence, ordinary.Meta["resolution"]
	require.NotEqual(t, rustLibraryResultResolution, resolution)

	manifest.Meta["cargo_default_library_root"] = true
	ResolveRustScopeCalls(g)
	require.Equal(t, []string{target}, rustLibraryProvedTargets(g, caller))
	delete(manifest.Meta, "cargo_default_library_root")
	ResolveRustScopeCalls(g)
	require.Empty(t, rustLibraryProvedTargets(g, caller))
	ordinary = get()
	require.NotNil(t, ordinary, "a revoked proof must rerun the ordinary method resolver")
	require.Equal(t, origin, ordinary.Origin)
	require.Equal(t, confidence, ordinary.Confidence)
	require.Equal(t, resolution, ordinary.Meta["resolution"])
}
