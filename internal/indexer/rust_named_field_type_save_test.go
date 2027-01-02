//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// The incoming leg is the only one that sees an unchanged consumer.
func TestRustQualifiedPendingTypesFollowDeclarationSaves(t *testing.T) {
	const (
		caller = "app/src/lib.rs"
		left   = "app/src/left.rs"
		right  = "app/src/right.rs"
	)
	for _, how := range []string{"together", "one by one", "while off"} {
		t.Run(how, func(t *testing.T) {
			files := unrelatedRustFiles()
			files[caller] = `mod left;
mod right;
pub fn pair() -> (crate::left::Row, crate::right::Row) { todo!() }
`
			files[left], files[right] = "// not yet declared\n", "// not yet declared\n"
			w := newStartWorkspace(t, files, languages.NewRustExtractor())
			links := func(g graph.Store, from string, kind graph.EdgeKind) []string {
				var bound []string
				for _, e := range g.GetOutEdges(from) {
					if e.Kind == kind && !graph.IsUnresolvedTarget(e.To) {
						bound = append(bound, e.To)
					}
				}
				return bound
			}
			checkParity := func() {
				t.Helper()
				fresh := newStartWorkspace(t, files, languages.NewRustExtractor())
				require.ElementsMatch(t, links(fresh.store, caller+"::pair", graph.EdgeReturns), links(w.store, caller+"::pair", graph.EdgeReturns))
			}
			require.Empty(t, links(w.store, caller+"::pair", graph.EdgeReturns))
			files = w.saveRustSteps(t, files, []map[string]string{{
				right: "pub struct Row;\n",
			}}, how)
			require.Equal(t, []string{right + "::Row"}, links(w.store, caller+"::pair", graph.EdgeReturns))
			checkParity()
			files = w.saveRustSteps(t, files, []map[string]string{{
				left: "pub struct Row;\n",
			}}, how)
			require.ElementsMatch(t, []string{left + "::Row", right + "::Row"}, links(w.store, caller+"::pair", graph.EdgeReturns))
			checkParity()
		})
	}
}

// A named field's written type can change on save while the field
// itself stays put: the field's EdgeTypedAs must follow the new
// qualifier to the other module's same-named type, exactly as a cold
// index of the saved tree would bind it.
func TestRustNamedFieldTypeFollowsQualifierOnSave(t *testing.T) {
	const caller = "app/src/lib.rs"
	const fieldID = caller + "::Statement.row"
	source := func(module string) string {
		return "mod left;\nmod right;\n" +
			"pub struct Statement { pub row: crate::" + module + "::Row }\n"
	}
	for _, how := range []string{"together", "while off"} {
		t.Run(how, func(t *testing.T) {
			files := unrelatedRustFiles()
			files["app/src/left.rs"] = "pub struct Row;\n"
			files["app/src/right.rs"] = "pub struct Row;\n"
			files[caller] = source("left")
			w := newStartWorkspace(t, files, languages.NewRustExtractor())

			target := func() string {
				for _, e := range w.store.GetOutEdges(fieldID) {
					if e.Kind == graph.EdgeTypedAs {
						return e.To
					}
				}
				return ""
			}
			require.Equal(t, "app/src/left.rs::Row", target(), "initial binding")

			files = w.saveRustSteps(t, files, []map[string]string{{caller: source("right")}}, how)
			require.Equal(t, "app/src/right.rs::Row", target(), "binding after qualifier save")

			w.saveRustSteps(t, files, []map[string]string{{caller: source("left")}}, how)
			require.Equal(t, "app/src/left.rs::Row", target(), "binding after saving back")
		})
	}
}

// Start with competing files, not a previously bound caller: no link to
// the file being removed can bring this consumer back into the save.
func TestRustModuleRemovalRebindsPendingFieldAndCall(t *testing.T) {
	const caller = "app/src/calls.rs"
	const model = "pub struct Row;\npub fn helper() {}\n"
	layouts := []string{"app/src/model.rs", "app/src/model/mod.rs"}
	for i, removed := range layouts {
		t.Run(removed, func(t *testing.T) {
			files := unrelatedRustFiles()
			files["app/src/lib.rs"] = "mod model;\nmod calls;\n"
			files[caller] = "use crate::model::{helper, Row};\npub struct Holder { pub row: Row }\npub fn call() { helper(); }\n"
			files[layouts[0]], files[layouts[1]] = model, model
			w := newStartWorkspace(t, files, languages.NewRustExtractor())
			target := func(from string, kind graph.EdgeKind) string {
				t.Helper()
				var targets []string
				for _, e := range w.store.GetOutEdges(caller + "::" + from) {
					if e.Kind == kind {
						targets = append(targets, e.To)
					}
				}
				require.Len(t, targets, 1)
				return targets[0]
			}
			require.True(t, graph.IsUnresolvedTarget(target("Holder.row", graph.EdgeTypedAs)))
			require.True(t, graph.IsUnresolvedTarget(target("call", graph.EdgeCalls)))
			w.saveRustSteps(t, files, []map[string]string{{removed: ""}}, "together")
			survivor := layouts[1-i]
			require.Equal(t, survivor+"::Row", target("Holder.row", graph.EdgeTypedAs))
			require.Equal(t, survivor+"::helper", target("call", graph.EdgeCalls))
		})
	}
}

// Replacing the import surface doesn't change the consumer or its target
// declarations. Both a bound and a pending type must follow the save.
func TestRustQualifiedTypeProviderSaveParity(t *testing.T) {
	const lib = "app/src/lib.rs"
	const manifest = "app/Cargo.toml"
	const consumer = "app/src/consumer.rs"
	const decls = "mod model;\nmod consumer;\n"
	const pkg = "[package]\nname = 'app'\nedition = '2021'\n[dependencies]\n"
	for _, tc := range []struct {
		name, changed, before, after, local, field, target string
	}{
		{"named", lib, decls + "pub use model::Row;\n", decls, "use crate::Row;\n", "Row", "app/src/model.rs::Row"},
		{"glob", lib, decls + "pub use model::*;\n", decls, "", "crate::Row", "app/src/model.rs::Row"},
		{"dependency rename", manifest, pkg + "old = { package='shared', path='shared' }\n", pkg + "new = { package='shared', path='shared' }\n", "", "old::Row", "app/shared/src/lib.rs::Row"},
	} {
		for _, how := range []string{"together", "while off"} {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				files := map[string]string{
					manifest:                pkg,
					lib:                     decls,
					consumer:                tc.local + "pub struct Holder { pub row: " + tc.field + " }\n",
					"app/src/model.rs":      "pub struct Row;\n",
					"app/shared/Cargo.toml": "[package]\nname='shared'\n",
					"app/shared/src/lib.rs": "pub struct Row;\n",
				}
				files[tc.changed] = tc.before
				build := func() *startWorkspace {
					return newStartWorkspace(t, files, languages.NewRustExtractor(), languages.NewTOMLExtractor())
				}
				w := build()
				targets := func(g graph.Store) []string {
					var out []string
					for _, e := range g.GetOutEdges(consumer + "::Holder.row") {
						if e.Kind == graph.EdgeTypedAs {
							out = append(out, e.To)
						}
					}
					return out
				}
				require.Equal(t, []string{tc.target}, targets(w.store))
				for _, body := range []string{tc.after, tc.before} {
					files = w.saveRustSteps(t, files, []map[string]string{{tc.changed: body}}, how)
					got := targets(w.store)
					require.Equal(t, targets(build().store), got, "save must match a fresh index")
					if body == tc.after {
						require.Len(t, got, 1)
						require.True(t, graph.IsUnresolvedTarget(got[0]), "removed path still binds: %s", got[0])
					} else {
						require.Equal(t, []string{tc.target}, got)
					}
				}
			})
		}
	}
}
