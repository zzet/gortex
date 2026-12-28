package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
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
pub trait AsyncRead {}
pub static SHARED: u32 = 0;
pub struct HashMap { pub n: u32 }`,
		"demo/src/user.rs": `use crate::kinds::{Kind, Other as Renamed, MAX, AsyncRead, SHARED};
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
		"demo/src/kinds.rs::AsyncRead",
		"demo/src/kinds.rs::SHARED",
	} {
		requireEdge(t, g, "demo/src/user.rs", target, graph.EdgeReferences, "grouped/aliased use leaf references its source item (type, trait or static)")
	}
	localUse := requireRustNode(t, g, "local_use", "demo/src/user.rs", graph.KindFunction)
	requireEdge(t, g, localUse.ID, "demo/src/kinds.rs::Other", graph.EdgeReferences, "a function-local use references its type from the function")
	for _, e := range g.GetOutEdges("demo/src/user.rs") {
		require.NotEqual(t, "demo/src/kinds.rs::HashMap", e.To, "a std import must not bind the same-named local type")
		require.NotContains(t, e.To, "std::collections::HashMap", "std use leaves emit no permanent unresolved rows")
	}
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

func TestRustCrossCrateVariantAndAssociatedConstKeepParentType(t *testing.T) {
	for _, tc := range []struct {
		name, providerProject string
		separate, want        bool
	}{
		{"workspace", "client", false, true},
		{"separate repositories", "client", true, true},
		{"unrelated repository", "other", true, false},
		{"unconfigured repository", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			for file, source := range map[string]string{
				"a/src/lib.rs": `use alpha::{Kind, Meter};
fn unit() { let _ = Kind::Alpha; }
fn assoc() { let _ = Meter::MAX; }
fn tuple() { let _ = Kind::Gamma(1); }
fn qualified() { let _ = alpha::Meter::MAX; }
fn pattern(k: alpha::Kind) -> u32 {
    match k { alpha::Kind::Beta { size } => size, _ => 0 }
}`,
				"b/src/lib.rs": `pub enum Kind { Alpha, Beta { size: u32 }, Gamma(u32) }
pub struct Meter;
impl Meter { pub const MAX: u32 = 3; }`,
			} {
				result, err := languages.NewRustExtractor().Extract(file, []byte(source))
				require.NoError(t, err)
				for _, n := range result.Nodes {
					n.ProjectID = "client"
					if tc.separate {
						n.RepoPrefix = file[:1]
						if n.RepoPrefix == "b" {
							n.ProjectID = tc.providerProject
						}
					}
				}
				addRustExtraction(g, result)
			}
			for file, source := range map[string]string{
				"b/Cargo.toml": "[package]\nname = \"alpha\"\n",
				"a/Cargo.toml": "[package]\nname = \"app\"\n[dependencies]\nalpha = { path = \"../b\" }\n",
			} {
				manifest, err := languages.NewTOMLExtractor().Extract(file, []byte(source))
				require.NoError(t, err)
				for _, n := range manifest.Nodes {
					n.ProjectID = "client"
					if tc.separate {
						n.RepoPrefix = file[:1]
						if n.RepoPrefix == "b" {
							n.ProjectID = tc.providerProject
						}
					}
				}
				addRustExtraction(g, manifest)
			}
			New(g).ResolveAll()
			NewCrossRepo(g).ResolveAll()
			ResolveRustScopeCalls(g)
			unit := requireRustNode(t, g, "unit", "a/src/lib.rs", graph.KindFunction)
			if !tc.want {
				refs := g.GetOutEdges(unit.ID)
				require.NotEmpty(t, refs)
				for _, e := range refs {
					require.NotContains(t, e.To, "b/src/lib.rs::Kind")
				}
				return
			}
			requireEdge(t, g, unit.ID, "b/src/lib.rs::Kind", graph.EdgeReferences, "a cross-crate variant keeps its parent enum")
			requireEdge(t, g, unit.ID, "b/src/lib.rs::Kind.Alpha", graph.EdgeReferences, "a cross-crate unit variant binds through the Cargo-aware path")
			for _, kind := range []string{"assoc", "qualified"} {
				assoc := requireRustNode(t, g, kind, "a/src/lib.rs", graph.KindFunction)
				requireEdge(t, g, assoc.ID, "b/src/lib.rs::Meter", graph.EdgeReferences, "a cross-crate associated const keeps its parent type")
				requireEdge(t, g, assoc.ID, "b/src/lib.rs::Meter.MAX", graph.EdgeReferences, "a cross-crate associated const binds through the Cargo-aware path")
			}
			for _, fnName := range []string{"tuple", "pattern"} {
				fn := requireRustNode(t, g, fnName, "a/src/lib.rs", graph.KindFunction)
				requireEdge(t, g, fn.ID, "b/src/lib.rs::Kind", graph.EdgeReferences, "a cross-crate tuple/pattern variant keeps its parent enum")
			}
		})
	}
}

func TestRustInlineModuleExactQualifierJoinsFileAndScope(t *testing.T) {
	const foo = "demo/src/foo.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": "pub mod foo;\n",
		foo: `pub enum Kind { Alpha, Beta { size: u32 } }
pub mod other { pub enum Kind { Alpha, Beta { size: u32 } } }
fn direct() { let _ = self::Kind::Beta { size: 1 }; }
fn nested() { let _ = self::other::Kind::Beta { size: 1 }; }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	kinds := map[string]string{}
	for _, n := range g.FindNodesByName("Kind") {
		if n.FilePath == foo && n.Kind == graph.KindType {
			scope, _ := n.Meta["scope_mod"].(string)
			kinds[scope] = n.ID
		}
	}
	require.Len(t, kinds, 2, "both Kind enums in foo.rs are present")
	direct := requireRustNode(t, g, "direct", foo, graph.KindFunction)
	requireEdge(t, g, direct.ID, kinds[""], graph.EdgeReferences, "self::Kind is foo::Kind, not foo::other::Kind")
	requireEdge(t, g, direct.ID, kinds[""]+".Beta", graph.EdgeReferences, "the direct variant binds its own enum's variant")
	nested := requireRustNode(t, g, "nested", foo, graph.KindFunction)
	requireEdge(t, g, nested.ID, kinds["other"], graph.EdgeReferences, "self::other::Kind is foo::other::Kind")
	requireEdge(t, g, nested.ID, kinds["other"]+".Beta", graph.EdgeReferences, "the nested variant binds its own enum's variant")
	for _, e := range g.GetOutEdges(direct.ID) {
		require.NotEqual(t, kinds["other"]+".Beta", e.To, "the decoy nested variant must not be credited")
	}
	for _, e := range g.GetOutEdges(nested.ID) {
		require.NotEqual(t, kinds[""]+".Beta", e.To, "the decoy direct variant must not be credited")
	}
}

func TestRustReexportedEnumVariantKeepsParentType(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `pub mod kinds;
pub use kinds::Kind;
pub mod user;`,
		"demo/src/kinds.rs": `pub enum Kind { Alpha, Gamma(u32) }`,
		"demo/src/user.rs": `use crate::Kind;
fn unit() { let _ = Kind::Alpha; }
fn tuple() { let _ = Kind::Gamma(1); }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, fnName := range []string{"unit", "tuple"} {
		fn := requireRustNode(t, g, fnName, "demo/src/user.rs", graph.KindFunction)
		requireEdge(t, g, fn.ID, "demo/src/kinds.rs::Kind", graph.EdgeReferences, "a re-exported enum keeps its parent type link")
	}
}

func TestRustInlineModuleVariantKeepsParentType(t *testing.T) {
	const lib = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		lib: `pub mod kinds { pub enum Kind { Alpha, Beta { size: u32 } } }
fn unit() { let _ = kinds::Kind::Alpha; }
fn named() { let _ = kinds::Kind::Beta { size: 1 }; }
fn pattern(k: kinds::Kind) -> u32 { match k { kinds::Kind::Beta { size } => size, _ => 0 } }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for fnName, variant := range map[string]string{
		"unit":    lib + "::Kind.Alpha",
		"named":   lib + "::Kind.Beta",
		"pattern": lib + "::Kind.Beta",
	} {
		fn := requireRustNode(t, g, fnName, lib, graph.KindFunction)
		requireEdge(t, g, fn.ID, lib+"::Kind", graph.EdgeReferences, "an inline-module enum keeps its parent type link")
		requireEdge(t, g, fn.ID, variant, graph.EdgeReferences, "an inline-module variant binds")
	}
	for _, fnName := range []string{"named", "pattern"} {
		fn := requireRustNode(t, g, fnName, lib, graph.KindFunction)
		requireEdge(t, g, fn.ID, lib+"::Kind.Beta.size", graph.EdgeReferences, "an inline-module payload field binds")
	}
}

func TestRustBinaryCallerVariantKeepsParentType(t *testing.T) {
	const main = "demo/src/main.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		main: `mod kinds { pub enum Kind { Alpha, Beta { size: u32 } } }
fn unit() { let _ = kinds::Kind::Alpha; }
fn named() { let _ = kinds::Kind::Beta { size: 1 }; }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, fnName := range []string{"unit", "named"} {
		fn := requireRustNode(t, g, fnName, main, graph.KindFunction)
		requireEdge(t, g, fn.ID, main+"::Kind", graph.EdgeReferences, "a binary caller keeps its parent enum link")
	}
	unit := requireRustNode(t, g, "unit", main, graph.KindFunction)
	requireEdge(t, g, unit.ID, main+"::Kind.Alpha", graph.EdgeReferences, "a binary caller binds the unit variant")
	named := requireRustNode(t, g, "named", main, graph.KindFunction)
	requireEdge(t, g, named.ID, main+"::Kind.Beta", graph.EdgeInstantiates, "a binary caller binds the named variant as its instantiation")
}

// A block const is visible inside a nested fn item in the same block, but
// not across a nested mod boundary; a parameter or let binding inside the
// nested fn shadows it, and none of these reads may fall through to the
// crate-level const of the same name.
func TestRustNestedFnBlockConstShadowsAndModBoundary(t *testing.T) {
	const lib = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		lib: `pub const STEP: u32 = 100;
pub fn outer() -> u32 {
    const STEP: u32 = 3;
    fn nestedread() -> u32 { STEP }
    nestedread()
}
pub fn paramshadow() -> u32 {
    const STEP: u32 = 4;
    fn nestedparam(STEP: u32) -> u32 { STEP }
    nestedparam(STEP)
}
pub fn letshadow() -> u32 {
    const STEP: u32 = 5;
    fn nestedlet() -> u32 { let STEP = 9; STEP }
    nestedlet()
}
pub fn withinmod() -> u32 {
    const STEP: u32 = 6;
    mod inner {
        pub fn nestedmod() -> u32 { STEP }
    }
    inner::nestedmod()
}`,
	})
	New(g).ResolveAll()
	ResolveValueRefs(g)
	ResolveRustScopeCalls(g)
	var crateStep string
	locals := map[int]string{}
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
	require.NotEmpty(t, crateStep, "the crate-level decoy exists")
	require.Len(t, locals, 4, "four block-local STEP declarations")
	noTo := func(fnID, target, why string) {
		for _, e := range g.GetOutEdges(fnID) {
			require.NotEqualf(t, target, e.To, "%s (via %s)", why, e.Kind)
		}
	}

	nestedRead := requireRustNode(t, g, "nestedread", lib, graph.KindFunction)
	requireEdge(t, g, nestedRead.ID, locals[3], graph.EdgeReads, "a nested fn reads the enclosing block const")
	noTo(nestedRead.ID, crateStep, "the crate decoy must not steal the nested read")

	nestedParam := requireRustNode(t, g, "nestedparam", lib, graph.KindFunction)
	noTo(nestedParam.ID, crateStep, "a parameter shadow must not resolve to the crate const")
	noTo(nestedParam.ID, locals[8], "a parameter shadow must not resolve to the block const either")
	paramShadow := requireRustNode(t, g, "paramshadow", lib, graph.KindFunction)
	requireEdge(t, g, paramShadow.ID, locals[8], graph.EdgeReads, "the call-site read in the enclosing body reads the block const")

	nestedLet := requireRustNode(t, g, "nestedlet", lib, graph.KindFunction)
	noTo(nestedLet.ID, crateStep, "a let shadow must not resolve to the crate const")
	noTo(nestedLet.ID, locals[13], "a let shadow must not resolve to the block const either")

	nestedMod := requireRustNode(t, g, "nestedmod", lib, graph.KindFunction)
	noTo(nestedMod.ID, locals[18], "a nested mod is a new scope: the enclosing block const is not visible inside it")
}
