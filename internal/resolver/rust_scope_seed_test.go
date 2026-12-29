package resolver

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

var rustSeedFiles = map[string]string{
	"demo/src/lib.rs": `pub mod net;
pub mod shapes;
pub mod store;
pub mod user;
pub use shapes::Circle as Round;
`,
	"demo/src/shapes.rs": `pub trait Area { fn area(&self) -> f32; }
pub trait Named: Area { fn name(&self) -> String; }
pub struct Circle;
impl Circle {
    pub fn new() -> Self { Circle }
    pub fn grow(&self) -> usize { 1 }
}
impl Area for Circle { fn area(&self) -> f32 { 1.0 } }
`,
	"demo/src/net/mod.rs": `pub mod tcp;
pub struct Limit;
impl Limit { pub fn get(&self) -> usize { 1 } }
pub struct Config { pub limit: Limit }
pub fn channel() {}
`,
	"demo/src/net/tcp.rs": `pub fn channel() {}
pub fn connect() {}
`,
	"demo/src/store.rs": `use crate::net::Config;
pub struct Store { pub config: Config }
`,
	"demo/src/user.rs": `use crate::net::tcp;
use crate::shapes::{Area, Circle as Disc, Named};
use crate::store::Store;
pub trait Shape: Named { fn shape(&self); }
pub struct Square;
impl Area for Square { fn area(&self) -> f32 { 2.0 } }
impl Store { pub fn limit(&self) -> usize { self.config.limit.get() } }
pub fn build() {
    let _ = Disc::new();
    tcp::connect();
    tcp::channel();
}
pub fn measure<T: Named>(x: T) { x.name(); }
pub fn total(x: &Disc) { x.grow(); }
`,
}

// rustSeedGraph is rustSeedFiles as one repository of store.
func rustSeedGraph(t *testing.T, store graph.Store) graph.Store {
	t.Helper()
	src := buildRustGraph(t, rustSeedFiles)
	nodes := src.AllNodes()
	for _, n := range nodes {
		n.RepoPrefix = "demo"
	}
	store.AddBatch(nodes, src.AllEdges())
	return store
}

func rustSeedStores(t *testing.T, run func(t *testing.T, open func(*testing.T) graph.Store)) {
	t.Run("memory", func(t *testing.T) { run(t, func(*testing.T) graph.Store { return graph.New() }) })
	t.Run("sqlite", func(t *testing.T) { run(t, openFrameworkScopedSQLiteStore) })
}

// rustLinksOf lists where the calls, overrides, supertraits and imports of one
// file lead.
func rustLinksOf(g graph.Store, file string) []string {
	var out []string
	for _, kind := range []graph.EdgeKind{graph.EdgeCalls, graph.EdgeOverrides, graph.EdgeExtends, graph.EdgeImports} {
		for e := range g.EdgesByKind(kind) {
			if e != nil && e.FilePath == file {
				out = append(out, fmt.Sprintf("%s:%d %s -> %s", e.Kind, e.Line, e.From, e.To))
			}
		}
	}
	sort.Strings(out)
	return out
}

func resolveRustAfterSave(store graph.Store, file string) FrameworkSynthReport {
	return RunFrameworkSynthesizersScopedForFiles(store, map[string]bool{"demo": true}, []string{file}, false)
}

// TestRustScopeSaveResolvesLikeTheWholeRepository saves each file in turn: its
// links must come out as if the pass had seen every file.
func TestRustScopeSaveResolvesLikeTheWholeRepository(t *testing.T) {
	rustSeedStores(t, func(t *testing.T, open func(*testing.T) graph.Store) {
		whole := rustSeedGraph(t, open(t))
		ResolveRustScopeCalls(whole)
		want := rustLinksOf(whole, "demo/src/user.rs")
		for _, link := range []string{
			"calls:7 demo/src/user.rs::Store.limit -> demo/src/net/mod.rs::Limit.get",
			"calls:9 demo/src/user.rs::build -> demo/src/shapes.rs::Circle.new",
			"calls:10 demo/src/user.rs::build -> demo/src/net/tcp.rs::connect",
			"calls:13 demo/src/user.rs::measure -> demo/src/shapes.rs::Named.name",
			"calls:14 demo/src/user.rs::total -> demo/src/shapes.rs::Circle.grow",
			"extends:4 demo/src/user.rs::Shape -> demo/src/shapes.rs::Named",
			"imports:1 demo/src/user.rs -> demo/src/net/tcp.rs",
			"imports:3 demo/src/user.rs -> demo/src/store.rs",
			"overrides:6 demo/src/user.rs::Square.area -> demo/src/shapes.rs::Area.area",
		} {
			require.Contains(t, want, link)
		}
		for _, file := range slices.Sorted(maps.Keys(rustSeedFiles)) {
			saved := rustSeedGraph(t, open(t))
			resolveRustAfterSave(saved, file)
			require.Equal(t, rustLinksOf(whole, file), rustLinksOf(saved, file), "links of %s after a save", file)
		}
	})
}

// TestRustScopeSaveReadsEveryDeclarationOfAName: names with more declarations
// than the shared seed retains rows. A call must reach the last of them, and a
// call with two candidates must stay open instead of taking the first.
func TestRustScopeSaveReadsEveryDeclarationOfAName(t *testing.T) {
	rustSeedStores(t, func(t *testing.T, open func(*testing.T) graph.Store) {
		const others = frameworkScopeRetainedRowCap + 100
		const file = "demo/src/user.rs"
		method := func(path, owner, name string) *graph.Node {
			n := frameworkTestNode("demo", path, path+"::"+owner+"."+name, graph.KindMethod, name, "rust", map[string]any{"receiver": owner})
			n.StartLine = 1
			return n
		}
		function := func(path, name string) *graph.Node {
			return frameworkTestNode("demo", path, path+"::"+name, graph.KindFunction, name, "rust", nil)
		}
		caller := function(file, "caller")
		nodes := []*graph.Node{
			caller, function("demo/src/a.rs", "channel"), function("demo/src/z.rs", "channel"), method("demo/src/z.rs", "Zone", "new"),
			frameworkTestNode("demo", file, file, graph.KindFile, file, "rust", nil),
			frameworkTestNode("demo", "demo/src/z.rs", "demo/src/z.rs::Zone", graph.KindType, "Zone", "rust", map[string]any{"visibility": "public"}),
		}
		for i := range others {
			path := fmt.Sprintf("demo/src/m%05d.rs", i)
			nodes = append(nodes, method(path, fmt.Sprintf("Type%d", i), "new"), method(path, fmt.Sprintf("Type%d", i), "channel"))
		}
		store := open(t)
		store.AddBatch(nodes, []*graph.Edge{
			{From: caller.ID, To: "unresolved::new", Kind: graph.EdgeCalls, FilePath: file, Line: 1, Meta: map[string]any{"rust_path": "crate::z::Zone::new"}},
			{From: caller.ID, To: "unresolved::channel", Kind: graph.EdgeCalls, FilePath: file, Line: 2, Meta: map[string]any{"rust_path": "a::channel"}},
		})
		rep := resolveRustAfterSave(store, file)
		require.Equal(t, []string{
			"calls:1 " + caller.ID + " -> demo/src/z.rs::Zone.new",
			"calls:2 " + caller.ID + " -> unresolved::channel",
		}, rustLinksOf(store, file))
		require.Zero(t, rep.ScopeBytes, "a Rust file must not build the shared bounded seed")
	})
}

// TestRustScopeSaveKeepsAChangedFilesOwnField: two types share a name and a
// field name; the changed file's field decides for its own impl block.
func TestRustScopeSaveKeepsAChangedFilesOwnField(t *testing.T) {
	rustSeedStores(t, func(t *testing.T, open func(*testing.T) graph.Store) {
		src := buildRustGraph(t, map[string]string{
			"demo/src/a.rs": "pub struct Fast;\nimpl Fast { pub fn go(&self) {} }\npub struct Inner { gear: Fast }\nimpl Inner { fn run(&self) { self.gear.go(); } }\n",
			"demo/src/b.rs": "pub struct Slow;\nimpl Slow { pub fn go(&self) {} }\npub struct Inner { gear: Slow }\n",
		})
		nodes := src.AllNodes()
		for _, n := range nodes {
			n.RepoPrefix = "demo"
		}
		store := open(t)
		store.AddBatch(nodes, src.AllEdges())
		resolveRustAfterSave(store, "demo/src/a.rs")
		require.Contains(t, rustLinksOf(store, "demo/src/a.rs"), "calls:4 demo/src/a.rs::Inner.run -> demo/src/a.rs::Fast.go")
	})
}

// TestRustScopeSaveSeesAnArcImplementationElsewhere: an unchanged file gives
// Arc a method of the same name through a trait's default body. Only its file
// node tells, and without it the call would lead to the wrapped trait.
func TestRustScopeSaveSeesAnArcImplementationElsewhere(t *testing.T) {
	rustSeedStores(t, func(t *testing.T, store func(*testing.T) graph.Store) {
		const file = "demo/src/user.rs"
		files := map[string]string{
			file:                "use std::sync::Arc;\npub trait Job { fn fire(&self); }\npub struct Holder { job: Arc<dyn Job> }\nimpl Holder { fn run(&self) { self.job.fire(); } }\n",
			"demo/src/other.rs": "pub trait Alarm { fn fire(&self) {} }\n",
			"demo/src/wide.rs":  "use std::sync::Arc;\nuse crate::other::Alarm;\nimpl<T> Alarm for Arc<T> {}\n",
		}
		links := func(changed string) []string {
			src := buildRustGraph(t, files)
			nodes := src.AllNodes()
			for _, n := range nodes {
				n.RepoPrefix = "demo"
			}
			g := store(t)
			g.AddBatch(nodes, src.AllEdges())
			if changed == "" {
				ResolveRustScopeCalls(g)
			} else {
				resolveRustAfterSave(g, changed)
			}
			return rustLinksOf(g, file)
		}
		const open = "calls:4 demo/src/user.rs::Holder.run -> unresolved::rust_self_field/self.job.fire"
		require.Contains(t, links(""), open)
		require.Contains(t, links(file), open)
		delete(files, "demo/src/wide.rs")
		require.Contains(t, links(file), "calls:4 demo/src/user.rs::Holder.run -> demo/src/user.rs::Job.fire")
	})
}

func TestRustScopeSaveRefinesProvisionalOverride(t *testing.T) {
	rustSeedStores(t, func(t *testing.T, open func(*testing.T) graph.Store) {
		g := rustSeedGraph(t, open(t))
		const from = "demo/src/user.rs::Square.area"
		const want = "demo/src/shapes.rs::Area.area"
		var edge *graph.Edge
		for _, e := range g.GetOutEdges(from) {
			if e.Kind == graph.EdgeOverrides {
				edge = e
				break
			}
		}
		require.NotNil(t, edge)
		require.Equal(t, "unresolved::Area.area", edge.To)
		old := edge.To
		edge.To = want
		edge.Origin = graph.OriginASTInferred
		edge.Meta = map[string]any{graph.MetaRustOverrideFallback: old}
		g.ReindexEdges([]graph.EdgeReindex{{Edge: edge, OldTo: old}})
		resolveRustAfterSave(g, "demo/src/user.rs")
		var actual []*graph.Edge
		for _, e := range g.GetOutEdges(from) {
			if e.Kind == graph.EdgeOverrides {
				actual = append(actual, e)
			}
		}
		require.Len(t, actual, 1)
		require.Equal(t, want, actual[0].To)
		require.Equal(t, "trait_override", actual[0].Meta["rust_resolution"])
		require.NotContains(t, actual[0].Meta, graph.MetaRustOverrideFallback)
	})
}
