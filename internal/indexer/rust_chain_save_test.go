//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func checkRustMacroSize(t *testing.T, ws *startWorkspace, receiver, want string) {
	t.Helper()
	var got []string
	for _, e := range ws.store.GetOutEdges("app/src/lib.rs::check") {
		if e.Kind == graph.EdgeCalls && e.Meta["rust_recv_expr"] == receiver {
			require.False(t, graph.HasRestubProvenance(e))
			if graph.IsUnresolvedTarget(want) {
				require.NotContains(t, e.Meta, "rust_resolution")
			}
			got = append(got, e.To)
		}
	}
	require.Equal(t, []string{want}, got)
}

func TestRustMacroChainOnSave(t *testing.T) {
	const caller = "app/src/lib.rs"
	const model = "app/src/model.rs"
	const types = `pub struct Source;
impl Source { pub fn %s(&self) -> Item { Item } }
pub struct Item;
impl Item { pub fn %s(&self) -> u32 { 1 } }
`
	for _, how := range []string{"together", "while off"} {
		t.Run(how, func(t *testing.T) {
			files := unrelatedRustFiles()
			files[caller] = `mod model;
use crate::model::Source;
fn check(x: &Source) { assert_eq!(x.first().size(), 1); }
`
			files[model] = fmt.Sprintf(types, "first", "size")
			w := newStartWorkspace(t, files, languages.NewRustExtractor())
			const linked = model + "::Item.size"
			const open = graph.UnresolvedMarker + graph.RustOpaqueMacroSelectorPrefix + "size"
			checkRustMacroSize(t, w, "x.first", linked)
			for _, step := range []struct{ first, size, want string }{
				{"renamed", "size", open},
				{"first", "size", linked},
				{"first", "other", open},
				{"first", "size", linked},
			} {
				files = w.saveRustSteps(t, files, []map[string]string{{model: fmt.Sprintf(types, step.first, step.size)}}, how)
				checkRustMacroSize(t, newStartWorkspace(t, files, languages.NewRustExtractor()), "x.first", step.want)
				checkRustMacroSize(t, w, "x.first", step.want)
			}
		})
	}
}

func TestRustMacroChainSeparateFilesOnSave(t *testing.T) {
	const caller = "app/src/lib.rs"
	const source = "app/src/source.rs"
	const item = "app/src/item.rs"
	const first = `use crate::item::{Item, Other};
pub struct Source;
impl Source { pub fn %s(&self) -> %s { todo!() } }
`
	const linked = item + "::Item.size"
	const open = graph.UnresolvedMarker + graph.RustOpaqueMacroSelectorPrefix + "size"
	for _, tc := range []struct{ receiver, call, result, other string }{
		{"x.first", "x.first()", "Item", "Other"},
		{"x.first?", "x.first()?", "Option<Item>", "Option<Other>"},
	} {
		for _, how := range []string{"together", "while off"} {
			t.Run(tc.receiver+"/"+how, func(t *testing.T) {
				files := unrelatedRustFiles()
				files[caller] = fmt.Sprintf(`mod source;
mod item;
use crate::source::Source;
fn check(x: &Source) -> Option<()> { assert_eq!(%s.size(), 1); Some(()) }
`, tc.call)
				files[source] = fmt.Sprintf(first, "first", tc.result)
				files[item] = `pub struct Item;
impl Item { pub fn size(&self) -> u32 { 1 } }
pub struct Other;
impl Other { pub fn size(&self) -> u32 { 2 } }
`
				w := newStartWorkspace(t, files, languages.NewRustExtractor())
				checkRustMacroSize(t, w, tc.receiver, linked)
				for _, step := range []struct{ name, result, want string }{
					{"first", tc.other, item + "::Other.size"},
					{"first", tc.result, linked},
					{"renamed", tc.result, open},
					{"first", tc.result, linked},
				} {
					edit := map[string]string{source: fmt.Sprintf(first, step.name, step.result)}
					files = w.saveRustSteps(t, files, []map[string]string{edit}, how)
					fresh := newStartWorkspace(t, files, languages.NewRustExtractor())
					checkRustMacroSize(t, fresh, tc.receiver, step.want)
					checkRustMacroSize(t, w, tc.receiver, step.want)
				}
			})
		}
	}
}

// A binding's type can change while the caller, line and entire chain stay put.
// A use-only edit can even leave the type's spelling unchanged.
func TestRustChainFollowsReceiverOnSave(t *testing.T) {
	const caller = "app/src/lib.rs"
	const model = `pub struct %[1]s;
impl %[1]s { pub fn foo(&self) -> %[2]s { %[2]s } }
pub struct %[2]s;
impl %[2]s { pub fn bar(&self) {} }
`
	for _, how := range []string{"together", "while off"} {
		for _, alias := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/alias=%t", how, alias), func(t *testing.T) {
				files := unrelatedRustFiles()
				files["app/src/left.rs"] = fmt.Sprintf(model, "A", "First")
				files["app/src/right.rs"] = fmt.Sprintf(model, "B", "Second")
				source := func(typ, module string) string {
					imports := "use crate::left::A; use crate::right::B;"
					if alias {
						imports = fmt.Sprintf("use crate::%s::%s as Source;", module, typ)
						typ = "Source"
					}
					return fmt.Sprintf("mod left; mod right;\n%s\nfn call() { let x: %s = obtain(); x.foo().bar(); }\n", imports, typ)
				}
				files[caller] = source("A", "left")
				w := newStartWorkspace(t, files, languages.NewRustExtractor())
				check := func(module, typ, product string) {
					t.Helper()
					var got []string
					for _, e := range w.store.GetOutEdges(caller + "::call") {
						if e.Kind == graph.EdgeCalls && graph.UnresolvedName(e.To) != "obtain" {
							got = append(got, e.To)
						}
					}
					path := "app/src/" + module + ".rs::"
					require.ElementsMatch(t, []string{path + typ + ".foo", path + product + ".bar"}, got)
				}
				check("left", "A", "First")
				for _, step := range []struct{ module, typ, product string }{{"right", "B", "Second"}, {"left", "A", "First"}} {
					files = w.saveRustSteps(t, files, []map[string]string{{caller: source(step.typ, step.module)}}, how)
					check(step.module, step.typ, step.product)
				}
			})
		}
	}
}
