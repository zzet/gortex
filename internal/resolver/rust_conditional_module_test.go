package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Two cfg-selected declarations of one module in a scope (one `mod imp;`
// per cfg_if branch, each with its own #[path]) give the name no single
// file: which one the build uses is undecidable here, so `imp::f()` stays
// open in either branch order — even when only one candidate file defines
// f. A single declaration, or a same-named module in an unrelated scope,
// still binds through its #[path].
func TestRustConditionalModulePathCallStaysOpen(t *testing.T) {
	const caller = "crates/app/src/lib.rs"
	const unixFile, windowsFile = "crates/app/src/unix.rs", "crates/app/src/windows.rs"
	const unixF, windowsF = unixFile + "::f", windowsFile + "::f"

	cfgIf := func(first, second string) string {
		return `
cfg_if! {
    if #[cfg(unix)] {
        #[path = "` + first + `"]
        mod imp;
    } else {
        #[path = "` + second + `"]
        mod imp;
    }
}
fn call() { imp::f(); }
`
	}
	cfgAttrs := func(first, second string) string {
		return `
#[cfg(unix)]
#[path = "` + first + `"]
mod imp;
#[cfg(not(unix))]
#[path = "` + second + `"]
mod imp;
fn call() { imp::f(); }
`
	}
	for _, tc := range []struct {
		name, source, unix, windows, want string
	}{
		{name: "cfg_if, unix branch first", source: cfgIf("unix.rs", "windows.rs"),
			unix: "pub fn f() {}", windows: "pub fn f() {}"},
		{name: "cfg_if, windows branch first", source: cfgIf("windows.rs", "unix.rs"),
			unix: "pub fn f() {}", windows: "pub fn f() {}"},
		{name: "cfg_if, only the unix file defines f", source: cfgIf("unix.rs", "windows.rs"),
			unix: "pub fn f() {}", windows: "pub fn g() {}"},
		{name: "cfg_if, only the windows file defines f", source: cfgIf("windows.rs", "unix.rs"),
			unix: "pub fn g() {}", windows: "pub fn f() {}"},
		{name: "cfg attributes, unix first", source: cfgAttrs("unix.rs", "windows.rs"),
			unix: "pub fn f() {}", windows: "pub fn f() {}"},
		{name: "cfg attributes, windows first", source: cfgAttrs("windows.rs", "unix.rs"),
			unix: "pub fn f() {}", windows: "pub fn f() {}"},
		{name: "identical path on both branches", source: `
#[cfg(test)]
#[path = "unix.rs"]
mod imp;
#[cfg(not(test))]
#[path = "unix.rs"]
mod imp;
fn call() { imp::f(); }
`, unix: "pub fn f() {}", windows: "pub fn f() {}", want: unixF},
		{name: "inline bodies on both branches", source: `
#[cfg(unix)]
mod imp {
    pub fn f() {}
}
#[cfg(not(unix))]
mod imp {}
fn call() { imp::f(); }
`, unix: "pub fn f() {}", windows: "pub fn f() {}"},
		{name: "one branch mount-blocked", source: `
#[path = "unix.rs"]
mod imp;
#[cfg_attr(feature = "x", path = "windows.rs")]
mod imp;
fn call() { imp::f(); }
`, unix: "pub fn f() {}", windows: "pub fn f() {}"},
		{name: "identical path, differing visibility binds", source: `
#[cfg(unix)]
#[path = "unix.rs"]
mod imp;
#[cfg(not(unix))]
#[path = "unix.rs"]
pub mod imp;
fn call() { imp::f(); }
`, unix: "pub fn f() {}", windows: "pub fn f() {}", want: unixF},
		{name: "single cfg_if branch", source: `
cfg_if! {
    if #[cfg(unix)] {
        #[path = "unix.rs"]
        mod imp;
    }
}
fn call() { imp::f(); }
`, unix: "pub fn f() {}", windows: "pub fn f() {}", want: unixF},
		{name: "single path module", source: `
#[path = "unix.rs"]
mod imp;
fn call() { imp::f(); }
`, unix: "pub fn f() {}", windows: "pub fn f() {}", want: unixF},
		{name: "same name in another scope", source: `
mod other {
    pub mod imp {
        pub fn f() {}
    }
}
#[path = "unix.rs"]
mod imp;
fn call() { imp::f(); }
`, unix: "pub fn f() {}", windows: "pub fn f() {}", want: unixF},
	} {
		for _, mode := range []string{"whole index", "calling file"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				g, _, _ := extractRustFixture(t, map[string]string{
					caller:      tc.source,
					unixFile:    tc.unix,
					windowsFile: tc.windows,
				})
				if mode == "whole index" {
					New(g).ResolveAll()
				} else {
					New(g).ResolveFilesAndIncoming([]string{caller})
				}
				ResolveRustScopeCalls(g)

				targets := callTargetsFromRust(g, caller+"::call")
				require.Len(t, targets, 1, "call targets %v", targets)
				if tc.want == "" {
					require.True(t, graph.IsUnresolvedTarget(targets[0]), "bound to %s", targets[0])
					require.NotEqual(t, unixF, targets[0])
					require.NotEqual(t, windowsF, targets[0])
					return
				}
				require.Equal(t, tc.want, targets[0])
			})
		}
	}
}

// A module declared inside a function body is local to that body. It must
// not compete with a module-scope declaration of the same name, in either
// order, and must not bind from outside the body.
func TestRustBlockLocalModuleDoesNotShadowRootModule(t *testing.T) {
	const caller = "crates/app/src/lib.rs"
	const impFile = "crates/app/src/imp.rs"
	for _, tc := range []struct {
		name, source, want string
	}{
		{name: "root declaration first", source: `
mod imp;
fn local() { mod imp {} }
fn call() { imp::f(); }
`, want: impFile + "::f"},
		{name: "block-local declaration first", source: `
fn local() { mod imp {} }
mod imp;
fn call() { imp::f(); }
`, want: impFile + "::f"},
		{name: "only a block-local declaration", source: `
fn local() {
    mod imp {
        pub fn f() {}
    }
}
fn call() { imp::f(); }
`},
	} {
		for _, mode := range []string{"whole index", "calling file"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				g, _, _ := extractRustFixture(t, map[string]string{
					caller:  tc.source,
					impFile: "pub fn f() {}",
				})
				if mode == "whole index" {
					New(g).ResolveAll()
				} else {
					New(g).ResolveFilesAndIncoming([]string{caller})
				}
				ResolveRustScopeCalls(g)

				targets := callTargetsFromRust(g, caller+"::call")
				require.Len(t, targets, 1, "call targets %v", targets)
				if tc.want == "" {
					require.True(t, graph.IsUnresolvedTarget(targets[0]), "bound to %s", targets[0])
					require.NotEqual(t, impFile+"::f", targets[0])
					return
				}
				require.Equal(t, tc.want, targets[0])
			})
		}
	}
}

// Declarations naming one file under different visibilities keep the
// narrower one: a caller inside the declaring module binds, a caller
// outside it does not, even though one branch spells pub(super).
func TestRustConditionalModuleRetainsNarrowerVisibility(t *testing.T) {
	const lib = "crates/app/src/lib.rs"

	t.Run("default file pair binds at the declaring file", func(t *testing.T) {
		const internal = "crates/app/src/internal.rs"
		g, _, _ := extractRustFixture(t, map[string]string{
			lib:      "#[cfg(feature = \"x\")]\npub mod internal;\n#[cfg(not(feature = \"x\"))]\nmod internal;\nfn call() { internal::f(); }\n",
			internal: "pub fn f() {}\n",
		})
		New(g).ResolveAll()
		ResolveRustScopeCalls(g)
		require.Equal(t, []string{internal + "::f"}, callTargetsFromRust(g, lib+"::call"))
	})

	t.Run("path pair retains narrower visibility", func(t *testing.T) {
		const internal = "crates/app/src/outer/internal.rs"
		decls := "#[cfg(feature = \"x\")]\n#[path = \"internal.rs\"]\npub(super) mod internal;\n#[cfg(not(feature = \"x\"))]\n#[path = \"internal.rs\"]\nmod internal;\n"
		g, _, _ := extractRustFixture(t, map[string]string{
			lib:      "mod outer {\n" + decls + "pub fn inside() { internal::f(); }\n}\nfn call() { outer::internal::f(); }\n",
			internal: "pub fn f() {}\n",
		})
		New(g).ResolveAll()
		ResolveRustScopeCalls(g)
		require.Equal(t, []string{internal + "::f"}, callTargetsFromRust(g, lib+"::inside"),
			"a caller inside the declaring module binds")
		targets := callTargetsFromRust(g, lib+"::call")
		require.Len(t, targets, 1)
		require.True(t, graph.IsUnresolvedTarget(targets[0]),
			"narrower (private) visibility retained, bound to %s", targets[0])
	})
}

// Inside a file mounted by only one of two competing declarations,
// crate:: still climbs to the crate root: the parent is the file that
// mounts this file, even though the name stays competing outward.
func TestRustConditionalModuleBranchParentPreserved(t *testing.T) {
	const lib = "crates/app/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		lib:                           "#[cfg(unix)]\nmod imp;\n#[cfg(windows)]\n#[path = \"windows.rs\"]\nmod imp;\nmod other;\nfn call() { imp::f(); }\n",
		"crates/app/src/imp.rs":       "pub mod child;\npub fn f() { crate::other::g(); }\npub fn sibling() { super::other::g(); }\n",
		"crates/app/src/imp/child.rs": "pub fn run() { crate::other::g(); }\n",
		"crates/app/src/windows.rs":   "pub fn f() {}\npub fn g() {}\n",
		"crates/app/src/other.rs":     "pub fn g() {}\n",
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)

	const gTarget = "crates/app/src/other.rs::g"
	require.Equal(t, []string{gTarget}, callTargetsFromRust(g, "crates/app/src/imp.rs::f"))
	require.Equal(t, []string{gTarget}, callTargetsFromRust(g, "crates/app/src/imp.rs::sibling"))
	require.Equal(t, []string{gTarget}, callTargetsFromRust(g, "crates/app/src/imp/child.rs::run"))
	outward := callTargetsFromRust(g, lib+"::call")
	require.Len(t, outward, 1)
	require.True(t, graph.IsUnresolvedTarget(outward[0]),
		"the competing name itself stays open outward, bound to %s", outward[0])
}

// A module declared in a function body binds calls from that same body,
// and no others.
func TestRustBlockLocalModuleBindsInsideOwnBody(t *testing.T) {
	const lib = "crates/app/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		lib: "fn run() {\n    mod h {\n        pub fn f() {}\n    }\n    h::f();\n}\nfn other() { h::f(); }\n",
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)

	require.Equal(t, []string{lib + "::f"}, callTargetsFromRust(g, lib+"::run"))
	outside := callTargetsFromRust(g, lib+"::other")
	require.Len(t, outside, 1)
	require.True(t, graph.IsUnresolvedTarget(outside[0]), "bound to %s", outside[0])
}
