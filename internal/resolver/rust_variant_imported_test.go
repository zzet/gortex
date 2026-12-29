package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func addRustManifest(t *testing.T, g graph.Store, file, source string) {
	t.Helper()
	manifest, err := languages.NewTOMLExtractor().Extract(file, []byte(source))
	require.NoError(t, err)
	addRustExtraction(g, manifest)
}

func addRustPackage(t *testing.T, g graph.Store, dir, name string) {
	t.Helper()
	addRustManifest(t, g, dir+"/Cargo.toml", "[package]\nname = \""+name+"\"\n")
}

func requireNoReferenceTo(t *testing.T, g graph.Store, from, target string) {
	t.Helper()
	for _, e := range g.GetOutEdges(from) {
		require.NotEqual(t, target, e.To)
	}
}

func requireOneReferenceTo(t *testing.T, g graph.Store, from, target string) {
	t.Helper()
	count := 0
	for _, e := range g.GetOutEdges(from) {
		if e.To == target && e.Kind == graph.EdgeReferences {
			count++
		}
	}
	require.Equal(t, 1, count, "exactly one references edge to %s", target)
}

func TestRustImportedVariantReferencesSameCrate(t *testing.T) {
	const lib = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		lib: `pub mod error;
pub mod other;
pub mod use_local;
pub mod glob_use;
pub mod named_over_glob;
pub mod competing;
pub mod ambiguous_named;
pub mod deceptive;
pub mod absolute_alias;
pub use error::Failure;
mod inline_checks {
    use super::error::Failure::Sold;
    fn inline_bare() { let _ = Sold(1); }
}`,
		"demo/src/error.rs": `pub enum Failure { TooOld { required: &'static str }, Sold(u8), Gone }
pub enum Hidden { Sealed(u8) }`,
		"demo/src/other.rs": `pub enum Other { Sold(u8), Gone }
pub enum Payload { Present { x: u8 }, Ping(u8) }
pub fn Sold(_: u8) {}`,
		"demo/src/use_local.rs": `use crate::error::Failure::TooOld;
use crate::error::Failure::Sold as Shipped;
use crate::error::Failure::Gone;
use crate::error::Failure as F;
fn bare_struct() { let _ = TooOld { required: "x" }; }
fn bare_tuple_alias() { let _ = Shipped(1); }
fn bare_unit(x: crate::error::Failure) -> u8 { match x { Gone => 1, _ => 0 } }
fn qualified_alias_tuple() { let _ = F::Sold(1); }
fn qualified_tuple() { let _ = crate::error::Failure::Sold(1); }
fn bare_struct_pattern(x: crate::error::Failure) -> &'static str {
    match x { TooOld { required } => required, _ => "" }
}
fn sibling_first() { use crate::other::Other::Sold as LocalSold; let _ = LocalSold(1); } fn sibling_second() { let _ = LocalSold(1); }
fn same_line_two() { let _ = crate::error::Failure::Sold(1); let _ = crate::other::Other::Sold(2); }`,
		"demo/src/glob_use.rs": `use crate::error::Failure::*;
fn glob_tuple() { let _ = Sold(1); }
fn glob_struct() { let _ = TooOld { required: "x" }; }
fn glob_unit_value() { let _ = Gone; }
fn glob_undeclared() { let _ = Missing(1); }
fn glob_shadowed(Sold: impl Fn(u8)) { let _ = Sold(1); }`,
		"demo/src/named_over_glob.rs": `use crate::error::Failure::*;
use crate::other::Other::Sold;
fn named_wins() { let _ = Sold(1); }`,
		"demo/src/competing.rs": `use crate::error::Failure::*;
use crate::other::Other::*;
fn competing() { let _ = Sold(1); }`,
		"demo/src/ambiguous_named.rs": `#[cfg(unix)] use crate::error::Failure::Sold;
#[cfg(windows)] use crate::other::Other::Sold;
fn ambiguous_named() { let _ = Sold(1); }`,
		"demo/src/deceptive.rs": `use crate::error::Failure::*;
use crate::other::Sold;
fn deceptive_named() { let _ = Sold(1); }`,
		"demo/src/absolute_alias.rs": `use ::other::Payload as Ext;
fn absolute_alias_struct() { let _ = Ext::Present { x: 1 }; }
fn absolute_alias_tuple() { let _ = Ext::Ping(1); }
fn absolute_qualified_tuple() { let _ = ::other::Payload::Ping(1); }`,
	})
	addRustPackage(t, g, "demo", "demo")
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)

	errorFile := "demo/src/error.rs"
	otherFile := "demo/src/other.rs"
	cases := []struct{ name, file, target string }{
		{"bare_struct", "demo/src/use_local.rs", errorFile + "::Failure.TooOld"},
		{"bare_tuple_alias", "demo/src/use_local.rs", errorFile + "::Failure.Sold"},
		{"bare_unit", "demo/src/use_local.rs", errorFile + "::Failure.Gone"},
		{"qualified_alias_tuple", "demo/src/use_local.rs", errorFile + "::Failure.Sold"},
		{"qualified_tuple", "demo/src/use_local.rs", errorFile + "::Failure.Sold"},
		{"bare_struct_pattern", "demo/src/use_local.rs", errorFile + "::Failure.TooOld"},
		{"glob_tuple", "demo/src/glob_use.rs", errorFile + "::Failure.Sold"},
		{"glob_struct", "demo/src/glob_use.rs", errorFile + "::Failure.TooOld"},
		{"glob_unit_value", "demo/src/glob_use.rs", errorFile + "::Failure.Gone"},
		{"named_wins", "demo/src/named_over_glob.rs", otherFile + "::Other.Sold"},
		{"inline_bare", lib, errorFile + "::Failure.Sold"},
		{"sibling_first", "demo/src/use_local.rs", otherFile + "::Other.Sold"},
	}
	for _, tc := range cases {
		fn := requireRustNode(t, g, tc.name, tc.file, graph.KindFunction)
		requireOneReferenceTo(t, g, fn.ID, tc.target)
	}
	field := requireRustNode(t, g, "bare_struct", "demo/src/use_local.rs", graph.KindFunction)
	requireEdge(t, g, field.ID, errorFile+"::Failure.TooOld.required", graph.EdgeReferences, "a bare struct variant names its payload field")
	pattern := requireRustNode(t, g, "bare_struct_pattern", "demo/src/use_local.rs", graph.KindFunction)
	requireEdge(t, g, pattern.ID, errorFile+"::Failure.TooOld.required", graph.EdgeReferences, "a bare struct pattern names its payload field")

	for _, tc := range []struct{ name, file string }{
		{"competing", "demo/src/competing.rs"},
		{"ambiguous_named", "demo/src/ambiguous_named.rs"},
		{"deceptive_named", "demo/src/deceptive.rs"},
		{"glob_undeclared", "demo/src/glob_use.rs"},
		{"glob_shadowed", "demo/src/glob_use.rs"},
	} {
		fn := requireRustNode(t, g, tc.name, tc.file, graph.KindFunction)
		requireNoReferenceTo(t, g, fn.ID, errorFile+"::Failure.Sold")
		requireNoReferenceTo(t, g, fn.ID, otherFile+"::Other.Sold")
	}
	// An absolute import names the extern prelude, not the same-crate
	// module of the same name: neither the alias nor the qualified
	// spelling may claim the sibling module's variant.
	for _, name := range []string{"absolute_alias_struct", "absolute_alias_tuple", "absolute_qualified_tuple"} {
		fn := requireRustNode(t, g, name, "demo/src/absolute_alias.rs", graph.KindFunction)
		requireNoReferenceTo(t, g, fn.ID, otherFile+"::Payload.Present")
		requireNoReferenceTo(t, g, fn.ID, otherFile+"::Payload.Present.x")
		requireNoReferenceTo(t, g, fn.ID, otherFile+"::Payload.Ping")
	}
	namedWins := requireRustNode(t, g, "named_wins", "demo/src/named_over_glob.rs", graph.KindFunction)
	requireNoReferenceTo(t, g, namedWins.ID, errorFile+"::Failure.Sold")
	// The same-line sibling's function-local import does not leak:
	// the stamp scopes the binding to sibling_first alone.
	siblingSecond := requireRustNode(t, g, "sibling_second", "demo/src/use_local.rs", graph.KindFunction)
	requireNoReferenceTo(t, g, siblingSecond.ID, otherFile+"::Other.Sold")
	// Two distinct enums' same-named variants on one line each keep
	// exactly one real reference; construction edges are separate.
	sameLine := requireRustNode(t, g, "same_line_two", "demo/src/use_local.rs", graph.KindFunction)
	requireOneReferenceTo(t, g, sameLine.ID, errorFile+"::Failure.Sold")
	requireOneReferenceTo(t, g, sameLine.ID, otherFile+"::Other.Sold")
}

// A scoped save re-runs the pass with a census that holds only the
// changed file's rows: the enum in model.rs is not seeded by name
// from `Status::Active`/`Status::*`, so a census-fed type index
// misses it and the imported variants stay unresolved until the next
// full resolve. Exact-name lookups keep save and full resolves equal.
func TestRustImportedVariantScopedSaveParity(t *testing.T) {
	const changedNamed = "app/src/storage.rs"
	const changedGlob = "app/src/glob_storage.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		"app/src/lib.rs": `pub mod model;
pub mod storage;
pub mod glob_storage;`,
		"app/src/model.rs":     `pub enum Status { Active, Closed(u8) }`,
		changedNamed:           "use crate::model::Status::Active;\nuse crate::model::Status::Closed;\nfn t() { let _ = Active; let _ = Closed(1); }",
		changedGlob:            "use crate::model::Status::*;\nfn g() { let _ = Active; let _ = Closed(2); }",
		"app/src/unrelated.rs": `fn unrelated() { let _ = 1; }`,
		"app/src/lib_extra.rs": `pub enum Unused { Idle }`,
	})
	var refs []*graph.Edge
	for e := range g.EdgesByKind(graph.EdgeReferences) {
		if e != nil && (e.FilePath == changedNamed || e.FilePath == changedGlob) && strings.HasPrefix(graph.UnresolvedName(e.To), rustVariantPrefix) {
			refs = append(refs, e)
		}
	}
	require.NotEmpty(t, refs, "the changed files carry bare variant leads")
	tNode := requireRustNode(t, g, "t", changedNamed, graph.KindFunction)
	gNode := requireRustNode(t, g, "g", changedGlob, graph.KindFunction)
	// The census a save builds: the changed files' functions, and no
	// types — Status lives in the unchanged model.rs.
	snap := &frameworkNodeSnapshot{byKind: map[graph.NodeKind][]*graph.Node{
		graph.KindFunction: {tNode, gNode},
		graph.KindType:     {},
	}}
	resolveRustScopeCalls(g, &frameworkPassCandidates{refs: refs, nodes: snap})
	for _, tc := range []struct{ from, target string }{
		{tNode.ID, "app/src/model.rs::Status.Active"},
		{tNode.ID, "app/src/model.rs::Status.Closed"},
		{gNode.ID, "app/src/model.rs::Status.Active"},
		{gNode.ID, "app/src/model.rs::Status.Closed"},
	} {
		requireOneReferenceTo(t, g, tc.from, tc.target)
	}
}

// A one-segment glob prefix is a module (or a bare local enum), never
// an extern crate: `use foreign::*` does not import the variants of
// the enums inside that module, and an unrelated bare name under it
// proves nothing. A glob of a bare local enum does import its variants.
func TestRustImportedVariantSingleSegmentGlob(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"src/lib.rs": `pub mod foreign;
pub mod local;
use foreign::*;
fn unrelated() {
    let _ = Shipped(1);
    let _ = Ok(1);
}`,
		"src/foreign.rs": `pub enum Thing { Shipped(u8) }`,
		"src/local.rs": `pub enum Failure { Sold(u8), Gone }
use Failure::*;
fn genuine() { let _ = Sold(1); }
fn genuine_unit() { let _ = Gone; }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)

	unrelated := requireRustNode(t, g, "unrelated", "src/lib.rs", graph.KindFunction)
	requireNoReferenceTo(t, g, unrelated.ID, "src/foreign.rs::Thing.Shipped")
	for _, e := range g.GetOutEdges(unrelated.ID) {
		if e.Kind == graph.EdgeReferences && !graph.IsUnresolvedTarget(e.To) {
			require.FailNow(t, "no resolved variant reference from an unrelated bare name", "%s", e.To)
		}
	}
	genuine := requireRustNode(t, g, "genuine", "src/local.rs", graph.KindFunction)
	requireOneReferenceTo(t, g, genuine.ID, "src/local.rs::Failure.Sold")
	unit := requireRustNode(t, g, "genuine_unit", "src/local.rs", graph.KindFunction)
	requireOneReferenceTo(t, g, unit.ID, "src/local.rs::Failure.Gone")
}

func TestRustImportedVariantReferencesCrossCrate(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `pub mod app;`,
		"demo/src/app.rs": `use storage::Order::Shipped;
use storage::Order::Labelled;
use storage::orders::Hidden::Sealed;
use store::Order::Shipped as RenamedShipped;
use devlib::Order::Shipped as DevShipped;
fn bare_cross_tuple() { let _ = Shipped(1); }
fn bare_cross_struct() { let _ = Labelled { code: 1 }; }
fn qualified_cross() { let _ = storage::Order::Shipped(2); }
fn direct_module_cross() { let _ = storage::orders::Order::Shipped(3); }
fn bare_private() { let _ = Sealed(1); }
fn private_qualified() { let _ = storage::orders::Secret::Open(1); }
fn private_module() { let _ = storage::hidden::Secret::Open(1); }
fn undeclared_crate() { let _ = nosuch::Order::Shipped(1); }
fn undeclared_sibling() { let _ = otherlib::Order::Shipped(1); }
fn renamed_qualified() { let _ = store::Order::Shipped(1); }
fn renamed_bare() { let _ = RenamedShipped(1); }
fn dev_in_src() { let _ = DevShipped(1); }`,
		"demo/tests/check.rs": `use storage::Order::{Labelled, Repr, Shipped};
use storage::orders::Order as RootOrder;
#[test]
fn integration_bare() {
    let _ = Shipped(1);
    let _ = Labelled { code: 2 };
}
fn integration_pattern(x: storage::Order) -> u8 {
    match x { Repr => 1, Shipped(_) => 2, _ => 0 }
}
fn integration_qualified() { let _ = storage::Order::Shipped(1); }
fn integration_alias() { let _ = RootOrder::Labelled { code: 3 }; }
fn integration_dev() { let _ = devlib::Order::Shipped(1); }`,
		"storage/src/lib.rs": `pub mod orders;
pub use orders::Order;
mod hidden { pub enum Secret { Open(u8) } }`,
		"storage/src/orders.rs": `pub enum Order { Shipped(u8), Labelled { code: u8 }, Repr }
enum Hidden { Sealed(u8) }
enum Secret { Open(u8) }`,
		"otherlib/src/lib.rs": `pub mod orders;
pub use orders::Order;`,
		"otherlib/src/orders.rs": `pub enum Order { Shipped(u8) }`,
		"devlib/src/lib.rs":      `pub enum Order { Shipped(u8) }`,
	})
	addRustManifest(t, g, "demo/Cargo.toml", `[package]
name = "demo"
[dependencies]
storage = { path = "../storage" }
store = { package = "storage", path = "../storage" }
[dev-dependencies]
devlib = { path = "../devlib" }
`)
	addRustPackage(t, g, "storage", "storage")
	addRustPackage(t, g, "otherlib", "otherlib")
	addRustPackage(t, g, "devlib", "devlib")
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)

	orders := "storage/src/orders.rs"
	cases := []struct{ name, file, target string }{
		{"bare_cross_tuple", "demo/src/app.rs", orders + "::Order.Shipped"},
		{"bare_cross_struct", "demo/src/app.rs", orders + "::Order.Labelled"},
		{"qualified_cross", "demo/src/app.rs", orders + "::Order.Shipped"},
		{"direct_module_cross", "demo/src/app.rs", orders + "::Order.Shipped"},
		{"integration_bare", "demo/tests/check.rs", orders + "::Order.Shipped"},
		{"integration_qualified", "demo/tests/check.rs", orders + "::Order.Shipped"},
		{"integration_alias", "demo/tests/check.rs", orders + "::Order.Labelled"},
		{"renamed_qualified", "demo/src/app.rs", orders + "::Order.Shipped"},
		{"renamed_bare", "demo/src/app.rs", orders + "::Order.Shipped"},
		{"integration_dev", "demo/tests/check.rs", "devlib/src/lib.rs::Order.Shipped"},
	}
	for _, tc := range cases {
		fn := requireRustNode(t, g, tc.name, tc.file, graph.KindFunction)
		requireOneReferenceTo(t, g, fn.ID, tc.target)
		requireNoReferenceTo(t, g, fn.ID, "otherlib/src/orders.rs::Order.Shipped")
	}
	bare := requireRustNode(t, g, "bare_cross_struct", "demo/src/app.rs", graph.KindFunction)
	requireEdge(t, g, bare.ID, orders+"::Order.Labelled.code", graph.EdgeReferences, "a cross-crate bare struct variant names its payload field")
	integration := requireRustNode(t, g, "integration_bare", "demo/tests/check.rs", graph.KindFunction)
	requireEdge(t, g, integration.ID, orders+"::Order.Labelled", graph.EdgeReferences, "an integration test names the dependency variant")
	requireEdge(t, g, integration.ID, orders+"::Order.Labelled.code", graph.EdgeReferences, "an integration test names the dependency payload field")
	pattern := requireRustNode(t, g, "integration_pattern", "demo/tests/check.rs", graph.KindFunction)
	requireEdge(t, g, pattern.ID, orders+"::Order.Repr", graph.EdgeReferences, "an imported unit variant pattern binds across crates")
	requireEdge(t, g, pattern.ID, orders+"::Order.Shipped", graph.EdgeReferences, "a qualified tuple pattern binds across crates")

	for _, tc := range []struct{ name, file, wrong string }{
		{"bare_private", "demo/src/app.rs", orders + "::Hidden.Sealed"},
		{"private_qualified", "demo/src/app.rs", orders + "::Secret.Open"},
		{"private_module", "demo/src/app.rs", "storage/src/lib.rs::Secret.Open"},
		{"undeclared_crate", "demo/src/app.rs", orders + "::Order.Shipped"},
		{"undeclared_sibling", "demo/src/app.rs", "otherlib/src/orders.rs::Order.Shipped"},
		{"dev_in_src", "demo/src/app.rs", "devlib/src/lib.rs::Order.Shipped"},
	} {
		fn := requireRustNode(t, g, tc.name, tc.file, graph.KindFunction)
		requireNoReferenceTo(t, g, fn.ID, tc.wrong)
	}
}
