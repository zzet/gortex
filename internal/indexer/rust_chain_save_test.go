//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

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
