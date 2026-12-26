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

// A default trait method has no concrete impl method to find: the
// mount lookup must answer unknown (owner implements the trait), not
// proven-absent, so the generic link to the trait declaration
// survives — fresh and after a library save. A type that does not
// implement the trait gets no such preservation.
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
pub fn plain() { let p = Plain; p.decide(); }`,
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
		"app/tests/common/mod.rs": "use app::Book;\npub fn scenario() { let b = Book; b.decide(); }",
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
