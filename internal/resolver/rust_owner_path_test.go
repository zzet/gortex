package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// rustResolveExternalThenScope mirrors the real pipeline order: the
// generic resolver runs first and rewrites extern crate targets to
// their `external::<crate>` form, then the scope pass records alias
// evidence from those rewritten edges.
func rustResolveExternalThenScope(t *testing.T, g graph.Store) {
	t.Helper()
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	var batch []graph.EdgeReindex
	for e := range g.EdgesByKind(graph.EdgeImports) {
		if e.Meta["extern_crate"] != true {
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(e.To, "unresolved::import::"), "external::")
		if name == "" || strings.ContainsAny(name, "/:") {
			continue
		}
		old := e.To
		e.To = "external::" + name
		batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: old})
	}
	if len(batch) > 0 {
		g.ReindexEdges(batch)
	}
	ResolveRustScopeCalls(g)
}

// A type whose impl blocks sit in two files of one crate keeps its
// `self.run()` / `Self::run()` bindings when `run` lives in the other
// file's block, including for a generic impl.
func TestRustOwnerSplitImplAcrossFiles(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": "mod a;\nmod b;\n",
		"demo/src/a.rs": `
pub struct Foo;
impl Foo {
    pub fn run(&self) {}
    pub fn again(&self) { self.run(); }
}
pub struct Gen<T>(pub T);
impl<T> Gen<T> {
    pub fn run_gen(&self) {}
}
`,
		"demo/src/b.rs": `
use crate::a::{Foo, Gen};
impl Foo {
    pub fn go(&self) { self.run(); }
    pub fn go_self(&self) { Self::run(); }
}
impl<T> Gen<T> {
    pub fn go_gen(&self) { self.run_gen(); }
}
`,
	})
	ResolveRustScopeCalls(g)

	run := requireRustNode(t, g, "run", "demo/src/a.rs", graph.KindMethod)
	again := requireRustNode(t, g, "again", "demo/src/a.rs", graph.KindMethod)
	goFoo := requireRustNode(t, g, "go", "demo/src/b.rs", graph.KindMethod)
	goSelf := requireRustNode(t, g, "go_self", "demo/src/b.rs", graph.KindMethod)
	runGen := requireRustNode(t, g, "run_gen", "demo/src/a.rs", graph.KindMethod)
	goGen := requireRustNode(t, g, "go_gen", "demo/src/b.rs", graph.KindMethod)

	requireEdge(t, g, again.ID, run.ID, graph.EdgeCalls, "same-file self.run() must bind")
	requireEdge(t, g, goFoo.ID, run.ID, graph.EdgeCalls, "self.run() must follow a split impl into the sibling file")
	requireEdge(t, g, goSelf.ID, run.ID, graph.EdgeCalls, "Self::run() must follow a split impl into the sibling file")
	requireEdge(t, g, goGen.ID, runGen.ID, graph.EdgeCalls, "generic split impl self.run_gen() must bind across files")
}

func rustFacadeFixture(visibility string) map[string]string {
	return map[string]string{
		"crates/model/src/lib.rs": "mod stats;\nmod builder;\nmod searcher;\n" + visibility + " use crate::{\n    stats::Stats,\n    builder::Builder,\n    searcher::Encoding,\n};\n",
		"crates/model/src/stats.rs": `
pub struct Stats;
impl Stats {
    pub fn matched_lines(&self) -> u64 { 0 }
}
`,
		"crates/model/src/builder.rs": `
pub struct Builder;
impl Builder {
    pub fn new() -> Self { Builder }
    pub fn trim_ascii(&mut self, yes: bool) -> &mut Self { self }
}
`,
		"crates/model/src/searcher/mod.rs": `
pub struct Encoding;
impl Encoding {
    pub fn new(label: &str) -> Self { Encoding }
}
`,
		"crates/facade/src/lib.rs": "pub extern crate model_api as model;\npub extern crate model_api as searcher;\n",
		"crates/app/main.rs": `
pub fn show(stats: &facade::model::Stats) -> u64 { stats.matched_lines() }
pub fn make() { let _b = facade::model::Builder::new(); }
pub fn make_encoding() { let _e = facade::searcher::Encoding::new("utf-16"); }
`,
	}
}

func rustFacadeManifests(t *testing.T, g graph.Store) {
	t.Helper()
	addRustDispatchManifest(t, g, "crates/model/Cargo.toml", "model-api")
	addRustDispatchManifest(t, g, "crates/facade/Cargo.toml", "facade")
}

// `grep::printer::Stats`-style paths: the facade crate re-exports the
// model crate under an alias, and the model crate re-exports the type
// from a submodule at its root. Typed receivers and UFCS constructors
// spelled through the facade must reach the real definition; a
// pub(crate) or private re-export must not leak across the crate.
func TestRustOwnerFacadeReexportChain(t *testing.T) {
	for _, tc := range []struct {
		visibility string
		want       bool
	}{
		{"pub", true}, {"pub(crate)", false}, {"", false},
	} {
		t.Run(tc.visibility, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, rustFacadeFixture(tc.visibility))
			rustFacadeManifests(t, g)
			rustResolveExternalThenScope(t, g)

			show := requireRustNode(t, g, "show", "crates/app/main.rs", graph.KindFunction)
			makeFn := requireRustNode(t, g, "make", "crates/app/main.rs", graph.KindFunction)
			encodingFn := requireRustNode(t, g, "make_encoding", "crates/app/main.rs", graph.KindFunction)
			matched := requireRustNode(t, g, "matched_lines", "crates/model/src/stats.rs", graph.KindMethod)
			newMethod := requireRustNode(t, g, "new", "crates/model/src/builder.rs", graph.KindMethod)

			encodingNew := requireRustNode(t, g, "new", "crates/model/src/searcher/mod.rs", graph.KindMethod)
			if tc.want {
				requireEdge(t, g, show.ID, matched.ID, graph.EdgeCalls, "facade::model::Stats receiver must reach Stats::matched_lines")
				requireEdge(t, g, makeFn.ID, newMethod.ID, graph.EdgeCalls, "facade::model::Builder::new must reach Builder::new")
				requireEdge(t, g, encodingFn.ID, encodingNew.ID, graph.EdgeCalls, "facade::searcher::Encoding::new must reach Encoding::new")
			} else {
				requireNoEdgeTo(t, g, show.ID, matched.ID, "non-public re-export must not resolve across crates")
				requireNoEdgeTo(t, g, makeFn.ID, newMethod.ID, "non-public re-export must not resolve across crates")
				requireNoEdgeTo(t, g, encodingFn.ID, encodingNew.ID, "non-public re-export must not resolve across crates")
			}
		})
	}
}

// The chained form from the sample: a builder constructed through the
// facade, then a setter chained off the constructor result.
func TestRustOwnerUnitStructDefaultMethod(t *testing.T) {
	const file = "app/tests/common/mod.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		"app/src/lib.rs": `pub trait Decide { fn decide(&self) -> bool { true } }
pub struct Book;
pub struct Plain;
pub struct Record { value: u8 }
impl Decide for Book {}
impl Decide for Record {}`,
		file: `use app::{Book, Decide, Plain, Record};
fn positive() { let b = Book; b.decide(); }
fn unrelated() { let b = Plain; b.decide(); }
fn not_a_unit() { let b = Record; b.decide(); }
fn shadow(Book: Plain) { let b = Book; b.decide(); }`,
	})
	addRustDispatchManifest(t, g, "app/Cargo.toml", "app")
	rustResolveExternalThenScope(t, g)
	requireEdge(t, g, file+"::positive", "app/src/lib.rs::Decide.decide", graph.EdgeCalls, "an implemented default on a unit struct")
	for _, fn := range []string{"unrelated", "not_a_unit"} {
		requireEdge(t, g, file+"::"+fn, "unresolved::*.decide", graph.EdgeCalls, "a same-named method alone does not establish a trait implementation")
	}
	requireRustOnlyNamed(t, g, file+"::shadow", "app/src/lib.rs::Decide.decide")
}

func TestRustOwnerWorkspaceMemberFacade(t *testing.T) {
	g, _, _ := extractRustFixture(t, rustFacadeFixture("pub"))
	for file, name := range map[string]string{"crates/model/Cargo.toml": "model_api", "crates/facade/Cargo.toml": "facade"} {
		g.AddNode(&graph.Node{ID: file, Name: "Cargo.toml", Kind: graph.KindFile, Language: "toml", FilePath: file,
			Meta: map[string]any{"cargo_member_library": name}})
	}
	rustResolveExternalThenScope(t, g)
	requireEdge(t, g, "crates/app/main.rs::show", "crates/model/src/stats.rs::Stats.matched_lines", graph.EdgeCalls, "workspace membership retains the re-exported receiver")
}

func TestRustOwnerFacadeBuilderChain(t *testing.T) {
	files := rustFacadeFixture("pub")
	files["crates/app/main.rs"] = `
pub fn trim() { facade::model::Builder::new().trim_ascii(true); }
`
	g, _, _ := extractRustFixture(t, files)
	rustFacadeManifests(t, g)
	rustResolveExternalThenScope(t, g)

	trim := requireRustNode(t, g, "trim", "crates/app/main.rs", graph.KindFunction)
	trimASCII := requireRustNode(t, g, "trim_ascii", "crates/model/src/builder.rs", graph.KindMethod)
	requireEdge(t, g, trim.ID, trimASCII.ID, graph.EdgeCalls, "facade-constructed builder must chain to trim_ascii")
}

// Two crates define a same-named type with a same-named method; the
// facade alias segment decides which one a call binds to.
func TestRustOwnerFacadeSameNameDecoys(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"crates/alpha/src/lib.rs": "mod stats;\npub use stats::Stats;\n",
		"crates/alpha/src/stats.rs": `
pub struct Stats;
impl Stats { pub fn matched_lines(&self) -> u64 { 1 } }
`,
		"crates/beta/src/lib.rs": "mod stats;\npub use stats::Stats;\n",
		"crates/beta/src/stats.rs": `
pub struct Stats;
impl Stats { pub fn matched_lines(&self) -> u64 { 2 } }
`,
		"crates/facade/src/lib.rs": "pub extern crate alpha_api as alpha;\npub extern crate beta_api as beta;\n",
		"crates/app/src/lib.rs": `
pub fn show_a(s: &facade::alpha::Stats) -> u64 { s.matched_lines() }
pub fn show_b(s: &facade::beta::Stats) -> u64 { s.matched_lines() }
`,
	})
	addRustDispatchManifest(t, g, "crates/alpha/Cargo.toml", "alpha-api")
	addRustDispatchManifest(t, g, "crates/beta/Cargo.toml", "beta-api")
	addRustDispatchManifest(t, g, "crates/facade/Cargo.toml", "facade")
	rustResolveExternalThenScope(t, g)

	showA := requireRustNode(t, g, "show_a", "crates/app/src/lib.rs", graph.KindFunction)
	showB := requireRustNode(t, g, "show_b", "crates/app/src/lib.rs", graph.KindFunction)
	alphaMatched := requireRustNode(t, g, "matched_lines", "crates/alpha/src/stats.rs", graph.KindMethod)
	betaMatched := requireRustNode(t, g, "matched_lines", "crates/beta/src/stats.rs", graph.KindMethod)

	requireEdge(t, g, showA.ID, alphaMatched.ID, graph.EdgeCalls, "facade::alpha::Stats must bind the alpha Stats")
	requireNoEdgeTo(t, g, showA.ID, betaMatched.ID, "facade::alpha::Stats must not bind the beta Stats")
	requireEdge(t, g, showB.ID, betaMatched.ID, graph.EdgeCalls, "facade::beta::Stats must bind the beta Stats")
	requireNoEdgeTo(t, g, showB.ID, alphaMatched.ID, "facade::beta::Stats must not bind the alpha Stats")
}

// HiArgs-style import: `use crate::flags::Args` where flags/mod.rs
// re-exports Args from its hiargs submodule with pub(crate). The
// binary crate lives outside src/ (main.rs at the package root), and
// a same-named Args in a sibling module must not steal the binding.
func TestRustOwnerModuleReexportOutsideSrc(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"app/main.rs":      "mod flags;\nmod other;\nuse crate::flags::Args;\nfn run(a: &Args) { a.stats(); a.sort(); }\n",
		"app/flags/mod.rs": "pub(crate) use crate::flags::{hiargs::Args};\nmod hiargs;\n",
		"app/flags/hiargs.rs": `
pub struct Args;
impl Args {
    pub fn stats(&self) {}
    pub fn sort(&self) {}
}
`,
		"app/other.rs": `
pub struct Args;
impl Args {
    pub fn stats(&self) {}
}
`,
	})
	ResolveRustScopeCalls(g)

	run := requireRustNode(t, g, "run", "app/main.rs", graph.KindFunction)
	stats := requireRustNode(t, g, "stats", "app/flags/hiargs.rs", graph.KindMethod)
	sortMethod := requireRustNode(t, g, "sort", "app/flags/hiargs.rs", graph.KindMethod)
	decoy := requireRustNode(t, g, "stats", "app/other.rs", graph.KindMethod)

	requireEdge(t, g, run.ID, stats.ID, graph.EdgeCalls, "Args imported through flags must bind hiargs::Args::stats")
	requireEdge(t, g, run.ID, sortMethod.ID, graph.EdgeCalls, "Args imported through flags must bind hiargs::Args::sort")
	requireNoEdgeTo(t, g, run.ID, decoy.ID, "sibling-module same-name Args must not steal the binding")
}

// A qualified path whose head crate has no manifest proof, or whose
// facade segment names no extern alias, stays unresolved even when a
// unique same-named method exists in the repository.
func TestRustOwnerUnprovenRootsStayUnresolved(t *testing.T) {
	files := rustFacadeFixture("pub")
	files["crates/app/src/lib.rs"] = `
pub fn show(stats: &phantom::model::Stats) -> u64 { stats.matched_lines() }
pub fn show2(stats: &facade::phantom::Stats) -> u64 { stats.matched_lines() }
`
	g, _, _ := extractRustFixture(t, files)
	rustFacadeManifests(t, g)
	ResolveRustScopeCalls(g)

	matched := requireRustNode(t, g, "matched_lines", "crates/model/src/stats.rs", graph.KindMethod)
	for _, name := range []string{"show", "show2"} {
		caller := requireRustNode(t, g, name, "crates/app/src/lib.rs", graph.KindFunction)
		requireNoEdgeTo(t, g, caller.ID, matched.ID, name+" must stay unresolved without root proof")
	}
}

// A typed receiver whose type is imported from another crate must
// bind that crate's homonym, never the caller's own same-named type
// in a sibling module; when the foreign type has no such method the
// call stays unresolved instead of falling back to the local decoy.
func TestRustOwnerTypedHomonymDecoy(t *testing.T) {
	for _, tc := range []struct {
		foreignImpl string
		wantForeign bool
	}{
		{"pub fn check(&self) {}", true},
		{"pub fn other(&self) {}", false},
	} {
		files := map[string]string{
			"crates/app/src/lib.rs": "mod model;\nmod reader;\n",
			"crates/app/src/model.rs": `
pub struct Book;
impl Book {
    pub fn check(&self) {}
}
`,
			"crates/app/src/reader.rs": `
use ext_book::Book;
pub fn typed(b: &Book) { b.check(); }
`,
			"crates/ext/src/lib.rs": "pub struct Book;\nimpl Book {\n    " + tc.foreignImpl + "\n}\n",
		}
		g, _, _ := extractRustFixture(t, files)
		addRustDispatchManifest(t, g, "crates/ext/Cargo.toml", "ext-book")
		ResolveRustScopeCalls(g)

		typed := requireRustNode(t, g, "typed", "crates/app/src/reader.rs", graph.KindFunction)
		local := requireRustNode(t, g, "check", "crates/app/src/model.rs", graph.KindMethod)
		requireNoEdgeTo(t, g, typed.ID, local.ID, "foreign Book receiver must not bind the local decoy")
		if tc.wantForeign {
			foreign := requireRustNode(t, g, "check", "crates/ext/src/lib.rs", graph.KindMethod)
			requireEdge(t, g, typed.ID, foreign.ID, graph.EdgeCalls, "typed foreign Book must bind the foreign check")
		}
	}
}

// A sibling file that imports a foreign homonym and adds a trait impl
// for it introduces a same-named method in this crate's files. It
// must not satisfy `self.run()` on the local type, whose inherent
// run in the declaration's module is the real target.
func TestRustOwnerTraitImplHomonymDecoy(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"crates/app/src/lib.rs": "mod model;\nmod other;\n",
		"crates/app/src/model.rs": `
pub struct Book;
impl Book {
    pub fn run(&self) {}
    pub fn go(&self) { self.run(); }
}
`,
		"crates/app/src/other.rs": `
use ext_book::Book;
pub trait Run {
    fn run(&self);
}
impl Run for Book {
    fn run(&self) {}
}
`,
		"crates/ext/src/lib.rs": "pub struct Book;\n",
	})
	addRustDispatchManifest(t, g, "crates/ext/Cargo.toml", "ext-book")
	ResolveRustScopeCalls(g)

	goMethod := requireRustNode(t, g, "go", "crates/app/src/model.rs", graph.KindMethod)
	inherent := requireRustNode(t, g, "run", "crates/app/src/model.rs", graph.KindMethod)
	foreign := requireRustConcreteMethod(t, g, "run", "crates/app/src/other.rs")

	requireEdge(t, g, goMethod.ID, inherent.ID, graph.EdgeCalls, "self.run() must bind the local inherent run")
	requireNoEdgeTo(t, g, goMethod.ID, foreign.ID, "trait impl for a foreign homonym must not satisfy self.run()")
}

// An integration-test crate (`tests/tests.rs` declaring `mod util;
// mod feature;`) mounts its helper modules through the declared
// module tree, with no src/ segment anywhere. A type imported as
// `crate::util::Dir` inside feature.rs must resolve to util.rs.
func TestRustOwnerIntegrationTestModule(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"tests/tests.rs":   "mod util;\nmod feature;\n",
		"tests/util.rs":    "pub struct Dir;\nimpl Dir {\n    pub fn command(&self) -> u8 { 1 }\n}\n",
		"tests/feature.rs": "use crate::util::Dir;\nfn dir_command(d: &Dir) { d.command(); }\n",
	})
	ResolveRustScopeCalls(g)

	caller := requireRustNode(t, g, "dir_command", "tests/feature.rs", graph.KindFunction)
	command := requireRustNode(t, g, "command", "tests/util.rs", graph.KindMethod)
	requireEdge(t, g, caller.ID, command.ID, graph.EdgeCalls, "crate::util::Dir receiver must bind Dir::command in util.rs")
}

// A generic bound on an externally imported trait
// (`M: Matcher` with `use matcher_api::Matcher`) must dispatch to
// the trait declaration in the other crate, not to a concrete impl
// of the same trait in that crate.
func TestRustOwnerGenericBoundExternalTrait(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"crates/matcher/src/lib.rs": `
pub trait Matcher {
    fn non_matching_bytes(&self) -> u8;
}
pub struct Wrap;
impl Matcher for Wrap {
    fn non_matching_bytes(&self) -> u8 { 0 }
}
`,
		"crates/app/src/lib.rs": `
use matcher_api::Matcher;
pub fn probe<M: Matcher>(m: &M) -> u8 { m.non_matching_bytes() }
`,
	})
	addRustDispatchManifest(t, g, "crates/matcher/Cargo.toml", "matcher-api")
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	ResolveRustScopeCalls(g)

	targets := callTargetsFromRust(g, "crates/app/src/lib.rs::probe")
	require.Contains(t, targets, "crates/matcher/src/lib.rs::Matcher.non_matching_bytes")
	require.NotContains(t, targets, "crates/matcher/src/lib.rs::Wrap.non_matching_bytes")
}

func requireNoEdgeTo(t *testing.T, g graph.Store, from, to, message string) {
	t.Helper()
	// Every call edge is checked, not just up to the first open one,
	// so a wrong target listed after an unresolved call still fails.
	for _, edge := range g.GetOutEdges(from) {
		if edge.Kind != graph.EdgeCalls {
			continue
		}
		require.NotEqual(t, to, edge.To, "%s (from=%s)", message, from)
	}
}

// Competing globs exporting the same relative spelling must not
// choose a module by the iteration order of its export table.
func TestRustOwnerCompetingModuleAliases(t *testing.T) {
	moved := `
pub mod moved {
    pub struct Arg;
    impl Arg {
        pub fn new() -> Self { Arg }
    }
}
pub use moved::Arg;
`
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{"unique exporting module", map[string]string{
			"demo/src/lib.rs":    "mod m1;\nmod caller;\n",
			"demo/src/m1.rs":     moved,
			"demo/src/caller.rs": "use crate::m1::Arg;\npub fn probe() { Arg::new(); }\n",
		}, true},
		{"competing exporting modules", map[string]string{
			"demo/src/lib.rs":    "mod m1;\nmod m2;\nmod caller;\n",
			"demo/src/m1.rs":     moved,
			"demo/src/m2.rs":     moved,
			"demo/src/caller.rs": "use crate::m1::*;\nuse crate::m2::*;\npub fn probe() { Arg::new(); }\n",
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, tc.files)
			ResolveRustScopeCalls(g)
			probe := requireRustNode(t, g, "probe", "demo/src/caller.rs", graph.KindFunction)
			newM1 := requireRustNode(t, g, "new", "demo/src/m1.rs", graph.KindMethod)
			if tc.want {
				requireEdge(t, g, probe.ID, newM1.ID, graph.EdgeCalls, "unique exporting module must resolve the collapsed path")
			} else {
				requireEdge(t, g, probe.ID, "unresolved::new", graph.EdgeCalls, "both imports compete")
				requireNoEdgeTo(t, g, probe.ID, newM1.ID, "competing exporting modules must not guess m1")
				newM2 := requireRustNode(t, g, "new", "demo/src/m2.rs", graph.KindMethod)
				requireNoEdgeTo(t, g, probe.ID, newM2.ID, "competing exporting modules must not guess m2")
			}
		})
	}
}

// A library known only through workspace membership still competes with super::*.
func TestRustOwnerMembershipSiblingGlob(t *testing.T) {
	const root = "demo/src/lib.rs"
	g := buildRustGraph(t, map[string]string{
		root: `
struct Book;
impl Book {
    fn new() -> Self { Book }
    fn check(&self) {}
}
mod competing_member {
    use super::*;
    use sibling::*;
    fn member_conflict() { let b = Book::new(); b.check(); }
}
`,
		"storage/src/lib.rs": rustDispatchPublicBook,
	})
	g.AddNode(frameworkTestNode("", "storage/Cargo.toml", "storage/Cargo.toml", graph.KindFile,
		"Cargo.toml", "toml", map[string]any{"cargo_member_library": "sibling"}))
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	ResolveRustScopeCalls(g)
	require.ElementsMatch(t,
		[]string{"unresolved::new", "unresolved::*.check"},
		callTargetsFromRust(g, root+"::member_conflict"))
}

// A glob whose path starts with a name that the module doesn't have
// (`use shim::sync::*` below the module shim) isn't asked for that name
// itself: each step would only make the path longer.
func TestRustOwnerWalkDoesNotAskAGlobForItsOwnFirstName(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"src/lib.rs":         "mod shim;\nmod inner;\nmod other;\n",
		"src/shim.rs":        "pub mod sync;\n",
		"src/shim/sync.rs":   "pub struct Lock;\n",
		"src/other.rs":       "pub struct Arg;\nimpl Arg {\n    pub fn new() -> Self { Arg }\n}\n",
		"src/inner.rs":       "mod below;\nuse shim::sync::*;\nuse more::*;\n",
		"src/inner/below.rs": "use super::*;\npub fn go() {\n    Arg::new();\n}\n",
	})
	idx, _ := buildRustScopeIndex(g, nil)
	caller := g.GetNode("src/inner/below.rs::go")
	require.NotNil(t, caller)
	from := idx.crateModuleOf(caller)
	walk := rustOwnerWalk{idx: idx, repo: caller.RepoPrefix, from: from, seen: make(map[string]bool)}
	require.Nil(t, walk.follow(from.crate, from.module, false, []string{"Arg"}))
	require.Less(t, len(walk.seen), 12)
}
