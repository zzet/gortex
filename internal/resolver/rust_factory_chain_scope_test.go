package resolver

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// rustFactoryChainScopeGraph holds factory chains whose owner type is only
// reachable through a glob import, a foreign crate, or a binary crate, plus a
// builder -> product chain across files.
func rustFactoryChainScopeGraph(t *testing.T) graph.Store {
	t.Helper()
	g, _, _ := extractRustFixture(t, map[string]string{
		"src/owned.rs": `pub struct Factory;
impl Factory {
    pub fn new() -> Self { Self }
    pub fn ready(self) -> bool { true }
}`,
		// foreign types reach these files only through a glob import
		"src/glob.rs": `use foreign::*;
fn via_glob() { Factory::new().ready(); }`,
		"tests/it_glob.rs": `use other_crate::*;
#[test]
fn it_glob() { Factory::new().ready(); }`,
		"tests/it_named.rs": `use other_crate::Factory;
#[test]
fn it_named() { Factory::new().ready(); }`,
		// a binary target is its own crate: crate::owned is src/bin/owned.rs
		"src/bin/owned.rs": `pub struct Factory;
impl Factory {
    pub fn new() -> Self { Self }
    pub fn ready(self) -> bool { false }
}`,
		"src/bin/tool.rs": `mod owned;
fn main() { crate::owned::Factory::new().ready(); }`,
		"src/builder.rs": `use crate::product::Product;
pub struct Builder;
impl Builder {
    pub fn new() -> Self { Self }
    pub fn build(self) -> Product { Product }
}`,
		"src/product.rs": `pub struct Product;
impl Product { pub fn run(&self) -> u8 { 1 } }`,
		"src/user.rs": `use crate::builder::Builder;
struct Product;
impl Product { fn run(&self) {} }
fn uses() { Builder::new().build().run(); }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	ResolveFactoryChains(g)
	return g
}

func rustCallTargets(g graph.Store, from string) []string {
	var out []string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls {
			out = append(out, e.To)
		}
	}
	return out
}

// TestRustFactoryChainNeedsOwnerProof: a glob or foreign-crate import does
// not prove that Factory is the local src/owned.rs type.
func TestRustFactoryChainNeedsOwnerProof(t *testing.T) {
	g := rustFactoryChainScopeGraph(t)
	for _, from := range []string{"src/glob.rs::via_glob", "tests/it_glob.rs::it_glob", "tests/it_named.rs::it_named"} {
		for _, to := range rustCallTargets(g, from) {
			if to == "src/owned.rs::Factory.ready" {
				t.Errorf("%s credited the local Factory.ready without owner proof", from)
			}
		}
	}
}

// TestRustFactoryChainBinCrate: crate:: inside src/bin/ names the binary
// crate, so it must not bind to the library's module of the same name.
func TestRustFactoryChainBinCrate(t *testing.T) {
	g := rustFactoryChainScopeGraph(t)
	for _, to := range rustCallTargets(g, "src/bin/tool.rs::main") {
		if to == "src/owned.rs::Factory.ready" {
			t.Errorf("the binary crate's crate::owned bound to the library module")
		}
	}
}

// The intermediate return is explicitly imported by the builder's module.
// A different or absent import at the call site must not redirect that hop.
func TestRustFactoryChainBuilderProductFollowsReturnImport(t *testing.T) {
	g := rustFactoryChainScopeGraph(t)
	requireEdge(t, g, "src/user.rs::uses", "src/product.rs::Product.run", graph.EdgeCalls,
		"resolve the result type in the module declaring build")
}
