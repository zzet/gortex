package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// rustExamplePackage stamps a [package] node for dir the way the TOML
// extractor does, plus the manifest file node the library-name lookups read.
func rustExamplePackage(g graph.Store, dir, library string, meta map[string]any) {
	m := map[string]any{"cargo_package_name": library, "cargo_library_name": library}
	for k, v := range meta {
		m[k] = v
	}
	g.AddNode(&graph.Node{
		ID: dir + "/Cargo.toml::[package]", Kind: graph.KindType, Name: "[package]",
		FilePath: dir + "/Cargo.toml", Language: "toml", Meta: m,
	})
	g.AddNode(&graph.Node{
		ID: dir + "/Cargo.toml", Kind: graph.KindFile, Name: "Cargo.toml",
		FilePath: dir + "/Cargo.toml", Language: "toml",
		Meta: map[string]any{"cargo_library_name": library},
	})
}

func rustCallTarget(t *testing.T, g graph.Store, from string) string {
	t.Helper()
	var found string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls && e.Meta["rust_macro"] == nil {
			require.Empty(t, found, "one non-macro call from %s", from)
			found = e.To
		}
	}
	require.NotEmpty(t, found, "a call from %s", from)
	return found
}

func TestRustConventionalExampleRoot(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"crates/app/examples/foo.rs", "crates/app/examples/foo"},
		{"crates/app/examples/foo/main.rs", "crates/app/examples/foo"},
		{"crates/app/examples/foo/bar.rs", "crates/app/examples/foo"},
		{"crates/app/examples/foo/bar/baz.rs", "crates/app/examples/foo"},
		{"examples/foo.rs", "examples/foo"},
		{"crates/app/src/examples/foo.rs", ""},
		{"src/examples/foo.rs", ""},
		{"crates/app/src/lib.rs", ""},
		{"crates/app/tests/foo.rs", ""},
		{"crates/app/examples", ""},
	} {
		require.Equal(t, tc.want, rustConventionalExampleRoot(tc.file), tc.file)
	}
}

// A bare call binds by name only inside its own Cargo target: the library
// and an integration test cannot reach an example-only helper, while the
// example itself reaches its helper and its package's library.
func TestRustExampleBareCallsStayInTarget(t *testing.T) {
	files := map[string]string{
		"crates/app/src/lib.rs":       "pub fn start() {}\nfn caller() { helper(); }",
		"crates/app/examples/demo.rs": "use app::start;\nfn helper() {}\nfn main() { helper(); start(); }",
		"crates/app/tests/check.rs":   "fn check() { helper(); }",
	}
	for _, mode := range []string{"whole index", "calling file"} {
		t.Run(mode, func(t *testing.T) {
			g := buildRustGraph(t, files)
			rustExamplePackage(g, "crates/app", "app", nil)
			if mode == "whole index" {
				New(g).ResolveAll()
			} else {
				New(g).ResolveFilesAndIncoming([]string{"crates/app/src/lib.rs"})
			}
			ResolveRustScopeCalls(g)

			lib := rustCallTarget(t, g, "crates/app/src/lib.rs::caller")
			require.True(t, graph.IsUnresolvedTarget(lib), "library bound to %s", lib)
			if mode != "whole index" {
				return // only the saved calling file resolves in this mode
			}

			test := rustCallTarget(t, g, "crates/app/tests/check.rs::check")
			require.True(t, graph.IsUnresolvedTarget(test), "test bound to %s", test)

			demo := callTargetsFromRust(g, "crates/app/examples/demo.rs::main")
			require.Contains(t, demo, "crates/app/examples/demo.rs::helper")
			require.Contains(t, demo, "crates/app/src/lib.rs::start")
		})
	}
}

// Qualified path calls and associated-function calls resolve through the
// scope pass; an example-only function or method is not a candidate for
// the library, but the example target (root file plus the sibling module
// it mounts — a crate-root file's modules live beside it, not below a
// stem directory) keeps its own bindings.
func TestRustExamplePathCallsStayInTarget(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"crates/app/src/lib.rs":          "fn caller() { helpers::greet(); Widget::build(); }",
		"crates/app/examples/demo.rs":    "mod helpers;\nuse helpers::Widget;\nfn main() { helpers::greet(); Widget::build(); }",
		"crates/app/examples/helpers.rs": "pub fn greet() {}\npub struct Widget;\nimpl Widget { pub fn build() {} }",
	})
	rustExamplePackage(g, "crates/app", "app", nil)
	ResolveRustScopeCalls(g)

	lib := callTargetsFromRust(g, "crates/app/src/lib.rs::caller")
	for _, to := range lib {
		require.True(t, graph.IsUnresolvedTarget(to), "library path call bound to %s", to)
	}
	demo := callTargetsFromRust(g, "crates/app/examples/demo.rs::main")
	require.Contains(t, demo, "crates/app/examples/helpers.rs::greet")
	require.Contains(t, demo, "crates/app/examples/helpers.rs::Widget.build")
}

// A pub use in an example root re-exports nothing outside its target: the
// alias reaches the example's own call but not another example's.
func TestRustExampleAliasStaysInTarget(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"crates/app/examples/demo.rs":  "mod inner;\npub use inner::Gadget as Alias;\nfn main() { Alias::make(); }",
		"crates/app/examples/inner.rs": "pub struct Gadget;\nimpl Gadget { pub fn make() -> Gadget { Gadget } }",
		"crates/app/examples/other.rs": "fn main() { Alias::make(); }",
		"crates/app/src/lib.rs":        "fn caller() { Alias::make(); }",
	})
	rustExamplePackage(g, "crates/app", "app", nil)
	ResolveRustScopeCalls(g)

	demo := callTargetsFromRust(g, "crates/app/examples/demo.rs::main")
	require.Contains(t, demo, "crates/app/examples/inner.rs::Gadget.make")

	other := callTargetsFromRust(g, "crates/app/examples/other.rs::main")
	for _, to := range other {
		require.True(t, graph.IsUnresolvedTarget(to), "other example bound to %s", to)
	}
	lib := callTargetsFromRust(g, "crates/app/src/lib.rs::caller")
	for _, to := range lib {
		require.True(t, graph.IsUnresolvedTarget(to), "library bound to %s", to)
	}
}

// A private use alias and a private type alias in an example reach only
// the example itself. A cross-crate homonym (another crate's Gadget with
// the same method) still binds in its own crate: the example candidate is
// filtered before uniqueness, so it cannot suppress the valid binding.
func TestRustExampleAliasCrossCrateDecoy(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"crates/app/examples/demo.rs":  "mod inner;\nuse inner::Gadget as PrivateAlias;\ntype Alias = inner::Gadget;\nfn main() { PrivateAlias::make(); }",
		"crates/app/examples/inner.rs": "pub struct Gadget;\nimpl Gadget { pub fn make() -> Gadget { Gadget } }",
		"crates/app/examples/other.rs": "fn main() { PrivateAlias::make(); }",
		"crates/app/src/lib.rs":        "fn caller() { PrivateAlias::make(); Alias::make(); }",
		"crates/db/src/lib.rs":         "mod gadget;\npub use gadget::Gadget as Alias;\npub fn caller() { Alias::make(); }\npub fn caller2() { gadget::Gadget::make(); }",
		"crates/db/src/gadget.rs":      "pub struct Gadget;\nimpl Gadget { pub fn make() -> Gadget { Gadget } }",
	})
	rustExamplePackage(g, "crates/app", "app", nil)
	rustExamplePackage(g, "crates/db", "db", nil)
	ResolveRustScopeCalls(g)

	demo := callTargetsFromRust(g, "crates/app/examples/demo.rs::main")
	require.Contains(t, demo, "crates/app/examples/inner.rs::Gadget.make")

	other := callTargetsFromRust(g, "crates/app/examples/other.rs::main")
	for _, to := range other {
		require.True(t, graph.IsUnresolvedTarget(to), "other example bound to %s", to)
	}
	for _, to := range callTargetsFromRust(g, "crates/app/src/lib.rs::caller") {
		require.True(t, graph.IsUnresolvedTarget(to), "library bound to %s", to)
	}

	require.Equal(t, "crates/db/src/gadget.rs::Gadget.make",
		rustCallTarget(t, g, "crates/db/src/lib.rs::caller"))
	require.Equal(t, "crates/db/src/gadget.rs::Gadget.make",
		rustCallTarget(t, g, "crates/db/src/lib.rs::caller2"))
}

// A folder example's child modules are the same target as its main.rs,
// and a different folder example is not.
func TestRustExampleFolderChildModules(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"crates/app/examples/tour/main.rs":  "mod stop;\nfn main() { stop::halt(); }",
		"crates/app/examples/tour/stop.rs":  "pub fn halt() { point(); }\npub fn point() {}",
		"crates/app/examples/tour/guide.rs": "pub fn point() {}",
		"crates/app/examples/other/main.rs": "fn main() { halt(); }",
	})
	rustExamplePackage(g, "crates/app", "app", nil)
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)

	require.Equal(t, "crates/app/examples/tour/stop.rs::halt",
		rustCallTarget(t, g, "crates/app/examples/tour/main.rs::main"))

	other := rustCallTarget(t, g, "crates/app/examples/other/main.rs::main")
	require.True(t, graph.IsUnresolvedTarget(other), "other example bound to %s", other)
}

// autoexamples = false unmounts the conventional roots: the orphan file
// under examples/ is no target at all, and the library must not reach it
// by name (that phantom edge is the impact noise being removed). Its own
// internal call still binds, and a declared [[example]] root outside
// examples/ is still its own isolated target.
func TestRustExampleAutoDiscoveryDisabledAndDeclaredRoot(t *testing.T) {
	meta := map[string]any{
		"cargo_autoexamples":  false,
		"cargo_example_paths": []string{"tools/demo.rs"},
	}
	g := buildRustGraph(t, map[string]string{
		"crates/app/src/lib.rs":       "fn caller() { helper(); declared(); }",
		"crates/app/examples/demo.rs": "fn helper() {}\nfn main() { helper(); }",
		"crates/app/tools/demo.rs":    "fn declared() {}\nfn main() { declared(); }",
	})
	rustExamplePackage(g, "crates/app", "app", meta)
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)

	for _, to := range callTargetsFromRust(g, "crates/app/src/lib.rs::caller") {
		require.True(t, graph.IsUnresolvedTarget(to), "library bound to %s", to)
	}

	require.Equal(t, "crates/app/examples/demo.rs::helper",
		rustCallTarget(t, g, "crates/app/examples/demo.rs::main"))
	require.Equal(t, "crates/app/tools/demo.rs::declared",
		rustCallTarget(t, g, "crates/app/tools/demo.rs::main"))
}

// A foo.rs example root mounts sibling modules (examples/helpers.rs):
// that is its own target for binding, while another example reaching for
// the same sibling is not. Stem-directory children belong below non-root
// module files (tour/sub.rs -> tour/sub/extra.rs), never below a root.
func TestRustExampleSiblingModuleMount(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"crates/app/examples/foo.rs":            "mod helpers;\nfn main() { helpers::greet(); }",
		"crates/app/examples/helpers.rs":        "pub fn greet() {}",
		"crates/app/examples/bar.rs":            "fn main() { helpers::greet(); }",
		"crates/app/examples/tour/main.rs":      "mod sub;\nfn main() { sub::run(); }",
		"crates/app/examples/tour/sub.rs":       "mod extra;\npub fn run() { extra::guide(); }",
		"crates/app/examples/tour/sub/extra.rs": "pub fn guide() {}",
	})
	rustExamplePackage(g, "crates/app", "app", nil)
	ResolveRustScopeCalls(g)

	main := callTargetsFromRust(g, "crates/app/examples/foo.rs::main")
	require.Contains(t, main, "crates/app/examples/helpers.rs::greet")

	bar := rustCallTarget(t, g, "crates/app/examples/bar.rs::main")
	require.True(t, graph.IsUnresolvedTarget(bar), "other example bound to %s", bar)

	require.Equal(t, "crates/app/examples/tour/sub.rs::run",
		rustCallTarget(t, g, "crates/app/examples/tour/main.rs::main"))
	require.Equal(t, "crates/app/examples/tour/sub/extra.rs::guide",
		rustCallTarget(t, g, "crates/app/examples/tour/sub.rs::run"))
}

// A #[path]-mounted examples/ file is a proven module of the library even
// when the module name differs from the file stem: the literal, resolved
// relative to the declaring file, is the proof. Another crate's identical
// path call has no mount and does not bind.
func TestRustExamplePathMountedModule(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"crates/app/src/lib.rs":         "#[path = \"../examples/shared.rs\"]\nmod support;\nfn caller() { support::helper(); }",
		"crates/app/examples/shared.rs": "pub fn helper() {}",
		"crates/db/src/lib.rs":          "fn caller() { support::helper(); }",
	})
	rustExamplePackage(g, "crates/app", "app", nil)
	rustExamplePackage(g, "crates/db", "db", nil)
	ResolveRustScopeCalls(g)

	require.Equal(t, "crates/app/examples/shared.rs::helper",
		rustCallTarget(t, g, "crates/app/src/lib.rs::caller"))

	other := rustCallTarget(t, g, "crates/db/src/lib.rs::caller")
	require.True(t, graph.IsUnresolvedTarget(other), "other crate bound to %s", other)
}

// The module name is not evidence: a #[path] redirect to support.rs does
// not mount the same-stem shared.rs, however the module is named.
func TestRustExamplePathMountImpostor(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"crates/app/src/lib.rs":          "#[path = \"../examples/support.rs\"]\nmod shared;\nfn caller() { shared::real(); shared::impostor(); }",
		"crates/app/examples/support.rs": "pub fn real() {}",
		"crates/app/examples/shared.rs":  "pub fn impostor() {}",
	})
	rustExamplePackage(g, "crates/app", "app", nil)
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)

	targets := callTargetsFromRust(g, "crates/app/src/lib.rs::caller")
	require.Contains(t, targets, "crates/app/examples/support.rs::real")
	unresolved := 0
	for _, to := range targets {
		require.NotEqual(t, "crates/app/examples/shared.rs::impostor", to)
		if graph.IsUnresolvedTarget(to) {
			unresolved++
		}
	}
	require.Equal(t, 1, unresolved, "the impostor call stays open: %v", targets)
}

// The selected destination depends on a build flag. Neither the file
// name nor the name of the module is enough to prove a mount.
func TestRustExampleConditionalMount(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"crates/app/src/lib.rs": `#[cfg_attr(feature = "demo", path = "../examples/shared.rs")]
mod shared;
fn caller() { shared::helper(); }`,
		"crates/app/examples/shared.rs": "pub fn helper() {}",
	})
	rustExamplePackage(g, "crates/app", "app", nil)
	ResolveRustScopeCalls(g)
	to := rustCallTarget(t, g, "crates/app/src/lib.rs::caller")
	require.True(t, graph.IsUnresolvedTarget(to), "conditional module bound to %s", to)
}

// A function passed as a value binds cross-module through a proven mount:
// demo.rs mounts common.rs (`mod common;`), so `common::helper_cb` as a
// value reaches common's declaration. The same value from another example
// that does not mount common, or from the library, does not bind.
func TestRustExampleFnValueMountedModule(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"crates/app/examples/demo.rs":   "mod common;\nfn register(f: fn()) {}\nfn main() { register(common::helper_cb); }",
		"crates/app/examples/common.rs": "pub fn helper_cb() {}",
		"crates/app/examples/other.rs":  "fn register(f: fn()) {}\nfn main() { register(common::helper_cb); }",
		"crates/app/src/lib.rs":         "fn register(f: fn()) {}\nfn caller() { register(common::helper_cb); }",
	})
	rustExamplePackage(g, "crates/app", "app", nil)
	ResolveFnValueCallbacks(g)

	const target = "crates/app/examples/common.rs::helper_cb"
	require.NotNil(t, boundCallbackEdge(g, "crates/app/examples/demo.rs::main", target),
		"mounted fn-value must bind")
	require.Nil(t, boundCallbackEdge(g, "crates/app/examples/other.rs::main", target),
		"unmounted other example must not bind")
	require.Nil(t, boundCallbackEdge(g, "crates/app/src/lib.rs::caller", target),
		"library must not bind")
}

// A pub use in an example-mounted module is reachable re-export evidence
// under the mounting example: demo.rs mounts common.rs, whose pub use
// makes Alias name helper's Gadget, so demo's imported `Alias::make()`
// binds. The same spelling from another example, the library, or a test
// (none of which mount common) stays unresolved.
func TestRustExampleMountedReexport(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"crates/app/examples/demo.rs":   "mod common;\nmod helper;\nuse common::Alias;\nfn main() { Alias::make(); }",
		"crates/app/examples/common.rs": "pub use crate::helper::Gadget as Alias;",
		"crates/app/examples/helper.rs": "pub struct Gadget;\nimpl Gadget { pub fn make() -> Gadget { Gadget } }",
		"crates/app/examples/other.rs":  "fn main() { common::Alias::make(); }",
		"crates/app/src/lib.rs":         "fn caller() { common::Alias::make(); }",
		"crates/app/tests/check.rs":     "fn check() { common::Alias::make(); }",
	})
	rustExamplePackage(g, "crates/app", "app", nil)
	ResolveRustScopeCalls(g)

	demo := callTargetsFromRust(g, "crates/app/examples/demo.rs::main")
	require.Contains(t, demo, "crates/app/examples/helper.rs::Gadget.make")

	for _, from := range []string{
		"crates/app/examples/other.rs::main",
		"crates/app/src/lib.rs::caller",
		"crates/app/tests/check.rs::check",
	} {
		for _, to := range callTargetsFromRust(g, from) {
			require.True(t, graph.IsUnresolvedTarget(to), "%s bound to %s", from, to)
		}
	}
}

// src/examples/ is a library module tree, not an example target: a call
// reached through the library's own declared module tree still binds. (A
// bare name with no module or use evidence does not bind across files in
// Rust, so the fixture goes through the declared module, as real code
// must.)
func TestRustSrcExamplesIsNotAnExampleTarget(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"crates/app/src/lib.rs":             "mod examples;\nuse examples::widget::widget_helper;\nfn caller() { widget_helper(); }",
		"crates/app/src/examples/mod.rs":    "pub mod widget;",
		"crates/app/src/examples/widget.rs": "pub fn widget_helper() {}",
	})
	rustExamplePackage(g, "crates/app", "app", nil)
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)

	require.Equal(t, "crates/app/src/examples/widget.rs::widget_helper",
		rustCallTarget(t, g, "crates/app/src/lib.rs::caller"))
}
