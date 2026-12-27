//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func mountMethodSave(t *testing.T, idx *Indexer, dir, file, body string) {
	t.Helper()
	writeWorkspaceFile(t, dir, file, body)
	require.NoError(t, idx.IndexFile(filepath.Join(dir, file)))
}

// A default trait method has no concrete impl method to find: mount
// binds the trait declaration only on exact implements evidence for
// the owner — fresh and after a library save. A type that does not
// implement the trait is proven absent, so its guessed link drops.
func TestRustMountMethodDefaultTraitMethodKept(t *testing.T) {
	const lib = `pub trait Decide { fn decide(&self) -> bool { true } }
pub struct Book;
pub struct Plain;
impl Decide for Book {}`
	dir := t.TempDir()
	idx := newRustMountIndexer(t, dir, map[string]string{
		"app/Cargo.toml": "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs": lib,
		"app/tests/common/mod.rs": `use app::{Book, Decide, Plain};
pub fn scenario() { let b = Book; b.decide(); }
pub fn plain(p: &Plain) { p.decide(); }`,
		"app/tests/profile.rs": "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() {}",
	})
	g := idx.graph
	const traitMethod = "app/src/lib.rs::Decide.decide"
	require.Contains(t, mountEvidenceCalls(t, g, "app/tests/common/mod.rs::scenario"), traitMethod)
	require.NotContains(t, mountEvidenceCalls(t, g, "app/tests/common/mod.rs::plain"), traitMethod)

	mountMethodSave(t, idx, dir, "app/src/lib.rs", "// library\n"+lib)
	require.Contains(t, mountEvidenceCalls(t, g, "app/tests/common/mod.rs::scenario"), traitMethod)
	require.NotContains(t, mountEvidenceCalls(t, g, "app/tests/common/mod.rs::plain"), traitMethod)
}

// The impl file has no Book node and its empty body emits no concrete
// method. The imported owner, not a homonym, receives the default.
func TestRustMountSplitTraitDefault(t *testing.T) {
	const impl = "app/src/decisions.rs"
	const fixture = "app/tests/common/mod.rs"
	const target = "app/src/lib.rs::Decide.decide"
	const imports = "use crate::{Book, Decide, Other};\n"
	dir := t.TempDir()
	idx := newRustMountIndexer(t, dir, map[string]string{
		"app/Cargo.toml": rustMountParityManifest,
		"app/src/lib.rs": `pub trait Decide { fn decide(&self) -> bool { true } }
pub struct Book;
pub struct Other;
pub mod decoy;
mod decisions;`,
		"app/src/decoy.rs": "pub struct Book;",
		impl:               imports + "impl Decide for Book {}",
		fixture: `use app::{Book, Decide, Other};
use app::decoy::Book as Decoy;
pub fn typed(b: &Book) { b.decide(); }
pub fn unit() { let b = Book; b.decide(); }
pub fn other(b: &Other) { b.decide(); }
pub fn wrong(b: &Decoy) { b.decide(); }`,
		"app/tests/profile.rs":  "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() {}",
		"app/tests/ordinary.rs": "use app::{Book, Decide};\nfn probe(b: &Book) { b.decide(); }",
	})
	check := func(book, other bool) {
		t.Helper()
		for caller, want := range map[string]bool{
			fixture + "::typed": book, fixture + "::other": other, fixture + "::wrong": false,
			"app/tests/ordinary.rs::probe": book,
		} {
			calls := mountEvidenceCalls(t, idx.graph, caller)
			if want {
				require.Contains(t, calls, target, caller)
			} else {
				require.NotContains(t, calls, target, caller)
			}
		}
	}
	check(true, false)
	require.Contains(t, mountEvidenceCalls(t, idx.graph, fixture+"::unit"), target)
	mountMethodSave(t, idx, dir, impl, imports+"impl Decide for Other {} impl Decide for Book {}")
	check(true, true)
	mountMethodSave(t, idx, dir, impl, "impl crate::Decide for crate::Other {}")
	check(false, true)
	mountMethodSave(t, idx, dir, impl, imports+"impl Decide for Book {}")
	check(true, false)
}

// Adjacent supertrait shape: the default method is declared on the
// supertrait, and the owner implements both traits.
func TestRustMountMethodSupertraitDefaultKept(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml": "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs": `pub trait Base { fn act(&self) -> bool { true } }
pub trait Sub: Base {}
pub struct Book;
impl Base for Book {}
impl Sub for Book {}`,
		"app/tests/common/mod.rs": "use app::{Base, Book, Sub};\npub fn scenario() { let b = Book; b.act(); }",
		"app/tests/profile.rs":    "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() {}",
	})
	require.Contains(t, mountEvidenceCalls(t, g, "app/tests/common/mod.rs::scenario"),
		"app/src/lib.rs::Base.act")
}

// Re-exported owner: the impl imports the type through a re-exporting
// module (crate::model::Book, model re-exports book::Book); that
// exact chain resolves the impl, while decoy impls importing
// model::decoy::Book or decoy::book::Book (same basename, different
// module) are never attached.
func TestRustMountMethodReexportedOwnerProven(t *testing.T) {
	const decide = "use crate::model::Book;\nimpl Book { pub fn decide(&self) {} }"
	dir := t.TempDir()
	idx := newRustMountIndexer(t, dir, map[string]string{
		"app/Cargo.toml":          "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":          "mod model; mod decide; mod decoy_impl; mod decoy; mod decoy_impl2; pub use model::Book;",
		"app/src/model/mod.rs":    "pub mod book; pub mod decoy; pub use book::Book;",
		"app/src/model/book.rs":   "pub struct Book;",
		"app/src/model/decoy.rs":  "pub struct Book;",
		"app/src/decide.rs":       decide,
		"app/src/decoy_impl.rs":   "use crate::model::decoy::Book;\nimpl Book { pub fn decide(&self) {} }",
		"app/src/decoy/mod.rs":    "pub mod book; pub use book::Book;",
		"app/src/decoy/book.rs":   "pub struct Book;",
		"app/src/decoy_impl2.rs":  "use crate::decoy::book::Book;\nimpl Book { pub fn decide(&self) {} }",
		"app/tests/common/mod.rs": "use app::Book;\npub fn scenario(b: &Book) { b.decide(); }",
		"app/tests/profile.rs":    "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() {}",
	})
	g := idx.graph
	const scenario = "app/tests/common/mod.rs::scenario"
	const impl = "app/src/decide.rs::Book.decide"
	require.Contains(t, mountEvidenceCalls(t, g, scenario), impl)
	require.NotContains(t, mountEvidenceCalls(t, g, scenario), "app/src/decoy_impl.rs::Book.decide")
	require.NotContains(t, mountEvidenceCalls(t, g, scenario), "app/src/decoy_impl2.rs::Book.decide")

	mountMethodSave(t, idx, dir, "app/src/decide.rs", "// impl\n"+decide)
	require.Contains(t, mountEvidenceCalls(t, g, scenario), impl)
	require.NotContains(t, mountEvidenceCalls(t, g, scenario), "app/src/decoy_impl.rs::Book.decide")
	require.NotContains(t, mountEvidenceCalls(t, g, scenario), "app/src/decoy_impl2.rs::Book.decide")
}

// A concrete method must win even if an empty impl provides a default
// under the same name elsewhere in the crate.
func TestRustMountSplitTraitPrefersInherent(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":          rustMountParityManifest,
		"app/src/lib.rs":          "pub trait Decide { fn decide(&self) {} }\npub struct Book;\nmod traits; mod specific;",
		"app/src/traits.rs":       "use crate::{Book, Decide};\nimpl Decide for Book {}",
		"app/src/specific.rs":     "use crate::Book;\nimpl Book { pub fn decide(&self) {} }",
		"app/tests/profile.rs":    "#[path = \"common/mod.rs\"] mod common;",
		"app/tests/common/mod.rs": "use app::{Book, Decide};\npub fn probe(b: &Book) { b.decide(); }",
	})
	require.Equal(t, []string{"app/src/specific.rs::Book.decide"}, mountEvidenceCalls(t, g, "app/tests/common/mod.rs::probe"))
}
