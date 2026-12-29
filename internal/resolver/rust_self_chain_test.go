package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustSelfReturningFactoryChain(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"src/lib.rs": `pub struct Settings(pub u64);
impl Default for Settings { fn default() -> Self { Self(0) } }
impl Settings {
    pub fn named(self) -> Self { self }
    pub fn with_timeout(self, ms: u64) -> Self { Self(ms) }
    pub fn switch(self) -> OtherSettings { OtherSettings }
}
struct OtherSettings;
impl OtherSettings { fn with_timeout(self, _: u64) {} }
struct Factory;
impl Factory { fn new() -> OtherSettings { OtherSettings } }
fn cross_type() { Factory::new().with_timeout(50); }`,
		"src/owned.rs": `pub struct Factory;
impl Factory {
    pub fn new() -> Self { Self }
    pub fn ready(self) -> bool { true }
}
fn local() { crate::owned::Factory::new().ready(); }
fn external() { foreign::Factory::new().ready(); }`,
		"src/decoy.rs": `pub struct RawRequest;
impl RawRequest { pub fn with_timeout(self, _: u64) -> Self { self } }`,
		"tests/options.rs": `use demo::Settings;
use demo::derived::{Derived, NoDefault};
#[test]
fn checks_timeout() {
    let settings = Settings::default()
        .named()
        .with_timeout(50);
    assert_eq!(settings.0, 50);
}
fn unproved() {
    Unknown::new().with_timeout(50);
}
fn changed_type() {
    Settings::default().switch().with_timeout(50);
}
#[test]
fn derived_default() {
    Derived::default().named().with_timeout(50);
}
fn missing_default() {
    NoDefault::default().with_timeout(50);
}`,
		"src/derived.rs": `#[derive(Default)]
pub struct Derived;
impl Derived {
    pub fn named(self) -> Self { self }
    pub fn with_timeout(self, _: u64) -> Self { self }
}
pub struct NoDefault;
impl NoDefault { pub fn with_timeout(self, _: u64) -> Self { self } }`,
	})
	addRustDispatchManifest(t, g, "Cargo.toml", "demo")
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, tc := range []struct{ caller, target string }{
		{"local", "src/owned.rs::Factory.ready"},
		{"external", "unresolved::*.ready"},
	} {
		fn := requireRustNode(t, g, tc.caller, "src/owned.rs", graph.KindFunction)
		requireEdge(t, g, fn.ID, tc.target, graph.EdgeCalls, "qualified factories need exact owner evidence")
		if tc.caller == "external" {
			for _, e := range g.GetOutEdges(fn.ID) {
				require.NotEqual(t, "src/owned.rs::Factory.ready", e.To)
			}
		}
	}
	settings := g.GetNode("src/lib.rs::Settings.with_timeout")
	other := g.GetNode("src/lib.rs::OtherSettings.with_timeout")
	require.NotNil(t, settings)
	require.NotNil(t, other)
	decoy := requireRustNode(t, g, "with_timeout", "src/decoy.rs", graph.KindMethod)
	covered := requireRustNode(t, g, "checks_timeout", "tests/options.rs", graph.KindFunction)
	unproved := requireRustNode(t, g, "unproved", "tests/options.rs", graph.KindFunction)
	changed := requireRustNode(t, g, "changed_type", "tests/options.rs", graph.KindFunction)
	local := requireRustNode(t, g, "cross_type", "src/lib.rs", graph.KindFunction)
	requireEdge(t, g, covered.ID, settings.ID, graph.EdgeCalls, "qualified factory and Self returns prove the method owner")
	requireEdge(t, g, local.ID, other.ID, graph.EdgeCalls, "preserve existing same-file concrete return inference")
	derived := requireRustNode(t, g, "derived_default", "tests/options.rs", graph.KindFunction)
	requireEdge(t, g, derived.ID, "src/derived.rs::Derived.with_timeout", graph.EdgeCalls, "a derive proves the default receiver")
	missing := requireRustNode(t, g, "missing_default", "tests/options.rs", graph.KindFunction)
	requireEdge(t, g, missing.ID, "unresolved::*.with_timeout", graph.EdgeCalls, "an unrelated derive is not evidence")
	for _, from := range []*graph.Node{covered, unproved, changed} {
		for _, edge := range g.GetOutEdges(from.ID) {
			if edge.Kind == graph.EdgeCalls {
				require.NotEqual(t, decoy.ID, edge.To)
				if from != covered {
					require.NotEqual(t, settings.ID, edge.To, "an unproved chain must not grant test credit")
				}
			}
		}
	}
}
