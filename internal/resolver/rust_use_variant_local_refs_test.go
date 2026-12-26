package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustMacroDeclaredModuleStructLiteralInstantiates(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `macro_rules! feature { ($($item:item)*) => { $($item)* } }
feature! { mod task; }
pub mod decoy;
pub mod user;`,
		"demo/src/task.rs":  `pub struct TaskMeta { pub id: u32 }`,
		"demo/src/decoy.rs": `pub struct TaskMeta { pub id: u32 }`,
		"demo/src/user.rs": `use crate::task::TaskMeta;
use crate::decoy::TaskMeta as DecoyMeta;
fn make() { let _ = TaskMeta { id: 7 }; }
fn make_decoy() { let _ = DecoyMeta { id: 7 }; }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	make := requireRustNode(t, g, "make", "demo/src/user.rs", graph.KindFunction)
	requireEdge(t, g, make.ID, "demo/src/task.rs::TaskMeta", graph.EdgeInstantiates, "a struct literal through a macro-declared module instantiates its type")
	requireEdge(t, g, "demo/src/user.rs", "demo/src/task.rs::TaskMeta", graph.EdgeReferences, "the use line references the imported type")
	for _, e := range g.GetOutEdges(make.ID) {
		require.NotEqual(t, "demo/src/decoy.rs::TaskMeta", e.To, "the same-named decoy must not win by basename")
	}
	decoy := requireRustNode(t, g, "make_decoy", "demo/src/user.rs", graph.KindFunction)
	requireEdge(t, g, decoy.ID, "demo/src/decoy.rs::TaskMeta", graph.EdgeInstantiates, "the decoy path itself still resolves to the decoy")
}

func TestRustVariantFormsReferenceParentEnum(t *testing.T) {
	const enumID = "demo/src/kinds.rs::Kind"
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `pub mod kinds;
pub mod decoy;
pub mod user;`,
		"demo/src/kinds.rs": `pub enum Kind { Alpha, Beta { size: u32 }, Gamma(u32) }
pub struct Meter;
impl Meter { pub const MAX: u32 = 3; }`,
		"demo/src/decoy.rs": `pub enum Kind { Alpha, Beta { size: u32 }, Gamma(u32) }`,
		"demo/src/user.rs": `use crate::kinds::Kind as K;
use crate::kinds::Kind::Beta as ImportedBeta;
use crate::kinds::Meter;
fn named() { let _ = K::Beta { size: 1 }; }
fn unit() { let _ = K::Alpha; }
fn tuple() { let _ = K::Gamma(1); }
fn pattern(k: K) -> u32 { match k { K::Beta { size } => size, K::Alpha => 0, K::Gamma(v) => v } }
fn bare() { let _ = ImportedBeta { size: 2 }; }
fn qualified() { let _ = crate::kinds::Kind::Gamma(3); }
fn assoc() { let _ = Meter::MAX; }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for fnName, variant := range map[string]string{
		"named":     enumID + ".Beta",
		"unit":      enumID + ".Alpha",
		"tuple":     enumID + ".Gamma",
		"pattern":   enumID + ".Beta",
		"bare":      enumID + ".Beta",
		"qualified": enumID + ".Gamma",
	} {
		fn := requireRustNode(t, g, fnName, "demo/src/user.rs", graph.KindFunction)
		requireEdge(t, g, fn.ID, variant, graph.EdgeReferences, "variant form references its variant")
		requireEdge(t, g, fn.ID, enumID, graph.EdgeReferences, "variant form retains its parent enum")
		for _, e := range g.GetOutEdges(fn.ID) {
			require.NotContains(t, e.To, "decoy", "the same-named decoy enum must not be credited")
		}
	}
	for _, fnName := range []string{"named", "pattern", "bare"} {
		fn := requireRustNode(t, g, fnName, "demo/src/user.rs", graph.KindFunction)
		requireEdge(t, g, fn.ID, enumID+".Beta.size", graph.EdgeReferences, "named payload field")
	}
	pattern := requireRustNode(t, g, "pattern", "demo/src/user.rs", graph.KindFunction)
	requireEdge(t, g, pattern.ID, enumID+".Alpha", graph.EdgeReferences, "unit pattern variant")
	requireEdge(t, g, pattern.ID, enumID+".Gamma", graph.EdgeReferences, "tuple pattern variant")
	assoc := requireRustNode(t, g, "assoc", "demo/src/user.rs", graph.KindFunction)
	requireEdge(t, g, assoc.ID, "demo/src/kinds.rs::Meter.MAX", graph.EdgeReferences, "Type::MAX is an associated const, not a variant")
	requireEdge(t, g, assoc.ID, "demo/src/kinds.rs::Meter", graph.EdgeReferences, "associated const access retains its type")
}

func TestRustUseTreeLeavesReferenceImportedTypes(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `pub mod kinds;
pub mod user;
pub mod glob_only;`,
		"demo/src/kinds.rs": `pub enum Kind { Alpha }
pub struct Other { pub n: u32 }
pub const MAX: u32 = 3;
pub struct HashMap { pub n: u32 }`,
		"demo/src/user.rs": `use crate::kinds::{Kind, Other as Renamed, MAX};
use std::collections::HashMap;
fn local_use() { use crate::kinds::Other; let _ = Other { n: 1 }; }`,
		"demo/src/glob_only.rs": `use crate::kinds::*;
pub fn nothing() {}`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, target := range []string{
		"demo/src/kinds.rs::Kind",
		"demo/src/kinds.rs::Other",
		"demo/src/kinds.rs::MAX",
	} {
		requireEdge(t, g, "demo/src/user.rs", target, graph.EdgeReferences, "grouped/aliased use leaf references its source")
	}
	localUse := requireRustNode(t, g, "local_use", "demo/src/user.rs", graph.KindFunction)
	requireEdge(t, g, localUse.ID, "demo/src/kinds.rs::Other", graph.EdgeReferences, "a function-local use references its type from the function")
	foundStd := false
	for _, e := range g.GetOutEdges("demo/src/user.rs") {
		require.NotEqual(t, "demo/src/kinds.rs::HashMap", e.To, "a std import must not bind the same-named local type")
		if e.Kind == graph.EdgeReferences && strings.Contains(e.To, "std::collections::HashMap") {
			foundStd = true
		}
	}
	require.True(t, foundStd, "the std use stays an unresolved full path")
	for _, e := range g.GetOutEdges("demo/src/glob_only.rs") {
		if e.Kind == graph.EdgeReferences {
			require.NotEqual(t, "demo/src/kinds.rs::Kind", e.To, "a glob import names no specific type")
		}
	}
}

func TestRustFunctionLocalConstShadowsCrateConst(t *testing.T) {
	const lib = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		lib: `pub const STEP: u32 = 100;
pub fn count() -> u32 { const STEP: u32 = 3; STEP + 1 }
pub fn shadowed() -> u32 {
    const STEP: u32 = 4;
    { const STEP: u32 = 5; STEP }
}
pub fn sibling() -> u32 { STEP + 1 }
pub fn let_shadow() -> u32 { let STEP = 9; STEP + 1 }`,
	})
	New(g).ResolveAll()
	ResolveValueRefs(g)
	ResolveRustScopeCalls(g)
	var crateStep string
	locals := map[int]string{} // start line -> node ID for block-local STEPs
	for _, n := range g.FindNodesByName("STEP") {
		if n.Kind != graph.KindConstant || n.FilePath != lib {
			continue
		}
		if n.Meta["rust_block_local"] == true {
			locals[n.StartLine] = n.ID
		} else {
			crateStep = n.ID
		}
	}
	require.NotEmpty(t, crateStep)
	require.Len(t, locals, 3, "three function-local STEP declarations")
	count := requireRustNode(t, g, "count", lib, graph.KindFunction)
	requireEdge(t, g, count.ID, locals[2], graph.EdgeReads, "the function-local const owns its read")
	for _, e := range g.GetOutEdges(count.ID) {
		require.NotEqual(t, crateStep, e.To, "the crate STEP must not steal a shadowed read (edges: %v)", e.Kind)
	}
	shadowed := requireRustNode(t, g, "shadowed", lib, graph.KindFunction)
	requireEdge(t, g, shadowed.ID, locals[5], graph.EdgeReads, "the innermost block const owns the inner read")
	for _, e := range g.GetOutEdges(shadowed.ID) {
		require.NotEqual(t, locals[4], e.To)
		require.NotEqual(t, crateStep, e.To)
	}
	sibling := requireRustNode(t, g, "sibling", lib, graph.KindFunction)
	requireEdge(t, g, sibling.ID, crateStep, graph.EdgeReads, "an unshadowed read still reaches the crate const")
	letShadow := requireRustNode(t, g, "let_shadow", lib, graph.KindFunction)
	for _, e := range g.GetOutEdges(letShadow.ID) {
		for line, id := range locals {
			require.NotEqualf(t, id, e.To, "a let binding shadows the local consts (line %d)", line)
		}
	}
}

func TestRustGlobImportedConstantReadResolves(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `pub mod a;
pub mod b;
pub mod user;
pub mod competing;`,
		"demo/src/a.rs": `pub const STEP: u32 = 1;
pub struct Widget { pub size: u8 }`,
		"demo/src/b.rs": `pub const STEP: u32 = 2;
pub struct Widget { pub size: u8 }`,
		"demo/src/user.rs": `use crate::a::*;
fn run() -> u32 { let _w = Widget { size: 1 }; STEP }`,
		"demo/src/competing.rs": `use crate::a::*;
use crate::b::*;
fn run() -> u32 { STEP }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	run := requireRustNode(t, g, "run", "demo/src/user.rs", graph.KindFunction)
	requireEdge(t, g, run.ID, "demo/src/a.rs::STEP", graph.EdgeReferences, "a bare constant read through a glob import references the constant")
	requireEdge(t, g, run.ID, "demo/src/a.rs::Widget", graph.EdgeInstantiates, "a struct literal through the same glob still instantiates")
	competing := requireRustNode(t, g, "run", "demo/src/competing.rs", graph.KindFunction)
	for _, e := range g.GetOutEdges(competing.ID) {
		if e.Kind == graph.EdgeReferences || e.Kind == graph.EdgeReads {
			require.NotEqual(t, "demo/src/a.rs::STEP", e.To, "competing globs must not pick a provider")
			require.NotEqual(t, "demo/src/b.rs::STEP", e.To, "competing globs must not pick a provider")
		}
	}
}
