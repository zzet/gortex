package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// buildRustGraph extracts each file via the real Rust extractor and
// loads the result into a fresh in-memory graph, mirroring the
// indexer's per-file ingest.
func buildRustGraph(t *testing.T, files map[string]string) graph.Store {
	t.Helper()
	g := graph.New()
	e := languages.NewRustExtractor()
	for path, src := range files {
		r, err := e.Extract(path, []byte(src))
		require.NoError(t, err, "rust extract %s", path)
		for _, n := range r.Nodes {
			g.AddNode(n)
		}
		for _, ed := range r.Edges {
			g.AddEdge(ed)
		}
	}
	return g
}

// callTargetsFromRust collects the To-end of every call edge leaving
// fromID, so a test can assert on the post-resolution shape of a
// caller's outbound calls.
func callTargetsFromRust(g graph.Store, fromID string) []string {
	var out []string
	for _, e := range g.GetOutEdges(fromID) {
		if e.Kind == graph.EdgeCalls {
			out = append(out, e.To)
		}
	}
	return out
}

// TestRustScope_ImplMethodOwner: `Foo::new()` lands on impl Foo's new.
func TestRustScope_ImplMethodOwner(t *testing.T) {
	src := `
struct Foo {}

impl Foo {
    fn new() -> Foo { Foo {} }
}

struct Bar {}

impl Bar {
    fn new() -> Bar { Bar {} }
}

fn run() {
    let _f = Foo::new();
}
`
	g := buildRustGraph(t, map[string]string{"lib.rs": src})

	landed := ResolveRustScopeCalls(g)
	require.GreaterOrEqual(t, landed, 1, "expected at least Foo::new to land")

	wantNew := "lib.rs::Foo.new"
	require.NotNil(t, g.GetNode(wantNew), "Foo.new method node should exist")

	targets := callTargetsFromRust(g, "lib.rs::run")
	require.Contains(t, targets, wantNew, "Foo::new() should resolve to impl Foo's new, got %v", targets)
	// The other type's new must NOT be picked.
	require.NotContains(t, targets, "lib.rs::Bar.new")
}

// TestRustScope_SelfReceiver: `self.bar()` inside impl Foo lands on
// Foo.bar; `Self::new()` lands on Foo.new.
func TestRustScope_SelfReceiver(t *testing.T) {
	src := `
struct Foo {}

impl Foo {
    fn new() -> Foo { Foo {} }
    fn bar(&self) {}
    fn run(&self) {
        self.bar();
        let _x = Self::new();
    }
}

struct Other {}

impl Other {
    fn bar(&self) {}
    fn new() -> Other { Other {} }
}
`
	g := buildRustGraph(t, map[string]string{"lib.rs": src})

	ResolveRustScopeCalls(g)

	targets := callTargetsFromRust(g, "lib.rs::Foo.run")
	require.Contains(t, targets, "lib.rs::Foo.bar", "self.bar() should resolve to Foo.bar, got %v", targets)
	require.Contains(t, targets, "lib.rs::Foo.new", "Self::new() should resolve to Foo.new, got %v", targets)
	require.NotContains(t, targets, "lib.rs::Other.bar")
	require.NotContains(t, targets, "lib.rs::Other.new")
}

func TestRustScope_ModulePath(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"lib.rs": `
mod util;
fn helper() {}
fn run() {
    crate::util::helper();
    super::helper();
    self::helper();
}`,
		"util.rs": `pub fn helper() {}`,
	})
	ResolveRustScopeCalls(g)
	require.ElementsMatch(t, []string{"util.rs::helper", "unresolved::helper", "lib.rs::helper"}, callTargetsFromRust(g, "lib.rs::run"))
	for _, e := range g.GetOutEdges("lib.rs::run") {
		if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
			require.Equal(t, graph.OriginASTInferred, e.Origin)
		}
	}
}

func TestRustQualifiedFreeFunctionPaths(t *testing.T) {
	const history = "shop/src/history.rs"
	files := map[string]string{
		"shop/src/lib.rs":   `mod cases; mod history; pub(crate) mod pricing; mod other; mod start; pub use crate::start::{start, stop};`,
		"shop/src/start.rs": "pub fn start() {}\npub fn stop() {}",
		history: `
use crate::{cases, pricing as rates};
fn apply() {}
fn replay() {
    cases::purchase::apply();
    cases::purchase::schedule();
}
fn compare() { rates::compare(); crate::other::compare(); }
fn facade() { cases::settle(); }
fn like_its_module() { crate::start(); }
fn beside_it() { crate::stop(); }
fn exported_module() { cases::catalog::compare(); }
fn unknown() { missing::state(); }
fn wrong_module() { rates::state(); }
fn hidden() { cases::purchase::detail(); }
fn private_path() { cases::storage::load(); }
fn hidden_import() { cases::private_alias::compare(); }
fn cycle() { cases::looped(); }`,
		"shop/src/cases.rs": `
pub(crate) mod purchase;
mod reserve;
mod storage;
pub(crate) use self::storage::load as settle;
pub(crate) use crate::pricing as catalog;
use crate::pricing as private_alias;
pub use crate::cases::looped;
fn book() { reserve::fence(); }
fn enclosing() { purchase::detail(); }`,
		"shop/src/cases/purchase.rs": `
pub(crate) fn apply() {}
pub fn schedule() {}
pub(super) fn detail() {}
fn parent() { super::enclosing(); }
fn sibling() { super::reserve::fence(); }`,
		"shop/src/cases/reserve/mod.rs": `pub(in crate::cases) fn fence() {}`,
		"shop/src/cases/storage.rs":     `pub(crate) fn load() {}`,
		"shop/src/pricing.rs":           `pub(crate) fn compare() {}`,
		"shop/src/other.rs":             "pub fn compare() {}\npub fn fence() {}\npub fn state() {}",
		"other/src/cases/purchase.rs":   "pub fn apply() {}\npub fn schedule() {}",
	}
	for _, incremental := range []bool{false, true} {
		g, _, _ := extractRustFixture(t, files)
		if incremental {
			New(g).ResolveFilesAndIncoming([]string{history, "shop/src/cases.rs"})
		} else {
			New(g).ResolveAll()
		}
		ResolveRustScopeCalls(g)
		const cases = "shop/src/cases"
		const purchase = cases + "/purchase.rs"
		const fence = cases + "/reserve/mod.rs::fence"
		require.ElementsMatch(t, []string{purchase + "::apply", purchase + "::schedule"}, callTargetsFromRust(g, history+"::replay"))
		require.ElementsMatch(t, []string{"shop/src/pricing.rs::compare", "shop/src/other.rs::compare"}, callTargetsFromRust(g, history+"::compare"))
		for caller, target := range map[string]string{
			history + "::facade":          cases + "/storage.rs::load",
			history + "::exported_module": "shop/src/pricing.rs::compare",
			history + "::like_its_module": "shop/src/start.rs::start",
			history + "::beside_it":       "shop/src/start.rs::stop",
			cases + ".rs::book":           fence,
			cases + ".rs::enclosing":      purchase + "::detail",
			purchase + "::parent":         cases + ".rs::enclosing",
			purchase + "::sibling":        fence,
		} {
			require.Equal(t, []string{target}, callTargetsFromRust(g, caller), caller)
		}
		for _, name := range []string{"unknown", "wrong_module", "hidden", "private_path", "hidden_import", "cycle"} {
			got := callTargetsFromRust(g, history+"::"+name)
			require.Len(t, got, 1, name)
			require.True(t, graph.IsUnresolvedTarget(got[0]), "%s unexpectedly called %s", name, got[0])
		}
		require.Zero(t, ResolveRustScopeCalls(g))
	}
}

func TestRustQualifiedFreeFunctionPathAttribute(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"src/lib.rs":     `#[path = "backend.rs"] mod util; fn setup() { crate::util::prepare(); }`,
		"src/backend.rs": `pub fn prepare() {}`,
		"src/util.rs":    `pub fn prepare() {}`,
	})
	ResolveRustScopeCalls(g)
	require.Equal(t, []string{"src/backend.rs::prepare"}, callTargetsFromRust(g, "src/lib.rs::setup"))
}

func TestRustQualifiedFreeFunctionModulePrefix(t *testing.T) {
	const lib = "src/lib.rs"
	g := buildRustGraph(t, map[string]string{
		lib: `mod util;
mod api { pub use crate::util::run as execute; }
mod hidden { pub mod util {} }
mod client {
    use super::{*, util::{self as tools}};
    use std::io::*;
    fn original() { util::run(); }
    fn renamed() { tools::run(); }
    fn facade() { api::execute(); }
}
mod ambiguous {
    use {super::*, crate::hidden::*};
    fn conflict() { util::run(); }
}
mod shadow {
    use super::*;
    use std::io as util;
    fn external() { util::run(); }
}
mod own {
    use super::*;
    mod util {}
    fn local() { util::run(); }
}`,
		"src/util.rs":  `pub fn run() {}`,
		"src/other.rs": `pub fn run() {}`,
	})
	ResolveRustScopeCalls(g)
	for _, name := range []string{"original", "renamed", "facade"} {
		require.Equal(t, []string{"src/util.rs::run"}, callTargetsFromRust(g, lib+"::"+name), name)
	}
	for _, name := range []string{"conflict", "external", "local"} {
		require.Equal(t, []string{"unresolved::run"}, callTargetsFromRust(g, lib+"::"+name), name)
	}
}

func TestRustQualifiedFreeFunctionPartialCrate(t *testing.T) {
	const caller = "app/src/call.rs"
	files := map[string]string{
		caller:              "fn direct() { crate::text::parse(); }\nfn wrong() { crate::other::parse(); }",
		"app/src/text.rs":   `pub fn parse() {}`,
		"other/src/text.rs": `pub fn parse() {}`,
	}
	g := buildRustGraph(t, files)
	ResolveRustScopeCalls(g)
	require.Equal(t, []string{"app/src/text.rs::parse"}, callTargetsFromRust(g, caller+"::direct"))
	require.Equal(t, []string{"unresolved::parse"}, callTargetsFromRust(g, caller+"::wrong"))
	files["app/src/lib.rs"] = `mod call;`
	g = buildRustGraph(t, files)
	ResolveRustScopeCalls(g)
	require.Equal(t, []string{"unresolved::parse"}, callTargetsFromRust(g, caller+"::direct"))
}

func TestRustQualifiedFreeFunctionTestImports(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"src/lib.rs": `mod util;
mod tests { use super::util; fn from_parent() { util::run(); } }
mod explicit { use crate::util; fn from_crate() { util::run(); } }
mod other { fn missing() { util::run(); } }`,
		"src/util.rs":         `pub fn run() {}`,
		"support/src/lib.rs":  `pub fn run() {}`,
		"checks/tests/run.rs": `fn inherited() { kit::run(); }`,
		"other/tests/run.rs":  `fn unrelated() { kit::run(); }`,
	})
	for file, body := range map[string]string{
		"Cargo.toml":         "[workspace]\n[workspace.dependencies]\nkit={package='support-kit',path='support'}",
		"support/Cargo.toml": "[package]\nname='support-kit'",
		"checks/Cargo.toml":  "[package]\nname='checks'\n[dev-dependencies]\nkit.workspace=true",
		"other/Cargo.toml":   "[package]\nname='other'",
	} {
		r, err := languages.NewTOMLExtractor().Extract(file, []byte(body))
		require.NoError(t, err)
		g.AddBatch(r.Nodes, r.Edges)
	}
	ResolveRustScopeCalls(g)
	for _, id := range []string{"src/lib.rs::from_parent", "src/lib.rs::from_crate"} {
		require.Equal(t, []string{"src/util.rs::run"}, callTargetsFromRust(g, id))
	}
	require.Equal(t, []string{"support/src/lib.rs::run"}, callTargetsFromRust(g, "checks/tests/run.rs::inherited"))
	for _, id := range []string{"src/lib.rs::missing", "other/tests/run.rs::unrelated"} {
		got := callTargetsFromRust(g, id)
		require.Len(t, got, 1)
		require.True(t, graph.IsUnresolvedTarget(got[0]), "%s: %v", id, got)
	}
}

func TestRustQualifiedFreeFunctionOpenCall(t *testing.T) {
	const caller = "demo/src/client.rs"
	const target = "demo/src/worker.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs":     "mod client; mod worker; mod service;",
		"demo/src/service.rs": "pub(crate) use crate::worker::perform as start;",
		caller:                "use crate::service as api;\nfn run() { api::start(); }",
		target:                "pub(crate) fn perform() {}\npub fn start() {}",
	})
	// The changed file declares both the public spelling and its actual
	// implementation. The incoming leg must follow the renamed re-export,
	// not reject it because the module in the spelling is a facade.
	New(g).ResolveFilesAndIncoming([]string{target})
	require.Equal(t, []string{target + "::perform"}, callTargetsFromRust(g, caller+"::run"))
}

func TestRustQualifiedFreeFunctionCargoEvidence(t *testing.T) {
	const calls = `fn invoke() { kit::start(); kit::finish(); }`
	const a, b = "app/src/deep/inner/a.rs", "app/src/deep/inner/b.rs"
	const loose = "loose/src/deep/inner/c.rs"
	g := &rustImportReadCounter{Store: buildRustGraph(t, map[string]string{
		a: calls, b: calls, loose: calls,
		"support/src/lib.rs": "pub fn start() {}\npub fn finish() {}",
	}), readsByID: make(map[string]int)}
	manifest := func(dir, src string) {
		t.Helper()
		r, err := languages.NewTOMLExtractor().Extract(dir+"/Cargo.toml", []byte(src))
		require.NoError(t, err)
		g.AddBatch(r.Nodes, r.Edges)
	}
	const deps = "\n[dependencies]\nkit={package='support',path='../support'}"
	manifest("app", "[package]\nname='app'"+deps)
	manifest("support", "[package]\nname='support'")
	ResolveRustScopeCalls(g)
	want := []string{"support/src/lib.rs::start", "support/src/lib.rs::finish"}
	for _, file := range []string{a, b} {
		require.ElementsMatch(t, want, callTargetsFromRust(g, file+"::invoke"))
	}
	require.ElementsMatch(t, []string{"unresolved::start", "unresolved::finish"}, callTargetsFromRust(g, loose+"::invoke"))
	for _, dir := range []string{"app/src/deep/inner", "app/src", "app", "support", "loose/src/deep/inner", "loose"} {
		require.Equal(t, 1, g.readsByID[dir+"/Cargo.toml::[package]"], dir)
	}
	manifest("loose", "[package]\nname='loose'"+deps)
	ResolveRustScopeCalls(g)
	require.ElementsMatch(t, want, callTargetsFromRust(g, loose+"::invoke"))
}

func TestRustQualifiedFreeFunctionInlineScope(t *testing.T) {
	const file = "src/lib.rs"
	g := buildRustGraph(t, map[string]string{file: `
mod left {
    pub fn state() {}
}
mod right {
    pub fn state() {}
}
mod client {
    use super::right as side;
    fn inside() { side::state(); }
}
use crate::left as side;
fn outside() { side::state(); }
fn local() { use crate::right as side; side::state(); }
fn no_parent() { super::state(); }
fn no_local() { self::state(); }`})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for caller, want := range map[string]string{"inside": "right", "outside": "left", "local": "right"} {
		got := callTargetsFromRust(g, file+"::"+caller)
		require.Len(t, got, 1, caller)
		n := g.GetNode(got[0])
		require.NotNil(t, n, got[0])
		require.Equal(t, "state", n.Name)
		require.Equal(t, want, n.Meta["scope_mod"])
	}
	for _, caller := range []string{"no_parent", "no_local"} {
		require.Equal(t, []string{"unresolved::state"}, callTargetsFromRust(g, file+"::"+caller))
	}
}

func TestRustQualifiedFreeFunctionBoundaries(t *testing.T) {
	const file = "crates/app/src/lib.rs"
	g := buildRustGraph(t, map[string]string{
		file: `
mod local;
mod mirror;
mod duplicate;
use crate::local as chosen;
use crate::mirror as chosen;
use shared_tools::api as remote;
fn conflict() { chosen::run(); }
fn unmounted() { crate::lost::run(); }
fn duplicate_files() { duplicate::run(); }
fn local_only() { crate::api::run(); }
fn external() { remote::run(); }
fn restricted() { remote::internal(); }
fn block_function() { local::nested(); }
fn from_glob() { mirror::start(); }`,
		"crates/app/src/local.rs":         "pub fn run() {}\npub fn start() {}\nfn outer() { fn nested() {} }",
		"crates/app/src/lost.rs":          `pub fn run() {}`,
		"crates/app/src/mirror.rs":        `pub use crate::local::*;`,
		"crates/app/src/duplicate.rs":     `pub fn run() {}`,
		"crates/app/src/duplicate/mod.rs": `pub fn run() {}`,
		"crates/shared-tools/src/lib.rs":  "pub mod api {\n    pub fn run() {}\n    pub(crate) fn internal() {}\n}",
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	require.Equal(t, []string{"crates/shared-tools/src/lib.rs::run"}, callTargetsFromRust(g, file+"::external"))
	require.Equal(t, []string{"crates/app/src/local.rs::start"}, callTargetsFromRust(g, file+"::from_glob"))
	for _, caller := range []string{"conflict", "unmounted", "duplicate_files", "local_only", "restricted", "block_function"} {
		got := callTargetsFromRust(g, file+"::"+caller)
		require.Len(t, got, 1, caller)
		require.True(t, graph.IsUnresolvedTarget(got[0]), "%s unexpectedly called %s", caller, got[0])
	}
}

// TestRustScope_LocalShadowsImport: when a local binding (here a
// parameter) shares a name with an imported item, the local wins — the
// shadowed name is NOT resolved to the (module-path) free function.
func TestRustScope_LocalShadowsImport(t *testing.T) {
	src := `
fn helper() {}

fn run(helper: u32) {
    self::helper();
}
`
	g := buildRustGraph(t, map[string]string{"lib.rs": src})

	ResolveRustScopeCalls(g)

	// The param `helper` shadows the free function, so the module-path
	// call must stay unresolved rather than binding to lib.rs::helper.
	for _, e := range g.GetOutEdges("lib.rs::run") {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		require.NotEqual(t, "lib.rs::helper", e.To,
			"shadowed self::helper() must not resolve to the free function while a local `helper` is in scope")
		require.True(t, graph.IsUnresolvedTarget(e.To),
			"shadowed call should remain unresolved, got %s", e.To)
	}
}

// TestRustScope_AmbiguousStaysUnresolved: a `Type::method` call where
// two types of the same name each have the method is ambiguous and must
// be left unresolved.
func TestRustScope_AmbiguousStaysUnresolved(t *testing.T) {
	// Two `impl Widget` blocks in two files, both defining `build`.
	// Foo::build()-style ambiguity: a single owner name `Widget` mapping
	// to two distinct method nodes (different files) → ambiguous.
	fileA := `
struct Widget {}

impl Widget {
    fn build() -> Widget { Widget {} }
}
`
	fileB := `
struct Widget {}

impl Widget {
    fn build() -> Widget { Widget {} }
}

fn run() {
    let _w = Widget::build();
}
`
	g := buildRustGraph(t, map[string]string{"a.rs": fileA, "b.rs": fileB})

	ResolveRustScopeCalls(g)

	for _, e := range g.GetOutEdges("b.rs::run") {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		require.True(t, graph.IsUnresolvedTarget(e.To),
			"ambiguous Widget::build() (two same-name owners) must stay unresolved, got %s", e.To)
	}
}

// TestRustScope_ConstructorReceiverBind: a `let c = Config::default()` local
// seeds tenv[c]=Config in the extractor, so the selector call `c.tune()` binds
// to Config.tune end to end through the receiver_type path. A same-named method
// on a different type must NOT be picked — the inferred owner is exact.
func TestRustScope_ConstructorReceiverBind(t *testing.T) {
	src := `
struct Config {}

impl Config {
    fn default() -> Config { Config {} }
    fn tune(&self) {}
}

struct Other {}

impl Other {
    fn tune(&self) {}
}

fn run() {
    let c = Config::default();
    c.tune();
}
`
	g := buildRustGraph(t, map[string]string{"lib.rs": src})

	ResolveRustScopeCalls(g)

	targets := callTargetsFromRust(g, "lib.rs::run")
	require.Contains(t, targets, "lib.rs::Config.tune",
		"c.tune() where c = Config::default() should bind to Config.tune, got %v", targets)
	require.NotContains(t, targets, "lib.rs::Other.tune",
		"the same-named method on Other must not be picked")
}

// TestRustScope_Idempotent: a second run does not change the resolved
// state nor produce additional rebindings.
func TestRustScope_Idempotent(t *testing.T) {
	src := `
struct Foo {}

impl Foo {
    fn new() -> Foo { Foo {} }
    fn run(&self) {
        let _f = Foo::new();
        self.helper();
    }
    fn helper(&self) {}
}
`
	g := buildRustGraph(t, map[string]string{"lib.rs": src})

	first := ResolveRustScopeCalls(g)
	require.GreaterOrEqual(t, first, 2)

	before := callTargetsFromRust(g, "lib.rs::Foo.run")

	second := ResolveRustScopeCalls(g)
	require.Equal(t, 0, second, "second run should land no NEW edges (already resolved)")

	after := callTargetsFromRust(g, "lib.rs::Foo.run")
	require.ElementsMatch(t, before, after, "edge targets must be stable across runs")
}

// TestRustScope_NoOpOnNonRust: the pass is a no-op when there are no
// Rust nodes.
func TestRustScope_NoOpOnNonRust(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "x.go::F", Kind: graph.KindFunction, Name: "F", Language: "go"})
	require.Equal(t, 0, ResolveRustScopeCalls(g))
}

// Guard that the extractor stamps the metadata this pass depends on, so
// a future extractor change that drops it fails loudly here rather than
// silently regressing resolution.
func TestRustScope_ExtractorStampsPathMeta(t *testing.T) {
	src := `
struct Foo {}
impl Foo { fn new() -> Foo { Foo {} } }
fn run() { let _f = Foo::new(); }
`
	g := buildRustGraph(t, map[string]string{"lib.rs": src})
	e := findCallWithPathMeta(g, "lib.rs::run")
	require.NotNil(t, e, "Foo::new() call edge should carry rust_path meta")
	require.Equal(t, "Foo::new", e.Meta["rust_path"])
}

func findCallWithPathMeta(g graph.Store, fromID string) *graph.Edge {
	for _, e := range g.GetOutEdges(fromID) {
		if e.Kind != graph.EdgeCalls || e.Meta == nil {
			continue
		}
		if _, ok := e.Meta["rust_path"]; ok {
			return e
		}
	}
	return nil
}

// TestRustScope_QualifiedTraitPathNotFreeFunc: `<T as FromStr>::from_str(s)`
// names a trait method, never a module path, so it must not bind to the
// repository's only free function called from_str.
func TestRustScope_QualifiedTraitPathNotFreeFunc(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"src/lib.rs":  "pub mod read;\npub mod text;\n",
		"src/text.rs": "pub fn from_str(s: &str) -> usize {\n    s.len()\n}\n",
		"src/read.rs": "use std::str::FromStr;\n\npub fn read<T: FromStr>(s: &str) -> Option<T> {\n    <T as FromStr>::from_str(s).ok()\n}\n",
	})

	ResolveRustScopeCalls(g)

	free := "src/text.rs::from_str"
	require.NotNil(t, g.GetNode(free))
	require.NotContains(t, callTargetsFromRust(g, "src/read.rs::read"), free,
		"<T as FromStr>::from_str must not link to a free function")
}

// TestRustScope_QualifiedTraitPathBindsTraitMethod: `<X as A>::go(&x)` binds
// to the trait's go, not to a free function of the same name.
func TestRustScope_QualifiedTraitPathBindsTraitMethod(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"src/lib.rs":  "pub mod a;\npub mod text;\npub mod user;\n",
		"src/text.rs": "pub fn go() {}\n",
		"src/a.rs":    "pub trait A {\n    fn go(&self);\n}\n",
		"src/user.rs": "use crate::a::A;\n\npub fn run<X: A>(x: X) {\n    <X as A>::go(&x);\n}\n",
	})

	ResolveRustScopeCalls(g)

	targets := callTargetsFromRust(g, "src/user.rs::run")
	require.NotContains(t, targets, "src/text.rs::go")
	require.Contains(t, targets, "src/a.rs::A.go")
}

// TestRustScope_QualifiedTraitPathBindsImplMethod: `<Meters as Display>::fmt`
// with a concrete type binds to that type's impl method, not to a free fmt.
func TestRustScope_QualifiedTraitPathBindsImplMethod(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"src/lib.rs":    "pub mod text;\npub mod meters;\n",
		"src/text.rs":   "pub fn fmt() {}\n",
		"src/meters.rs": "use std::fmt::Display;\n\npub struct Meters(pub f64);\n\nimpl Display for Meters {\n    fn fmt(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {\n        Ok(())\n    }\n}\n\npub fn show(m: Meters, f: &mut std::fmt::Formatter) {\n    <Meters as Display>::fmt(&m, f);\n}\n",
	})

	ResolveRustScopeCalls(g)

	targets := callTargetsFromRust(g, "src/meters.rs::show")
	require.NotContains(t, targets, "src/text.rs::fmt")
	require.Contains(t, targets, "src/meters.rs::Meters.fmt")
}

func TestRustScopeRefinesOverrideFallback(t *testing.T) {
	for _, target := range []string{"lib.rs::Runner.run", "lib.rs::Other.run"} {
		t.Run(target, func(t *testing.T) {
			g := buildRustGraph(t, map[string]string{"lib.rs": `trait Runner { fn run(&self); }
trait Other { fn run(&self); }
struct Worker;
impl Runner for Worker { fn run(&self) {} }
`})
			const from = "lib.rs::Worker.run"
			var open *graph.Edge
			for _, e := range g.GetOutEdges(from) {
				if e.Kind == graph.EdgeOverrides {
					open = e
					break
				}
			}
			require.NotNil(t, open)
			require.Equal(t, "unresolved::Runner.run", open.To)
			old := open.To
			open.To = target
			open.Origin = graph.OriginASTInferred
			open.Meta = map[string]any{"rust_override_fallback": old}
			g.ReindexEdges([]graph.EdgeReindex{{Edge: open, OldTo: old}})
			ResolveRustScopeCalls(g)
			var actual []*graph.Edge
			for _, e := range g.GetOutEdges(from) {
				if e.Kind == graph.EdgeOverrides {
					actual = append(actual, e)
				}
			}
			require.Len(t, actual, 1)
			require.Equal(t, "lib.rs::Runner.run", actual[0].To)
			require.Equal(t, graph.OriginASTResolved, actual[0].Origin)
			require.Equal(t, "trait_override", actual[0].Meta["rust_resolution"])
			require.NotContains(t, actual[0].Meta, "rust_override_fallback")
		})
	}
}
