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
#[derive(crate::left::Mark)]
pub struct Item;
pub fn pair() -> (crate::left::Row, crate::right::Row) { todo!() }
`
			files[left], files[right] = "// not yet declared\n", "// not yet declared\n"
			w := newStartWorkspace(t, files, languages.NewRustExtractor())
			links := func(from string, kind graph.EdgeKind) []string {
				var bound []string
				for _, e := range w.store.GetOutEdges(from) {
					if e.Kind == kind && !graph.IsUnresolvedTarget(e.To) {
						bound = append(bound, e.To)
					}
				}
				return bound
			}
			require.Empty(t, links(caller+"::pair", graph.EdgeReturns))
			require.Empty(t, links(caller+"::Item", graph.EdgeImplements))
			files = w.saveRustSteps(t, files, []map[string]string{{
				right: "pub trait Mark {}\npub struct Row;\n",
			}}, how)
			require.Equal(t, []string{right + "::Row"}, links(caller+"::pair", graph.EdgeReturns))
			require.Empty(t, links(caller+"::Item", graph.EdgeImplements))
			w.saveRustSteps(t, files, []map[string]string{{
				left: "pub trait Mark {}\npub struct Row;\n",
			}}, how)
			require.ElementsMatch(t, []string{left + "::Row", right + "::Row"}, links(caller+"::pair", graph.EdgeReturns))
			require.Equal(t, []string{left + "::Mark"}, links(caller+"::Item", graph.EdgeImplements))
		})
	}
}

func TestRustQualifiedPendingDeriveThroughMount(t *testing.T) {
	const caller = "app/src/lib.rs"
	const provider = "app/src/real.rs"
	for _, prefix := range []string{"self", "crate"} {
		t.Run(prefix, func(t *testing.T) {
			files := unrelatedRustFiles()
			files[caller] = `#[path = "real.rs"] mod traits;
#[derive(` + prefix + `::traits::Mark)]
pub struct Item;
`
			files[provider] = "// the trait is added later\n"
			w := newStartWorkspace(t, files, languages.NewRustExtractor())
			w.saveRustSteps(t, files, []map[string]string{{provider: "pub trait Mark {}\n"}}, "together")
			require.NotNil(t, findEdge(w.store, graph.EdgeImplements, caller+"::Item", provider+"::Mark"))
			require.NotNil(t, findEdge(w.store, graph.EdgeReferences, caller, provider+"::Mark"))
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

			files = w.saveRustSteps(t, files, []map[string]string{{caller: source("left")}}, how)
			require.Equal(t, "app/src/left.rs::Row", target(), "binding after saving back")
		})
	}
}
