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

// An attribute use is not a declaration in its file's module.
func TestRustQualifiedTypeIgnoresSyntheticAttribute(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `#[derive(Debug)]
pub struct S;
pub struct Holder { pub value: crate::Debug }
`,
	})
	require.Equal(t, "unresolved::Debug", rustTypePathTarget(t, g, "src/lib.rs::Holder.value", graph.EdgeTypedAs))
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

// rustTypePathGraphManifests is rustTypePathGraph plus indexed Cargo
// manifests, for workspace-dependency resolution through the shared
// provider lookup.
func rustTypePathGraphManifests(t *testing.T, files, manifests map[string]string) *graph.Graph {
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
	for path, src := range manifests {
		addRustGlobManifest(t, g, path, src)
	}
	New(g).ResolveAll()
	return g
}

// A workspace dependency's types bind through the Cargo provider:
// both the bare imported name and the qualified path, never a
// same-named local type.
func TestRustWorkspaceDependencyTypeBinds(t *testing.T) {
	g := rustTypePathGraphManifests(t, map[string]string{
		"crates/app/src/lib.rs": `
use shared::Row;
pub struct Local;
pub fn f(x: Row, y: shared::Row) {}
`,
		"crates/shared/src/lib.rs": `
pub struct Row;
`,
	}, map[string]string{
		"crates/app/Cargo.toml":    "[package]\nname = \"app\"\n[dependencies]\nshared = { path = \"../shared\" }\n",
		"crates/shared/Cargo.toml": "[package]\nname = \"shared\"\n",
	})
	require.Equal(t, "crates/shared/src/lib.rs::Row",
		rustTypePathTarget(t, g, "crates/app/src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
	require.Equal(t, "crates/shared/src/lib.rs::Row",
		rustTypePathTarget(t, g, "crates/app/src/lib.rs::f#param:y@1", graph.EdgeTypedAs))
}

// A renamed workspace dependency resolves by its written extern name.
func TestRustRenamedWorkspaceDependencyTypeBinds(t *testing.T) {
	g := rustTypePathGraphManifests(t, map[string]string{
		"crates/app/src/lib.rs": `
pub fn f(x: renamed::Row) {}
`,
		"crates/shared/src/lib.rs": `
pub struct Row;
`,
	}, map[string]string{
		"crates/app/Cargo.toml":    "[package]\nname = \"app\"\n[dependencies]\nrenamed = { package = \"shared\", path = \"../shared\" }\n",
		"crates/shared/Cargo.toml": "[package]\nname = \"shared\"\n",
	})
	require.Equal(t, "crates/shared/src/lib.rs::Row",
		rustTypePathTarget(t, g, "crates/app/src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
}

// An unknown extern crate stays open: the local same-named type is
// not proof the written head meant it.
func TestRustUnknownExternTypeStaysOpen(t *testing.T) {
	g := rustTypePathGraphManifests(t, map[string]string{
		"crates/app/src/lib.rs": `
pub struct Row;
pub fn f(x: ghost::Row) {}
`,
	}, map[string]string{
		"crates/app/Cargo.toml": "[package]\nname = \"app\"\n",
	})
	require.Equal(t, "unresolved::Row",
		rustTypePathTarget(t, g, "crates/app/src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
}

// Inside a #[path]-mounted file, crate:: and super:: climb by the
// mount that actually declares the file, not by its filename.
func TestRustPathMountedFileClimbsByMount(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
#[path = "unix.rs"]
mod imp;
pub struct Foo;
`,
		"src/unix.rs": `
pub fn f(x: crate::Foo) {}
pub fn g(y: super::Foo) {}
`,
	})
	require.Equal(t, "src/lib.rs::Foo",
		rustTypePathTarget(t, g, "src/unix.rs::f#param:x@0", graph.EdgeTypedAs))
	require.Equal(t, "src/lib.rs::Foo",
		rustTypePathTarget(t, g, "src/unix.rs::g#param:y@0", graph.EdgeTypedAs))
}

// A glob re-export at the crate root supplies crate::Row: the
// name is declared in model, re-exported by `pub use model::*`.
func TestRustGlobReexportSuppliesCratePath(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod model;
pub use model::*;
pub fn f(x: crate::Row) {}
`,
		"src/model.rs": `
pub struct Row;
`,
	})
	require.Equal(t, "src/model.rs::Row",
		rustTypePathTarget(t, g, "src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
}

// A bare name behind a glob re-export at the root binds the
// re-exported declaration.
func TestRustBareNameThroughGlobReexport(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod model;
pub use model::*;
pub fn f(x: Row) {}
`,
		"src/model.rs": `
pub struct Row;
`,
	})
	require.Equal(t, "src/model.rs::Row",
		rustTypePathTarget(t, g, "src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
}

// `use crate::Row;` in another file reaches the root glob re-export.
func TestRustUseOfGlobReexportedName(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod model;
pub use model::*;
mod other;
`,
		"src/model.rs": `
pub struct Row;
`,
		"src/other.rs": `
use crate::Row;
pub fn f(x: Row) {}
`,
	})
	require.Equal(t, "src/model.rs::Row",
		rustTypePathTarget(t, g, "src/other.rs::f#param:x@0", graph.EdgeTypedAs))
}

// With two public globs, the one prefix that actually declares the
// name supplies it — a blanket star verdict must not drop it.
func TestRustUniqueGlobAmongTwoPublicGlobs(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod a;
mod b;
pub use a::*;
pub use b::*;
pub fn f(x: crate::Row) {}
`,
		"src/a.rs": `
pub struct Other;
`,
		"src/b.rs": `
pub struct Row;
`,
	})
	require.Equal(t, "src/b.rs::Row",
		rustTypePathTarget(t, g, "src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
}

// A private glob in a sibling module does not publish its names at
// the sibling's path; the public form does.
func TestRustPrivateGlobNotReexported(t *testing.T) {
	for _, tc := range []struct {
		name, glob, want string
	}{
		{"private", "use crate::model::*;", "unresolved::Row"},
		{"public", "pub use crate::model::*;", "src/model.rs::Row"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := rustTypePathGraph(t, map[string]string{
				"src/lib.rs": `
mod m;
mod model;
pub fn f(x: crate::m::Row) {}
`,
				"src/model.rs": `
pub struct Row;
`,
				"src/m.rs": tc.glob + "\n",
			})
			require.Equal(t, tc.want,
				rustTypePathTarget(t, g, "src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
		})
	}
}

// Cyclic globs terminate through the shared visited guard, and a
// type reachable past the cycle still binds.
func TestRustCyclicGlobsWithExitBind(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod a;
mod b;
mod exit;
pub use a::*;
pub fn f(x: crate::Row) {}
`,
		"src/a.rs": `
pub use crate::b::*;
`,
		"src/b.rs": `
pub use crate::a::*;
pub use crate::exit::*;
`,
		"src/exit.rs": `pub struct Row;`,
	})
	require.Equal(t, "src/exit.rs::Row",
		rustTypePathTarget(t, g, "src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
}

// rustRingFiles builds n modules in a glob ring: each re-exports the
// next, the last re-exports the first. declareRow puts the only Row
// in the last module.
func rustRingFiles(n int, declareRow bool) map[string]string {
	files := map[string]string{}
	var lib strings.Builder
	for i := range n {
		fmt.Fprintf(&lib, "mod m%d;\n", i)
	}
	lib.WriteString("pub use m0::*;\npub fn f(x: crate::Row) {}\n")
	files["src/lib.rs"] = lib.String()
	for i := range n {
		next := (i + 1) % n
		src := fmt.Sprintf("pub use crate::m%d::*;\n", next)
		if declareRow && i == n-1 {
			src += "pub struct Row;\n"
		}
		files[fmt.Sprintf("src/m%d.rs", i)] = src
	}
	return files
}

// A 64-module glob ring with no Row anywhere terminates at the
// visit cap and leaves the edge open.
func TestRustGlobRingNoRowStaysOpen(t *testing.T) {
	g := rustTypePathGraph(t, rustRingFiles(64, false))
	require.Equal(t, "unresolved::Row",
		rustTypePathTarget(t, g, "src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
}

// Past the visit cap the search is incomplete and must not settle:
// the generic fallback still binds the unique Row beyond the cap.
func TestRustGlobCapLeavesFallbackLink(t *testing.T) {
	g := rustTypePathGraph(t, rustRingFiles(40, true))
	require.Equal(t, "src/m39.rs::Row",
		rustTypePathTarget(t, g, "src/lib.rs::f#param:x@0", graph.EdgeTypedAs))
}

// Two glob prefixes supplying different Rows fail closed.
func TestRustAmbiguousGlobReexportStaysUnresolved(t *testing.T) {
	g := rustTypePathGraph(t, map[string]string{
		"src/lib.rs": `
mod model;
mod other;
pub use model::*;
pub use other::*;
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
