package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustMacroSelectorNeverGuessesAnOpaqueReceiver(t *testing.T) {
	const file = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{file: `pub struct ListOptions;
impl ListOptions { pub fn all(&self) -> bool { true } }
pub struct Wrapper { pub values: std::vec::IntoIter<u8> }
#[allow(dead_code)]
fn checks_iterator(values: Vec<u8>, options: &ListOptions, mut wrapped: Wrapper) {
    assert!(values.iter().all(|v| *v > 0));
    assert!(options.all());
    assert!(wrapped.values.all(|v| v > 0));
}`})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	fn := requireRustNode(t, g, "checks_iterator", file, graph.KindFunction)
	out := g.GetOutEdges(fn.ID)
	for _, tc := range []struct {
		line     int
		resolved bool
	}{{6, false}, {7, true}, {8, false}} {
		var all *graph.Edge
		for _, edge := range out {
			if edge.Kind == graph.EdgeCalls && edge.Line == tc.line && (edge.To == file+"::ListOptions.all" || graph.IsUnresolvedTarget(edge.To) && graph.UnresolvedName(edge.To) == graph.RustOpaqueMacroSelectorPrefix+"all") {
				require.Nil(t, all)
				all = edge
			}
		}
		require.NotNil(t, all, "keep the source call even when the owner is unknown on line %d", tc.line)
		require.Equal(t, tc.resolved, all.To == file+"::ListOptions.all", "proven receiver on line %d", tc.line)
	}
}
