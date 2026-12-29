package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A `mat.buffer()` selector call, where `mat` is a param typed with a
// generic struct (`&SinkMatch<'_>`), binds to that struct's `buffer`
// method — not to its like-named field, and not left unresolved. The
// generic resolver keys methods by their verbatim receiver
// (`SinkMatch<'b>`), which the generics-stripped inferred receiver_type
// (`SinkMatch`) misses; the scope pass' base-name alias binds it.
func TestRustScope_ReceiverTypeSelector(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"lib.rs": `
struct SinkMatch<'b> { buffer: &'b [u8] }

impl<'b> SinkMatch<'b> {
    fn buffer(&self) -> &'b [u8] { self.buffer }
}

fn take(mat: &SinkMatch<'_>) {
    let _b = mat.buffer();
}
`,
	})
	ResolveRustScopeCalls(g)
	targets := callTargetsFromRust(g, "lib.rs::take")
	require.Contains(t, targets, "lib.rs::SinkMatch<'b>.buffer")
}

func TestRustDispatchReceiverEvidence(t *testing.T) {
	const file = "demo/src/lib.rs"
	g := buildRustGraph(t, map[string]string{file: `
struct Book;
impl Book {
    fn for_approval(&self) {}
    fn marked(&self) -> Self { Book }
}
struct Store;
impl Store {
    fn for_approval(&self) {}
    fn book(&self) -> Book { Book }
    fn collect(&self) {}
    fn forward(&self) { self.book().marked().for_approval(); }
    fn unproven(&self) { external().for_approval(); }
}
fn read() -> Book { Book }
fn factory() { read().for_approval(); }
fn typed(s: &Store) { s.book().for_approval(); }
fn local(s: &Store) {
    let item = s.book();
    let s = Book;
    item.for_approval();
}
fn other() {
    let item: Store = Store;
    item.for_approval();
}
fn unrelated() {
    let item = external();
    item.for_approval();
}
fn iterator(items: &[u8]) -> Vec<u8> { items.iter().copied().collect::<Vec<_>>() }
fn direct(items: impl Iterator<Item = u8>) -> Vec<u8> { items.collect() }
fn custom(store: &Store) { store.collect(); }
`})
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	ResolveRustScopeCalls(g)
	ResolveFactoryChains(g)
	for _, caller := range []string{"Store.forward", "factory", "typed", "local"} {
		targets := callTargetsFromRust(g, file+"::"+caller)
		require.Contains(t, targets, file+"::Book.for_approval", caller)
		require.NotContains(t, targets, file+"::Store.for_approval", caller)
	}
	require.Contains(t, callTargetsFromRust(g, file+"::Store.forward"), file+"::Book.marked")
	require.Contains(t, callTargetsFromRust(g, file+"::other"), file+"::Store.for_approval")
	require.Contains(t, callTargetsFromRust(g, file+"::custom"), file+"::Store.collect")
	for _, caller := range []string{"Store.unproven", "unrelated"} {
		require.Contains(t, callTargetsFromRust(g, file+"::"+caller), "unresolved::*.for_approval", caller)
	}
	for _, caller := range []string{"iterator", "direct"} {
		require.Contains(t, callTargetsFromRust(g, file+"::"+caller), "unresolved::*.collect", caller)
	}
}

func TestRustDispatchTraitAndQualifiedImpl(t *testing.T) {
	const file = "demo/src/lib.rs"
	g := buildRustGraph(t, map[string]string{file: `
trait Approve { fn check(&self); }
trait Inspect { fn check(&self); }
struct Book;
impl Book { fn check(&self) {} }
impl Approve for Book { fn check(&self) {} }
struct T;
impl T { fn check(&self) {} }
fn generic<T: Approve>(book: T) { book.check(); }
fn borrowed(book: &dyn Approve) { book.check(); }
fn opaque(book: impl Approve) { book.check(); }
fn ambiguous<U: Approve + Inspect>(book: U) { book.check(); }
fn qualified(book: &Book) { <Book as Approve>::check(book); }
`})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, caller := range []string{"generic", "borrowed", "opaque"} {
		require.Equal(t, []string{file + "::Approve.check"}, callTargetsFromRust(g, file+"::"+caller), caller)
	}
	require.Equal(t, []string{"unresolved::*.check"}, callTargetsFromRust(g, file+"::ambiguous"))
	var implementation string
	for _, edge := range g.GetInEdges(file + "::Approve.check") {
		if edge.Kind == graph.EdgeOverrides {
			implementation = edge.From
		}
	}
	require.NotEmpty(t, implementation)
	require.NotEqual(t, file+"::Book.check", implementation)
	require.Equal(t, []string{implementation}, callTargetsFromRust(g, file+"::qualified"))
}

const rustDispatchPublicBook = `pub struct Book;
impl Book {
    pub fn new() -> Self { Book }
    pub fn check(&self) {}
}`

func TestRustDispatchScopedGlobs(t *testing.T) {
	const root = "demo/src/lib.rs"
	const model = "demo/src/model.rs"
	const reader = "demo/src/reader.rs"
	g := buildRustGraph(t, map[string]string{
		root: `mod model; mod reader; mod other; mod shadow; mod ambiguous; mod named;
struct Book;
impl Book {
    fn new() -> Self { Book }
    fn check(&self) {}
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn inline() { let b = Book::new(); b.check(); }
    fn inline_typed(b: &Book) { b.check(); }
}
#[cfg(test)]
mod properties {
    use super::*;
    use proptest::prelude::*;
    #[test]
    fn property() { let b = Book::new(); b.check(); }
}
mod competing_module {
    use super::*;
    use other::*;
    fn local_conflict() { let b = Book::new(); b.check(); }
}
mod competing_alias {
    use super::*;
    use books::*;
    use crate::other as books;
    fn alias_conflict() { let b = Book::new(); b.check(); }
}
mod competing_library {
    use super::*;
    use catalog::*;
    fn library_conflict() { let b = Book::new(); b.check(); }
}
mod sibling {
    fn no_import() { let b = Book::new(); b.check(); }
}`,
		model: rustDispatchPublicBook,
		reader: `use rstest::*;
use crate::model::*;
fn sibling() { let b = Book::new(); b.check(); }
fn typed(b: &Book) { b.check(); }`,
		"demo/src/other.rs": rustDispatchPublicBook,
		"demo/src/named.rs": `use crate::model::*;
use crate::other::Book;
fn named() { let b = Book::new(); b.check(); }`,
		"demo/src/shadow.rs": `use crate::model::*;
struct Book;
fn shadowed() { let b = Book::new(); b.check(); }`,
		"demo/src/ambiguous.rs": `use crate::model::*;
use crate::other::*;
fn ambiguous() { let b = Book::new(); b.check(); }`,
		"storage/src/lib.rs": rustDispatchPublicBook,
	})
	addRustDispatchManifest(t, g, "storage/Cargo.toml", "catalog")
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	ResolveRustScopeCalls(g)
	ResolveFactoryChains(g)
	for _, caller := range []string{"inline", "property"} {
		require.ElementsMatch(t, []string{root + "::Book.new", root + "::Book.check"}, callTargetsFromRust(g, root+"::"+caller), caller)
	}
	require.Equal(t, []string{root + "::Book.check"}, callTargetsFromRust(g, root+"::inline_typed"))
	require.ElementsMatch(t, []string{model + "::Book.new", model + "::Book.check"}, callTargetsFromRust(g, reader+"::sibling"))
	require.Equal(t, []string{model + "::Book.check"}, callTargetsFromRust(g, reader+"::typed"))
	require.ElementsMatch(t, []string{"demo/src/other.rs::Book.new", "demo/src/other.rs::Book.check"},
		callTargetsFromRust(g, "demo/src/named.rs::named"))
	for _, caller := range []string{
		root + "::no_import", root + "::local_conflict", root + "::alias_conflict", root + "::library_conflict",
		"demo/src/shadow.rs::shadowed", "demo/src/ambiguous.rs::ambiguous",
	} {
		require.ElementsMatch(t, []string{"unresolved::new", "unresolved::*.check"}, callTargetsFromRust(g, caller), caller)
	}
}

func TestRustDispatchScopedSaveLibraryGlob(t *testing.T) {
	const file = "crates/app/src/lib.rs"
	selection, err := NewFrameworkSynthesizerSelection([]string{SynthRustScope})
	require.NoError(t, err)
	for _, mode := range []string{"full", "save"} {
		t.Run(mode, func(t *testing.T) {
			g := buildRustGraph(t, map[string]string{file: rustDispatchPublicBook + `
mod competing {
    use super::*;
    use catalog::*;
    fn conflict(b: &Book) { b.check(); }
}
mod external {
    use proptest::prelude::*;
    use super::*;
    fn property(b: &Book) { b.check(); }
}`})
			// Only the sibling's manifest names catalog; it is not part of the save.
			addRustDispatchManifest(t, g, "crates/storage/Cargo.toml", "catalog")
			g.AddNode(frameworkTestNode("other", "other/Cargo.toml", "other/Cargo.toml", graph.KindFile,
				"Cargo.toml", "toml", map[string]any{"cargo_library_name": "proptest"}))
			New(g).ResolveAll()
			NewCrossRepo(g).ResolveAll()
			if mode == "save" {
				store := &frameworkScopeTrapStore{Store: g}
				RunFrameworkSynthesizersScopedForFilesWithSelection(store, nil, []string{file}, false, selection)
				requireNoFrameworkGlobalScans(t, store)
			} else {
				RunFrameworkSynthesizersWithSelection(g, selection)
			}
			require.Equal(t, []string{"unresolved::*.check"}, callTargetsFromRust(g, file+"::conflict"))
			require.Equal(t, []string{file + "::Book.check"}, callTargetsFromRust(g, file+"::property"))
		})
	}
}

func TestRustDispatchPublicRootReexport(t *testing.T) {
	const caller = "crates/consumer/src/lib.rs"
	const model = "crates/catalog/src/model.rs"
	for _, tc := range []struct {
		visibility string
		want       bool
	}{
		{"pub", true}, {"pub(crate)", false}, {"", false},
	} {
		g := buildRustGraph(t, map[string]string{
			caller: `mod tests {
    use catalog_api::Book;
    fn open() { Book::new().check(); }
}`,
			"crates/catalog/src/lib.rs":       "mod model; mod unrelated; " + tc.visibility + " use crate::{model::{Book}};",
			model:                             rustDispatchPublicBook,
			"crates/catalog/src/unrelated.rs": rustDispatchPublicBook,
		})
		addRustDispatchManifest(t, g, "crates/catalog/Cargo.toml", "catalog-api")
		New(g).ResolveAll()
		NewCrossRepo(g).ResolveAll()
		ResolveRustScopeCalls(g)
		got := callTargetsFromRust(g, caller+"::open")
		if tc.want {
			require.ElementsMatch(t, []string{model + "::Book.new", model + "::Book.check"}, got)
		} else {
			require.ElementsMatch(t, []string{"unresolved::new", "unresolved::*.check"}, got)
		}
	}
}

func TestRustDispatchQualifiedWithoutManifest(t *testing.T) {
	const app = "crates/app/src/lib.rs"
	g := buildRustGraph(t, map[string]string{
		app: `mod model;
fn local() { crate::model::Book::new().check(); }
fn foreign() { catalog::model::Book::new().check(); }`,
		"crates/app/src/model.rs":     rustDispatchPublicBook,
		"crates/catalog/src/model.rs": rustDispatchPublicBook,
	})
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	ResolveRustScopeCalls(g)
	ResolveFactoryChains(g)
	require.ElementsMatch(t, []string{"crates/app/src/model.rs::Book.new", "crates/app/src/model.rs::Book.check"},
		callTargetsFromRust(g, app+"::local"))
	// A directory named catalog is not proof of the Cargo library name.
	require.ElementsMatch(t, []string{"unresolved::new", "unresolved::*.check"}, callTargetsFromRust(g, app+"::foreign"))
}

func addRustDispatchManifest(t *testing.T, g graph.Store, file, name string) {
	t.Helper()
	manifest, err := languages.NewTOMLExtractor().Extract(file, []byte("[package]\nname = \""+name+"\"\n"))
	require.NoError(t, err)
	addRustExtraction(g, manifest)
}

func TestRustDispatchCargoOwners(t *testing.T) {
	const app = "crates/app/src/lib.rs"
	const library = "crates/storage/src/lib.rs"
	g := buildRustGraph(t, map[string]string{
		app: `use catalog::Book as Imported;
struct Book;
impl Book {
    fn for_approval(&self) {}
    fn local(&self) { self.for_approval(); }
}
fn typed(item: &Book) { item.for_approval(); }
fn associated(item: &Book) { Book::for_approval(item); }
fn imported(item: &Imported) { item.for_approval(); }
fn explicit(item: &catalog::Book) { item.for_approval(); }
fn absent(item: &Book) { item.other(); }
fn missing() { crate::absent::Book::other(); }
fn foreign() { elsewhere::Book::for_approval(); }
fn qualified() { catalog::Book::make().for_approval(); }`,
		library: `pub struct Book;
impl Book {
    pub fn make() -> Self { Self }
    pub fn for_approval(&self) {}
    pub fn other(&self) {}
}`,
		"crates/decoy/src/lib.rs": `pub struct Book;
impl Book { pub fn for_approval(&self) {} }`,
	})
	addRustDispatchManifest(t, g, "crates/storage/Cargo.toml", "catalog")
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, caller := range []string{"typed", "Book.local", "associated"} {
		require.Equal(t, []string{app + "::Book.for_approval"}, callTargetsFromRust(g, app+"::"+caller), caller)
	}
	for _, caller := range []string{"imported", "explicit", "qualified"} {
		targets := callTargetsFromRust(g, app+"::"+caller)
		require.Contains(t, targets, library+"::Book.for_approval", caller)
		require.NotContains(t, targets, app+"::Book.for_approval", caller)
	}
	for _, caller := range []string{"absent", "missing", "foreign"} {
		targets := callTargetsFromRust(g, app+"::"+caller)
		require.Len(t, targets, 1, caller)
		require.True(t, graph.IsUnresolvedTarget(targets[0]), "%s: %v", caller, targets)
	}
}

// Both annotations prove their receiver even when another type has the same
// method. An untyped closure parameter must still shadow an outer typed one.
func TestRustScope_SelfAndClosureParameterReceivers(t *testing.T) {
	const file = "app/src/lib.rs"
	g := buildRustGraph(t, map[string]string{file: `
struct Rect { field: Other }
struct Other;

impl Rect {
    fn right(&self) {}
    fn len(&self) -> usize { 0 }
    fn by_self(other: Self) { other.right(); }
    fn by_ref(other: &Self) { other.right(); }
    fn by_closure() { let _f = |other: &Self| { other.right(); }; }
}
impl Other {
    fn right(&self) {}
}
fn typed() {
    let _f = |other: &Rect| { other.right(); };
}
fn shadow(other: Other) {
    let _f = |other: &Rect| { other.right(); };
    other.right();
}
fn untyped(other: Other) {
    let _f = |other| { other.right(); };
}
fn destructured(other: Other) {
    // The type of the tuple does not prove the type of an individual binding.
    let _f = |(other,): (Rect,)| { other.right(); };
}
fn captured(other: Other) {
    let _f = |unrelated: Rect| { other.right(); };
}
trait DefaultRight {
    fn right(&self);
    fn by_trait(other: &Self) { other.right(); }
}
trait SliceRight { fn by_slice(other: &Self); fn total(other: &Self) -> usize; }
impl SliceRight for [Rect] {
    fn by_slice(other: &Self) { other.right(); }
    fn total(other: &Self) -> usize { other.len() }
}
impl Rect {
    fn outer() {
        fn nested() { let _f = |other: &Self| { other.right(); }; }
    }
}
fn struct_pattern(other: Other) {
    let _f = |Rect { field: other, .. }: Rect| { other.right(); };
}
fn typed_async() {
    let _f = async |other: &Rect| { other.right(); };
}
`})
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, caller := range []string{"Rect.by_self", "Rect.by_ref", "Rect.by_closure", "typed", "typed_async"} {
		t.Run(caller, func(t *testing.T) {
			require.Contains(t, callTargetsFromRust(g, file+"::"+caller), file+"::Rect.right")
			require.NotContains(t, callTargetsFromRust(g, file+"::"+caller), file+"::Other.right")
			for _, edge := range g.GetOutEdges(file + "::" + caller) {
				if edge.Kind == graph.EdgeCalls && edge.To == file+"::Rect.right" {
					require.Equal(t, graph.OriginASTResolved, edge.Origin)
				}
			}
		})
	}
	t.Run("shadow", func(t *testing.T) {
		targets := callTargetsFromRust(g, file+"::shadow")
		require.Contains(t, targets, file+"::Rect.right")
		require.Contains(t, targets, file+"::Other.right")
	})
	for _, caller := range []string{"untyped", "destructured", "DefaultRight.by_trait", "Rect.by_slice", "nested", "struct_pattern"} {
		t.Run(caller, func(t *testing.T) {
			targets := callTargetsFromRust(g, file+"::"+caller)
			require.Contains(t, targets, "unresolved::*.right")
			require.NotContains(t, targets, file+"::Other.right")
			require.NotContains(t, targets, file+"::Rect.right")
		})
	}
	t.Run("slice_len", func(t *testing.T) {
		targets := callTargetsFromRust(g, file+"::Rect.total")
		require.Contains(t, targets, "unresolved::*.len")
		require.NotContains(t, targets, file+"::Rect.len")
	})
	t.Run("captured", func(t *testing.T) {
		require.Contains(t, callTargetsFromRust(g, file+"::captured"), file+"::Other.right")
	})
}
