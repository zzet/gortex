package resolver

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// rustTypePathGraph extracts every file, adds the batch to a fresh
// graph and runs the generic resolver — the pass named field, param,
// return and let type-use edges bind through.
func rustTypePathGraph(t *testing.T, files map[string]string) *graph.Graph {
	t.Helper()
	g := graph.New()
	for path, src := range files {
		result, err := languages.NewRustExtractor().Extract(path, []byte(src))
		require.NoError(t, err, path)
		if result.Tree != nil {
			defer result.Tree.Close()
		}
		g.AddBatch(result.Nodes, result.Edges)
	}
	New(g).ResolveAll()
	return g
}

func rustTypePathTarget(t *testing.T, g graph.Store, from string, kind graph.EdgeKind) string {
	t.Helper()
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == kind {
			return e.To
		}
	}
	t.Fatalf("no %s edge from %s", kind, from)
	return ""
}

// A qualifier must win over a same-named type in another module: the
// exported left::Row is the canonical-looking definition, but the
// written crate::right::Row names the right one.
func TestRustQualifiedFieldTypeBindsByModuleNotBasename(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod left;
mod right;
pub struct Statement {
    pub row: crate::right::Row,
}
pub fn make(row: crate::right::Row) -> crate::left::Out {
    let local: crate::right::Row = row;
    crate::left::Out
}
`,
		"src/left.rs": `
pub struct Row;
pub struct Out;
`,
		"src/right.rs": `
pub struct Row;
`,
	})
	require.Equal(t, "src/right.rs::Row",
		rustTypePathTarget(t, g, "src/lib.rs::Statement.row", graph.EdgeTypedAs))
	require.Equal(t, "src/right.rs::Row",
		rustTypePathTarget(t, g, "src/lib.rs::make#param:row@0", graph.EdgeTypedAs))
	require.Equal(t, "src/left.rs::Out",
		rustTypePathTarget(t, g, "src/lib.rs::make", graph.EdgeReturns))
	// The let-binding edge is owned by the enclosing function.
	found := false
	for _, e := range g.GetOutEdges("src/lib.rs::make") {
		if e.Kind == graph.EdgeTypedAs && e.To == "src/right.rs::Row" {
			found = true
		}
	}
	require.True(t, found, "let type-use must bind to right::Row")
}

// A qualified path that names nothing in its module must stay
// unresolved: the same-named type in another module is not a guess
// the writer made.
func TestRustQualifiedMissingTypeDoesNotBindNamesake(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod left;
mod right;
pub struct Statement {
    pub row: crate::right::Missing,
}
`,
		"src/left.rs": `
pub struct Missing;
`,
		"src/right.rs": `
pub struct Other;
`,
	})
	require.Equal(t, "unresolved::Missing",
		rustTypePathTarget(t, g, "src/lib.rs::Statement.row", graph.EdgeTypedAs))
}

// A module-private type used inside its own module binds there, not
// to an exported same-named type elsewhere.
func TestRustModulePrivateTypeBindsInSameModule(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod holder;
mod other;
`,
		"src/holder.rs": `
struct Plan;
pub struct Holder {
    pub plan: Plan,
}
`,
		"src/other.rs": `
pub struct Plan;
`,
	})
	require.Equal(t, "src/holder.rs::Plan",
		rustTypePathTarget(t, g, "src/holder.rs::Holder.plan", graph.EdgeTypedAs))
}

// A child module reaches a parent module's private type through
// super::, both qualified and through a use import.
func TestRustChildModulePrivateTypeViaSuper(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod parent;
mod other;
`,
		"src/parent.rs": `
struct Plan;
pub mod child;
`,
		"src/parent/child.rs": `
use super::Plan;
pub struct Qualified {
    pub plan: super::Plan,
}
pub struct Imported {
    pub plan: Plan,
}
`,
		"src/other.rs": `
pub struct Plan;
`,
	})
	require.Equal(t, "src/parent.rs::Plan",
		rustTypePathTarget(t, g, "src/parent/child.rs::Qualified.plan", graph.EdgeTypedAs))
	require.Equal(t, "src/parent.rs::Plan",
		rustTypePathTarget(t, g, "src/parent/child.rs::Imported.plan", graph.EdgeTypedAs))
}

// Two conflicting imports of one bare name are ambiguous evidence:
// the edge stays unresolved instead of landing on either namesake.
func TestRustAmbiguousBareImportStaysUnresolved(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod left;
mod right;
use crate::left::Plan;
use crate::right::Plan;
pub struct Holder {
    pub plan: Plan,
}
`,
		"src/left.rs": `
pub struct Plan;
`,
		"src/right.rs": `
pub struct Plan;
`,
	})
	require.Equal(t, "unresolved::Plan",
		rustTypePathTarget(t, g, "src/lib.rs::Holder.plan", graph.EdgeTypedAs))
}

// A bare name inside an inline module binds to that module's own
// type, never to a same-named type in a sibling module.
func TestRustInlineModuleTypeBindsInOwnScope(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
pub mod inner {
    pub struct Plan;
    pub struct Holder {
        pub plan: Plan,
    }
}
pub mod sibling {
    pub struct Plan;
}
`,
	})
	got := rustTypePathTarget(t, g, "src/lib.rs::Holder.plan", graph.EdgeTypedAs)
	node := g.GetNode(got)
	require.NotNil(t, node, "bound target %q must be a graph node", got)
	require.Equal(t, "inner", node.Meta["scope_mod"], "field type must bind to the inline module's own Plan")
}

// A relative qualifier in a child module is module-relative only:
// `other::Plan` written inside parent::child does not name
// crate::other::Plan, so it stays unresolved instead of defaulting
// to the crate root.
func TestRustRelativeQualifierInChildDoesNotDefaultToCrate(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod parent;
mod other;
`,
		"src/parent.rs": `
pub mod child;
`,
		"src/parent/child.rs": `
pub struct Holder {
    pub plan: other::Plan,
}
`,
		"src/other.rs": `
pub struct Plan;
`,
	})
	require.Equal(t, "unresolved::Plan",
		rustTypePathTarget(t, g, "src/parent/child.rs::Holder.plan", graph.EdgeTypedAs))
}

// Two same-named types from different modules written on one line
// — `(crate::left::Row, crate::right::Row)` — both survive the graph
// edge key and bind to their own declarations at the resolved
// graph level.
func TestRustSameLineTupleNamesakesBindByModule(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod left;
mod right;
pub fn pair() -> (crate::left::Row, crate::right::Row) {
    todo!()
}
`,
		"src/left.rs": `
pub struct Row;
`,
		"src/right.rs": `
pub struct Row;
`,
	})
	var got []string
	for _, e := range g.GetOutEdges("src/lib.rs::pair") {
		if e.Kind == graph.EdgeReturns {
			got = append(got, e.To)
		}
	}
	require.ElementsMatch(t, []string{"src/left.rs::Row", "src/right.rs::Row"}, got)
}

// A generic argument written with a qualifier binds to that module's
// type, distinct from the same-named type the parameter's own
// wrapper-unwrapped edge would find by basename alone.
func TestRustQualifiedGenericArgBindsByModule(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod left;
mod right;
pub fn run(rows: Vec<crate::right::Row>) {}
`,
		"src/left.rs": `
pub struct Row;
`,
		"src/right.rs": `
pub struct Row;
`,
	})
	found := false
	for _, e := range g.GetOutEdges("src/lib.rs::run") {
		if e.Kind == graph.EdgeReferences && e.To == "src/right.rs::Row" {
			found = true
		}
	}
	require.True(t, found, "generic-arg reference must bind to right::Row; out=%v", g.GetOutEdges("src/lib.rs::run"))
}

// A verified parameter type binding keeps the extractor's
// AST-inferred origin: impact traversal accepts verified local
// annotations only under that origin, so re-stamping provenance here
// would silently drop the parameter's callers.
func TestRustVerifiedParamKeepsASTInferredOrigin(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod model;
pub fn save(u: crate::model::User) {}
`,
		"src/model.rs": `
pub struct User;
`,
	})
	var found *graph.Edge
	for _, e := range g.GetOutEdges("src/lib.rs::save#param:u@0") {
		if e.Kind == graph.EdgeTypedAs {
			found = e
		}
	}
	require.NotNil(t, found, "param typed_as edge missing")
	require.Equal(t, "src/model.rs::User", found.To)
	require.Equal(t, graph.OriginASTInferred, found.Origin)
}

// A #[path] mount names the real file: the conventionally-placed
// decoy declaring the same module path must not bind.
func TestRustPathMountBindsRealFileNotDecoy(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
#[path = "real.rs"]
mod model;
pub struct S {
    pub x: crate::model::Row,
}
`,
		"src/real.rs": `
pub struct Row;
`,
		"src/model.rs": `
pub struct Row;
`,
	})
	require.Equal(t, "src/real.rs::Row",
		rustTypePathTarget(t, g, "src/lib.rs::S.x", graph.EdgeTypedAs))
}

// Two competing conventional mounts for one module name fail closed
// instead of picking whichever file sorts first.
func TestRustCompetingMountsFailClosed(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod model;
pub struct S {
    pub x: crate::model::Row,
}
`,
		"src/model.rs": `
pub struct Row;
`,
		"src/model/mod.rs": `
pub struct Row;
`,
	})
	require.Equal(t, "unresolved::Row",
		rustTypePathTarget(t, g, "src/lib.rs::S.x", graph.EdgeTypedAs))
}

// Two #[path] declarations for one module name (the cfg-gated shape)
// compete: child() fails closed on the duplicates, so the walk
// settles as a miss instead of awarding either file.
func TestRustCompetingPathMountsFailClosed(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
#[path = "a.rs"]
mod model;
#[path = "b.rs"]
mod model;
pub struct S {
    pub x: crate::model::Row,
}
`,
		"src/a.rs": `
pub struct Row;
`,
		"src/b.rs": `
pub struct Row;
`,
	})
	require.Equal(t, "unresolved::Row",
		rustTypePathTarget(t, g, "src/lib.rs::S.x", graph.EdgeTypedAs))
}

// With a known crate root, a module that no declaration mounts is
// not proof — an unused file at the conventional path is ignored.
func TestRustUnmountedConventionalFileIsNotProof(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
pub struct S {
    pub x: crate::model::Row,
}
`,
		"src/model.rs": `
pub struct Row;
`,
	})
	require.Equal(t, "unresolved::Row",
		rustTypePathTarget(t, g, "src/lib.rs::S.x", graph.EdgeTypedAs))
}

// A generic argument written inside an inline module resolves in
// that module, even though the edge is owned by the file node.
func TestRustInlineGenericArgUsesInlineScope(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
pub struct Row;
pub mod m {
    pub struct Row;
    pub struct S {
        pub x: Vec<self::Row>,
    }
}
`,
	})
	var nestedID, rootID string
	for _, n := range g.FindNodesByNameInRepo("Row", "") {
		if n.Meta["scope_mod"] == "m" {
			nestedID = n.ID
		} else {
			rootID = n.ID
		}
	}
	require.NotEmpty(t, nestedID)
	require.NotEmpty(t, rootID)
	found := false
	for _, e := range g.GetOutEdges("src/lib.rs") {
		if e.Kind == graph.EdgeReferences && e.To == nestedID {
			found = true
		}
	}
	require.True(t, found, "generic reference must bind nested m::Row, not root Row")
}

// A derive reference inside an inline module binds that module's
// trait, not the same-named trait at the root.
func TestRustInlineDeriveRefUsesInlineScope(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
pub trait Mark {}
pub mod m {
    pub trait Mark {}
    #[derive(Mark)]
    pub struct S;
}
`,
	})
	var nestedID, rootID string
	for _, n := range g.FindNodesByNameInRepo("Mark", "") {
		if n.Meta["scope_mod"] == "m" {
			nestedID = n.ID
		} else {
			rootID = n.ID
		}
	}
	require.NotEmpty(t, nestedID)
	require.NotEmpty(t, rootID)
	bound := false
	for _, e := range g.GetOutEdges("src/lib.rs") {
		if e.Meta["via"] == "derive" && e.To == nestedID {
			bound = true
		}
		if e.Meta["via"] == "derive" && e.To == rootID {
			t.Fatalf("derive reference bound to root Mark instead of inline m::Mark")
		}
	}
	require.True(t, bound, "derive reference must bind nested m::Mark")
}

// A qualified generic argument is never a type parameter, even when
// a bare type parameter of the same name is declared on the fn.
func TestRustQualifiedGenericArgNotVetoedByParamName(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod data;
pub struct Row;
pub fn f<Row>(x: Result<(), crate::data::Row>) {}
`,
		"src/data.rs": `
pub struct Row;
`,
	})
	found := false
	for _, e := range g.GetOutEdges("src/lib.rs::f") {
		if e.Kind == graph.EdgeReferences && e.To == "src/data.rs::Row" {
			found = true
		}
	}
	require.True(t, found, "qualified generic arg must bind data::Row despite <Row> param")
}

// An absolute extern import alias never binds a local namesake:
// `use ::serde::Serialize as Wire` + #[derive(Wire)] is external.
func TestRustAbsoluteExternDeriveNotLocal(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
pub mod serde {
    pub trait Serialize {}
    pub trait Wire {}
}
use ::serde::Serialize as Wire;
#[derive(Wire)]
pub struct S;
`,
	})
	// Local namesakes for both the aliased name (Wire) and the extern
	// trait's own name (Serialize): a correct absolute-path handling
	// binds neither. Only References/Implements edges are judged —
	// the file legitimately Defines the local traits.
	localIDs := map[string]bool{}
	for _, name := range []string{"Serialize", "Wire"} {
		found := false
		for _, n := range g.FindNodesByNameInRepo(name, "") {
			if n.FilePath == "src/lib.rs" {
				localIDs[n.ID] = true
				found = true
			}
		}
		require.True(t, found, "fixture needs a local %s trait", name)
	}
	deriveEdges, useEdges := 0, 0
	for _, from := range []string{"src/lib.rs", "src/lib.rs::S"} {
		for _, e := range g.GetOutEdges(from) {
			if e.Kind != graph.EdgeReferences && e.Kind != graph.EdgeImplements {
				continue
			}
			if e.Meta["via"] == "derive" {
				deriveEdges++
			}
			if e.Meta["ref_context"] == "use" {
				useEdges++
			}
			require.False(t, localIDs[e.To],
				"absolute extern path must not bind a local namesake (edge %s %s -> %s)", from, e.Kind, e.To)
		}
	}
	require.NotZero(t, deriveEdges, "fixture must produce real derive edges")
	require.NotZero(t, useEdges, "fixture must produce a real use-reference edge")
}

// A child module's crate:: paths anchor at the root that actually
// mounts it: cli is declared only in main.rs, so src/cli.rs binds
// main's Row even though lib.rs declares a same-named one.
func TestRustChildModuleBindsOwningBinaryRoot(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
pub struct Row;
`,
		"src/main.rs": `
pub struct Row;
mod cli;
`,
		"src/cli.rs": `
pub fn f(x: crate::Row) {}
`,
	})
	require.Equal(t, "src/main.rs::Row",
		rustTypePathTarget(t, g, "src/cli.rs::f#param:x@0", graph.EdgeTypedAs))
}

// Associated and block-local declarations sharing a module type's
// name are not candidates: the real module type binds instead of
// the edge going ambiguous against them.
func TestRustNonModuleTypesExcludedFromCandidates(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
pub struct Row;
pub trait T {
    type Row;
}
pub fn g() {
    struct Row;
    let _ = ();
}
pub fn f(x: crate::Row) {}
`,
	})
	require.Equal(t, "src/lib.rs::Row",
		rustTypePathTarget(t, g, "src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
}

// Many distinct types under one mount all resolve through the same
// shared per-file evidence (built once, not per written path).
func TestRustManyDistinctTypesUnderOneMount(t *testing.T) {
	var model, params strings.Builder
	for i := range 12 {
		fmt.Fprintf(&model, "pub struct Type%d;\n", i)
		fmt.Fprintf(&params, "p%d: crate::model::Type%d, ", i, i)
	}
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs":   "mod model;\npub fn f(" + params.String() + ") {}\n",
		"src/model.rs": model.String(),
	})
	for i := range 12 {
		require.Equal(t, fmt.Sprintf("src/model.rs::Type%d", i),
			rustTypePathTarget(t, g, fmt.Sprintf("src/lib.rs::f#param:p%d@%d", i, i), graph.EdgeTypedAs))
	}
}

// crate:: paths in a binary root resolve against the binary, not
// the library of the same package.
func TestRustBinaryCrateRootBindsBinaryType(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/main.rs": `
pub struct Row;
pub fn f(x: crate::Row) {}
`,
		"src/lib.rs": `
pub struct Row;
`,
	})
	require.Equal(t, "src/main.rs::Row",
		rustTypePathTarget(t, g, "src/main.rs::f#param:x@0", graph.EdgeTypedAs))
}

// An explicit crate-root re-export is followed: crate::Row names
// the model module's declaration.
func TestRustCrateReexportedTypeResolves(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod model;
pub use model::Row;
pub fn f(x: crate::Row) {}
`,
		"src/model.rs": `
pub struct Row;
`,
	})
	require.Equal(t, "src/model.rs::Row",
		rustTypePathTarget(t, g, "src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
}

// Competing crate-root re-exports of one name fail closed.
func TestRustAmbiguousCrateReexportStaysUnresolved(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod model;
mod other;
pub use model::Row;
pub use other::Row;
pub fn f(x: crate::Row) {}
`,
		"src/model.rs": `
pub struct Row;
`,
		"src/other.rs": `
pub struct Row;
`,
	})
	require.Equal(t, "unresolved::Row",
		rustTypePathTarget(t, g, "src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
}

// A self-referential re-export cycle terminates unresolved.
func TestRustCyclicCrateReexportStaysUnresolved(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
pub use crate::Row;
pub fn f(x: crate::Row) {}
`,
	})
	require.Equal(t, "unresolved::Row",
		rustTypePathTarget(t, g, "src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
}
