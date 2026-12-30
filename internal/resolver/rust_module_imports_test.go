package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zzet/gortex/internal/graph"
)

func rustUse(g graph.Store, from, usePath string) *graph.Edge {
	e := &graph.Edge{From: from, To: "unresolved::import::" + usePath, Kind: graph.EdgeImports}
	g.AddEdge(e)
	return e
}

func TestRustModuleImportThroughResolver(t *testing.T) {
	for _, tc := range []struct {
		caller, spec, want string
	}{
		{"src/lib.rs", "crate/b/part", "src/b.rs"},
		{"src/bin/tool/sub.rs", "crate/b/part", "src/bin/tool/b.rs"},
		{"src/bin/tool/main.rs", "super/b/part", "external::super/b/part"},
		{"src/bin/other.rs", "crate/b/part", "src/bin/b.rs"},
		{"src/custom/main.rs", "super/b/part", "external::super/b/part"},
		{"src/custom/main.rs", "self/b/part", "src/custom/b.rs"},
		{"src/lib.rs", "crate/b as other", "src/b.rs"},
		{"src/lib.rs", "crate/b/{part, sub/name}", "src/b.rs"},
		{"src/lib.rs", "crate/{b, foo}", "external::crate/{b, foo}"},
		{"src/foo/bar.rs", "crate/foo/bar", "external::crate/foo/bar"},
		{"src/foo/mod.rs", "self/bar/item", "src/foo/bar.rs"},
		{"src/foo/mod.rs", "super/b/part", "src/b.rs"},
		{"src/foo.rs", "self/bar/item", "src/foo/bar.rs"},
		{"src/foo.rs", "super/b/part", "src/b.rs"},
		{"src/lib.rs", "super/b/part", "external::super/b/part"},
		{"src/lib.rs", "crate/missing/part", "external::crate/missing/part"},
		{"src/lib.rs", "crate/both/part", "external::crate/both/part"},
	} {
		t.Run(tc.caller+"/"+tc.spec, func(t *testing.T) {
			g := graph.New()
			seedFile(g, tc.caller, "rust")
			for _, id := range []string{
				"src/b.rs", "src/foo/bar.rs", "src/both.rs", "src/both/mod.rs", "part/decoy.rs",
				"src/bin/tool/main.rs", "src/bin/tool/b.rs", "src/bin/b.rs", "src/custom/b.rs",
			} {
				if id == tc.caller {
					continue
				}
				seedFile(g, id, "rust")
			}
			e := rustUse(g, tc.caller, tc.spec)
			New(g).ResolveAll()
			assert.Equal(t, tc.want, e.To)
		})
	}
}

// TestResolveRustModuleImports_CrateModFile pins `use crate::foo::bar;` binding
// to src/foo/mod.rs (the file defining the foo module that contains bar).
func TestResolveRustModuleImports_CrateModFile(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/lib.rs", "rust")
	seedFile(g, "src/foo/mod.rs", "rust")
	e := rustUse(g, "src/lib.rs", "crate/foo/bar")

	ResolveRustScopeCalls(g)

	assert.Equal(t, "src/foo/mod.rs", e.To)
	assert.Equal(t, graph.OriginASTResolved, e.Origin)
	assert.Equal(t, "rust_module", e.Meta["resolved_via"])
}

// TestResolveRustModuleImports_CrateFileModule pins binding to the `foo.rs`
// file form (not a mod.rs directory module).
func TestResolveRustModuleImports_CrateFileModule(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/lib.rs", "rust")
	seedFile(g, "src/utils.rs", "rust")
	e := rustUse(g, "src/lib.rs", "crate/utils/helper")

	ResolveRustScopeCalls(g)

	assert.Equal(t, "src/utils.rs", e.To)
}

// TestResolveRustModuleImports_SelfAnchor pins `use self::baz;` anchoring at the
// caller's own module directory.
func TestResolveRustModuleImports_SelfAnchor(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/foo/mod.rs", "rust")
	seedFile(g, "src/foo/baz.rs", "rust")
	e := rustUse(g, "src/foo/mod.rs", "self/baz")

	ResolveRustScopeCalls(g)

	assert.Equal(t, "src/foo/baz.rs", e.To)
}

// TestResolveRustModuleImports_SuperAnchor pins `use super::bar;` walking one
// module directory up from the caller.
func TestResolveRustModuleImports_SuperAnchor(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/foo/mod.rs", "rust")
	seedFile(g, "src/bar.rs", "rust")
	e := rustUse(g, "src/foo/mod.rs", "super/bar")

	ResolveRustScopeCalls(g)

	assert.Equal(t, "src/bar.rs", e.To)
}

// TestResolveRustModuleImports_AmbiguousRefused pins that a module present as
// both foo.rs and foo/mod.rs is refused.
func TestResolveRustModuleImports_AmbiguousRefused(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/lib.rs", "rust")
	seedFile(g, "src/foo.rs", "rust")
	seedFile(g, "src/foo/mod.rs", "rust")
	e := rustUse(g, "src/lib.rs", "crate/foo")

	ResolveRustScopeCalls(g)

	assert.Equal(t, "unresolved::import::crate/foo", e.To, "ambiguous foo.rs vs foo/mod.rs refused")
}

// TestResolveRustModuleImports_ExternalCrateUntouched pins that a non-anchored
// external crate path is left alone.
func TestResolveRustModuleImports_ExternalCrateUntouched(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/lib.rs", "rust")
	e := rustUse(g, "src/lib.rs", "serde/Serialize")

	ResolveRustScopeCalls(g)

	assert.Equal(t, "unresolved::import::serde/Serialize", e.To, "external crate path left alone")
}
