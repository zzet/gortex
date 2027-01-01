package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func rustAsyncResolvedGraph(t *testing.T, files map[string]string) graph.Store {
	t.Helper()
	g, _, _ := extractRustFixture(t, files)
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	return g
}

func rustAsyncHasCall(g graph.Store, from, to string) bool {
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls && e.To == to {
			return true
		}
	}
	return false
}

const rustAsyncStoreFixture = `
pub struct Store;
pub struct Other;
pub struct Session;
pub struct Book;
impl Other {
    pub fn load(&self) -> usize { 9 }
    pub async fn connect() -> Result<Self, ()> { Ok(Self) }
}
impl Session {
    pub fn start(&self) -> usize { 3 }
}
impl Book {
    pub fn load(&self) -> usize { 5 }
    pub async fn start_async(&self) -> Self { Self }
}
pub trait FactoryTrait {
    async fn spawn(&self) -> Self;
    async fn run_it(&self) -> usize { self.spawn().await.load() }
}
impl FactoryTrait for Store {
    async fn spawn(&self) -> Self { Self }
}
impl Store {
    pub async fn connect() -> Result<Self, ()> { Ok(Self) }
    pub async fn create() -> Self { Self }
    pub async fn maybe() -> Option<Self> { Some(Self) }
    pub fn open_sync() -> Result<Self, ()> { Ok(Self) }
    pub async fn refresh(&self) -> Result<Self, ()> { Ok(Self) }
    pub async fn refresh_async(&self) -> Self { Self }
    pub fn prepare(self) -> Self { self }
    pub fn session(&self) -> Session { Session }
    pub fn new_store() -> Self { Self }
    pub async fn start_async(&self) -> Result<Self, ()> { Ok(Self) }
    pub fn lookup(&self) -> Result<Book, ()> { Ok(Book) }
    pub fn maybe_book(&self) -> Option<Book> { Some(Book) }
    pub fn load(&self) -> usize { 42 }
    pub fn finish(&self) -> usize { 7 }
    pub async fn run_bound(&self) -> Result<usize, ()> {
        let s = self.refresh().await?;
        Ok(s.load())
    }
    pub async fn run_direct(&self) -> Result<usize, ()> {
        Ok(self.refresh().await?.load())
    }
}
async fn make_store() -> Result<Store, ()> { Store::connect().await }
async fn direct_await() -> usize { Store::create().await.load() }
async fn direct_try() -> Result<usize, ()> { Ok(Store::connect().await?.load()) }
async fn direct_unwrap() -> usize { Store::connect().await.unwrap().load() }
async fn direct_expect() -> usize { Store::connect().await.expect("x").load() }
async fn direct_option_unwrap() -> usize { Store::maybe().await.unwrap().load() }
async fn direct_option_try() -> Option<usize> { Some(Store::maybe().await?.load()) }
async fn direct_sync_chain() -> usize { Store::connect().await?.prepare().finish() }
async fn direct_sync_other_type() -> usize { Store::connect().await?.session().start() }
async fn direct_method_base(param: Store) -> Result<usize, ()> { Ok(param.refresh().await?.load()) }
async fn direct_free() -> Result<usize, ()> { Ok(make_store().await?.load()) }
async fn bound_try() -> Result<usize, ()> { let s = Store::connect().await?; Ok(s.load()) }
async fn bound_unwrap_sync() -> usize { let s = Store::connect().await.unwrap().prepare(); s.finish() }
async fn bound_method(param: Store) -> Result<usize, ()> { let s = param.refresh().await?; Ok(s.load()) }
async fn sync_ctor_unwrap() -> usize { Store::open_sync().unwrap().load() }
async fn sync_fallible_direct(s: Store) -> usize { s.lookup().unwrap().load() }
async fn sync_option_direct(s: Store) -> Option<usize> { Some(s.maybe_book()?.load()) }
async fn sync_bound(s: Store) -> usize { let b = s.lookup().unwrap(); b.load() }
async fn sync_fallible_then_async(s: Store) -> usize { s.lookup().unwrap().start_async().await.load() }
async fn sync_factory_async() -> Result<usize, ()> { Ok(Store::new_store().start_async().await?.load()) }
async fn trait_impl_case(s: Store) -> usize { s.spawn().await.load() }
fn negative_pure_sync() -> usize { Store::new_store().session().load() }
async fn negative_wrong_order() -> usize { Store::connect().unwrap().await.load() }
async fn negative_missing_unwrap() -> usize { Store::connect().await.load() }
async fn negative_try_on_bare() -> Result<usize, ()> { Ok(Store::create().await?.load()) }
async fn negative_async_intermediate() -> Result<usize, ()> { Ok(Store::connect().await?.refresh_async().load()) }
async fn negative_shadowed_bound() -> usize {
    let s = Store::connect().await.unwrap();
    let f = |s: Other| s.load();
    let _ = f;
    s.load()
}
async fn negative_unknown_base(mystery: u8) -> Result<usize, ()> { Ok(mystery.refresh().await?.load()) }
`

// TestRustAsyncChainDirectAndBound: methods on the unwrapped result of
// an async factory/method call bind to the proven owner — never to the
// same-named method on the decoy type — for .await, .await?,
// .await.unwrap(), .await.expect(...) and Option shells, with
// synchronous intermediate hops (same type and a different declared
// return type) and for both direct chains and let-bound values.
func TestRustAsyncChainDirectAndBound(t *testing.T) {
	const file = "src/lib.rs"
	g := rustAsyncResolvedGraph(t, map[string]string{file: rustAsyncStoreFixture})
	load := file + "::Store.load"
	for _, caller := range []string{
		"direct_await", "direct_try", "direct_unwrap", "direct_expect",
		"direct_option_unwrap", "direct_option_try", "direct_method_base",
		"direct_free", "bound_try", "bound_method",
	} {
		requireEdge(t, g, file+"::"+caller, load, graph.EdgeCalls, caller+" must bind to Store.load")
	}
	requireEdge(t, g, file+"::direct_sync_chain", file+"::Store.finish", graph.EdgeCalls, "sync Self intermediate keeps the owner")
	requireEdge(t, g, file+"::direct_sync_other_type", file+"::Session.start", graph.EdgeCalls, "sync intermediate follows its declared return type")
	requireEdge(t, g, file+"::bound_unwrap_sync", file+"::Store.finish", graph.EdgeCalls, "bound value keeps sync intermediate type")
	requireEdge(t, g, file+"::Store.run_bound", load, graph.EdgeCalls, "self-based bound value binds to Store.load")
	requireEdge(t, g, file+"::Store.run_direct", load, graph.EdgeCalls, "self-based direct chain binds to Store.load")
	for _, caller := range []string{"sync_ctor_unwrap", "trait_impl_case"} {
		requireEdge(t, g, file+"::"+caller, load, graph.EdgeCalls, caller+" must bind to Store.load")
	}
	bookLoad := file + "::Book.load"
	for _, caller := range []string{"sync_fallible_direct", "sync_option_direct", "sync_bound", "sync_fallible_then_async"} {
		requireEdge(t, g, file+"::"+caller, bookLoad, graph.EdgeCalls, caller+" must bind to Book.load")
	}
	requireEdge(t, g, file+"::sync_factory_async", load, graph.EdgeCalls, "sync factory feeding an awaited method binds to Store.load")
	for _, caller := range []string{
		"negative_pure_sync", "negative_wrong_order", "negative_missing_unwrap",
		"negative_try_on_bare", "negative_async_intermediate",
		"negative_unknown_base",
	} {
		require.False(t, rustAsyncHasCall(g, file+"::"+caller, load), caller+" must not bind to Store.load")
		require.False(t, rustAsyncHasCall(g, file+"::"+caller, file+"::Other.load"), caller+" must not bind to the decoy Other.load")
		require.False(t, rustAsyncHasCall(g, file+"::"+caller, bookLoad), caller+" must not bind to Book.load")
	}
	// The typed closure parameter proves only the inner call's owner. The
	// later call on the shadowed async binding must not inherit that type.
	shadowed := file + "::negative_shadowed_bound"
	closureLine := strings.Count(strings.SplitN(rustAsyncStoreFixture, "let f = |s: Other| s.load();", 2)[0], "\n") + 1
	var closureCalls int
	for _, edge := range g.GetOutEdges(shadowed) {
		if edge.Kind != graph.EdgeCalls {
			continue
		}
		if edge.To == file+"::Other.load" {
			require.Equal(t, closureLine, edge.Line)
			require.Equal(t, graph.OriginASTResolved, edge.Origin)
			closureCalls++
		}
	}
	require.Equal(t, 1, closureCalls)
	require.False(t, rustAsyncHasCall(g, shadowed, load))
	require.False(t, rustAsyncHasCall(g, shadowed, bookLoad))
	require.False(t, rustAsyncHasCall(g, file+"::FactoryTrait.run_it", load),
		"an awaited trait Self return cannot prove a concrete owner")
}

// TestRustAsyncChainCrossFile: a bare qualifier imported from another
// module and a crate:: qualified factory both prove their owner module;
// the same spelling through a foreign crate does not.
func TestRustAsyncChainCrossFile(t *testing.T) {
	g := rustAsyncResolvedGraph(t, map[string]string{
		"src/store.rs": `
pub struct Store;
impl Store {
    pub async fn connect() -> Result<Self, ()> { Ok(Self) }
    pub fn load(&self) -> usize { 42 }
}`,
		"src/use.rs": `
use crate::store::Store;
async fn bare_case() -> Result<usize, ()> { Ok(Store::connect().await?.load()) }
async fn qualified_case() -> Result<usize, ()> { Ok(crate::store::Store::connect().await?.load()) }
async fn foreign_case() -> Result<usize, ()> { Ok(other_crate::Store::connect().await?.load()) }
`,
	})
	requireEdge(t, g, "src/use.rs::bare_case", "src/store.rs::Store.load", graph.EdgeCalls, "imported bare qualifier binds in its own module")
	requireEdge(t, g, "src/use.rs::qualified_case", "src/store.rs::Store.load", graph.EdgeCalls, "crate:: qualifier binds in its named module")
	require.False(t, rustAsyncHasCall(g, "src/use.rs::foreign_case", "src/store.rs::Store.load"),
		"a foreign-crate qualifier must not borrow the local Store")
}

// TestRustAsyncChainGlobAndAmbiguity: a glob import does not prove a
// bare qualifier names the local type in another file, and two
// same-named types with the same async factory stay ambiguous.
func TestRustAsyncChainGlobAndAmbiguity(t *testing.T) {
	g := rustAsyncResolvedGraph(t, map[string]string{
		"src/store.rs": `
pub struct Store;
impl Store {
    pub async fn connect() -> Result<Self, ()> { Ok(Self) }
    pub fn load(&self) -> usize { 42 }
}`,
		"src/glob.rs": `
use foreign::*;
async fn glob_case() -> Result<usize, ()> { Ok(Store::connect().await?.load()) }
`,
	})
	require.False(t, rustAsyncHasCall(g, "src/glob.rs::glob_case", "src/store.rs::Store.load"),
		"a glob import must not prove the local Store")

	const store = `
pub struct Store;
impl Store {
    pub async fn connect() -> Result<Self, ()> { Ok(Self) }
    pub fn load(&self) -> usize { 1 }
}`
	g = rustAsyncResolvedGraph(t, map[string]string{
		"src/a.rs":   store,
		"src/b.rs":   store,
		"src/use.rs": `async fn amb_case() -> Result<usize, ()> { Ok(Store::connect().await?.load()) }`,
	})
	require.False(t, rustAsyncHasCall(g, "src/use.rs::amb_case", "src/a.rs::Store.load"), "ambiguous Store must not bind to a")
	require.False(t, rustAsyncHasCall(g, "src/use.rs::amb_case", "src/b.rs::Store.load"), "ambiguous Store must not bind to b")
}

// TestRustAsyncChainLookalikeShells: a locally defined Result type and
// an imported Result are not the prelude shell, so unwrapping their
// lookalike returns never drives a chain hop.
func TestRustAsyncChainLookalikeShells(t *testing.T) {
	g := rustAsyncResolvedGraph(t, map[string]string{
		"src/lib.rs": `
pub struct Result<T> { pub inner: T }
impl<T> Result<T> { pub fn unwrap(self) -> T { self.inner } }
pub struct Store;
impl Store {
    pub async fn connect() -> Result<Self> { Result { inner: Self } }
    pub fn load(&self) -> usize { 42 }
}
pub struct Other;
impl Other { pub fn load(&self) -> usize { 9 } }
async fn local_lookalike() -> usize { Store::connect().await.unwrap().load() }
`,
		"src/imported.rs": `
use other::Result;
pub struct Warehouse;
impl Warehouse {
    pub async fn connect() -> Result<Self> { todo!() }
    pub fn load(&self) -> usize { 3 }
}
pub struct Other;
impl Other { pub fn load(&self) -> usize { 9 } }
async fn imported_lookalike() -> usize { Warehouse::connect().await.unwrap().load() }
`,
	})
	require.False(t, rustAsyncHasCall(g, "src/lib.rs::local_lookalike", "src/lib.rs::Store.load"),
		"a local Result type is not the prelude shell")
	require.False(t, rustAsyncHasCall(g, "src/imported.rs::imported_lookalike", "src/imported.rs::Warehouse.load"),
		"an imported Result is not the prelude shell")
}

// TestRustAsyncChainQualifiedInnerModule: a fallible hop producing
// crate::wrong::Book must not fall back to the same-named Book in
// crate::book, while the correctly qualified hop binds there.
func TestRustAsyncChainQualifiedInnerModule(t *testing.T) {
	g := rustAsyncResolvedGraph(t, map[string]string{
		"src/book.rs": `
pub struct Book;
impl Book { pub fn load(&self) -> usize { 5 } }
`,
		"src/a.rs": `
pub struct Maker;
impl Maker {
    pub fn lookup_wrong(&self) -> Result<crate::wrong::Book, ()> { todo!() }
    pub fn lookup_right(&self) -> Result<crate::book::Book, ()> { todo!() }
}
`,
		"src/use.rs": `
use crate::a::Maker;
fn mismatch(m: Maker) -> usize { m.lookup_wrong().unwrap().load() }
fn match_case(m: Maker) -> usize { m.lookup_right().unwrap().load() }
`,
	})
	require.False(t, rustAsyncHasCall(g, "src/use.rs::mismatch", "src/book.rs::Book.load"),
		"crate::wrong::Book must not borrow crate::book's Book by last segment")
	requireEdge(t, g, "src/use.rs::match_case", "src/book.rs::Book.load", graph.EdgeCalls,
		"crate::book::Book binds in its named module")
}

// TestRustAsyncChainSelfAndBareModuleAnchor: a Self or bare produced
// type keeps its declaring module. When the real type's method comes
// from a derive (no graph node), a same-named type's inherent method
// in another module must not receive the terminal hop; inherent
// methods in the declaring module still bind.
func TestRustAsyncChainSelfAndBareModuleAnchor(t *testing.T) {
	g := rustAsyncResolvedGraph(t, map[string]string{
		"src/a.rs": `
#[derive(Clone)] pub struct Store;
#[derive(Clone)] pub struct Conn;
impl Store {
    pub async fn connect() -> Result<Self, ()> { Ok(Self) }
    pub fn conn(&self) -> Result<Conn, ()> { Ok(Conn) }
    pub fn describe(&self) -> usize { 1 }
}
impl Conn {
    pub fn describe(&self) -> usize { 2 }
}
pub async fn decoy_self() -> Store { Store::connect().await.unwrap().clone() }
pub fn decoy_inner(s: Store) -> Conn { s.conn().unwrap().clone() }
pub async fn positive_self() -> usize { Store::connect().await.unwrap().describe() }
pub fn positive_inner(s: Store) -> usize { s.conn().unwrap().describe() }
`,
		"src/b.rs": `
pub struct Store;
impl Store { pub fn clone(&self) -> Self { Store } }
pub struct Conn;
impl Conn { pub fn clone(&self) -> Self { Conn } }
`,
	})
	require.False(t, rustAsyncHasCall(g, "src/a.rs::decoy_self", "src/b.rs::Store.clone"),
		"Self must not borrow another module's Store.clone")
	require.False(t, rustAsyncHasCall(g, "src/a.rs::decoy_inner", "src/b.rs::Conn.clone"),
		"a bare produced Conn must not borrow another module's Conn.clone")
	requireEdge(t, g, "src/a.rs::positive_self", "src/a.rs::Store.describe", graph.EdgeCalls,
		"an inherent method in the declaring module still binds")
	requireEdge(t, g, "src/a.rs::positive_inner", "src/a.rs::Conn.describe", graph.EdgeCalls,
		"an inherent method on the bare produced type still binds")
}

// TestRustAsyncChainFreeImportIdentity: a bare free-function base is
// proven by the caller's import evidence — an explicit crate:: import
// binds the local function it names, a foreign import of the same
// name does not borrow it, and a same-file call needs no import.
func TestRustAsyncChainFreeImportIdentity(t *testing.T) {
	g := rustAsyncResolvedGraph(t, map[string]string{
		"src/local.rs": `
pub struct Store;
impl Store {
    pub async fn connect() -> Result<Self, ()> { Ok(Self) }
    pub fn load(&self) -> usize { 42 }
}
pub async fn make_store() -> Result<Store, ()> { Store::connect().await }
async fn local_case() -> Result<usize, ()> { Ok(make_store().await?.load()) }
`,
		"src/foreign_use.rs": `
use other::make_store;
async fn imported_case() -> Result<usize, ()> { Ok(make_store().await?.load()) }
`,
		"src/crate_use.rs": `
use crate::local::make_store;
async fn crate_case() -> Result<usize, ()> { Ok(make_store().await?.load()) }
`,
	})
	requireEdge(t, g, "src/local.rs::local_case", "src/local.rs::Store.load", graph.EdgeCalls,
		"a same-file free call binds without an import")
	requireEdge(t, g, "src/crate_use.rs::crate_case", "src/local.rs::Store.load", graph.EdgeCalls,
		"an explicit crate:: import binds the function it names")
	require.False(t, rustAsyncHasCall(g, "src/foreign_use.rs::imported_case", "src/local.rs::Store.load"),
		"a foreign import of the same name must not borrow the local function")
}

// TestRustAsyncChainSiblingInlineMods: two Store types in sibling
// inline modules of one file share the "<file>::Store" member-of ID.
// The shared ID alone must not let mod b's inherent clone receive a
// hop produced in mod a, while mod a's own describe still binds.
func TestRustAsyncChainSiblingInlineMods(t *testing.T) {
	const file = "src/lib.rs"
	g := rustAsyncResolvedGraph(t, map[string]string{file: `
mod a {
    pub struct Store;
    impl Store {
        pub async fn connect() -> Result<Self, ()> { Ok(Self) }
        pub fn describe(&self) -> usize { 1 }
    }
    pub async fn decoy_case() -> usize { Store::connect().await.unwrap().clone() }
    pub async fn positive_case() -> usize { Store::connect().await.unwrap().describe() }
}
mod b {
    pub struct Store;
    impl Store {
        pub fn clone(&self) -> Self { Store }
        pub fn describe(&self) -> usize { 9 }
    }
}
`})
	callsNamed := func(fromID, name string) []*graph.Node {
		var out []*graph.Node
		for _, e := range g.GetOutEdges(fromID) {
			if e.Kind != graph.EdgeCalls {
				continue
			}
			if n := g.GetNode(e.To); n != nil && n.Name == name {
				out = append(out, n)
			}
		}
		return out
	}
	decoy := requireRustNode(t, g, "decoy_case", file, graph.KindFunction)
	require.Empty(t, callsNamed(decoy.ID, "clone"),
		"mod b's clone must not receive a hop produced in mod a")
	positive := requireRustNode(t, g, "positive_case", file, graph.KindFunction)
	matches := callsNamed(positive.ID, "describe")
	require.Len(t, matches, 1, "exactly one describe binds")
	_, module := rustFactoryModule(matches[0])
	require.Equal(t, "a", module, "describe binds in the declaring inline module")
}

func TestRustAsyncChainPatternScopes(t *testing.T) {
	const file = "src/lib.rs"
	g := rustAsyncResolvedGraph(t, map[string]string{file: `
pub struct Client;
pub struct Session;
pub struct Other;
impl Client { pub async fn connect(&self) -> Session { Session } }
impl Session {
    pub fn first(&self) -> Option<Client> { None }
    pub fn retry(&self) {}
    pub fn peers(&self) -> Vec<Client> { vec![] }
}
impl Other {
    pub async fn connect(&self) -> Other { Other }
    pub fn first(&self) -> Option<Client> { None }
    pub fn retry(&self) {}
    pub fn peers(&self) -> Vec<Client> { vec![] }
}
async fn choose(client: Client) {
    if let Some(client) = client.connect().await.first() {
        client.connect().await;
    } else {
        client.connect().await.retry();
    }
    for client in client.connect().await.peers() {
        client.connect().await;
    }
}
async fn unwrap(client: Option<Client>) {
    if let Some(client) = client { client.connect().await; }
}
`})
	for _, name := range []string{"first", "retry", "peers"} {
		requireEdge(t, g, file+"::choose", file+"::Session."+name, graph.EdgeCalls, name)
		require.False(t, rustAsyncHasCall(g, file+"::choose", file+"::Other."+name))
	}
	requireEdge(t, g, file+"::unwrap", file+"::Client.connect", graph.EdgeCalls, "the successful branch sees the payload")
}

// TestRustAsyncChainLexicalVarBase: a plain variable base is typed by
// the lexically nearest preceding let, not a file-wide name guess. An
// explicitly typed let binds; an inner shadow with no proven type
// stops the lookup instead of falling back to the outer binding.
func TestRustAsyncChainLexicalVarBase(t *testing.T) {
	const file = "src/lib.rs"
	g := rustAsyncResolvedGraph(t, map[string]string{file: `
pub struct Store;
pub struct Maker;
pub struct Other;
impl Other { pub fn load(&self) -> usize { 9 } }
impl Store { pub fn load(&self) -> usize { 42 } }
impl Maker {
    pub async fn make(&self) -> Result<Store, ()> { Ok(Store) }
}
async fn explicit_let() -> Result<usize, ()> {
    let maker: Maker = Maker;
    Ok(maker.make().await?.load())
}
async fn shadowed_let() -> Result<usize, ()> {
    let maker: Maker = Maker;
    let maker = 42;
    Ok(maker.make().await?.load())
}
`})
	requireEdge(t, g, file+"::explicit_let", file+"::Store.load", graph.EdgeCalls,
		"an explicitly typed let bases the chain lexically")
	require.False(t, rustAsyncHasCall(g, file+"::shadowed_let", file+"::Store.load"),
		"an unproven inner shadow must not fall back to the outer let")
}
