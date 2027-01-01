package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRustScope_WrittenConstAndStaticReceivers(t *testing.T) {
	const file = "app/src/lib.rs"
	g := buildRustGraph(t, map[string]string{file: `
struct Rect { width: u16 }
struct Other;
impl Rect { fn right(&self) -> u16 { self.width } }
impl Other { fn right(&self) -> u16 { 0 } }
const RECT: Rect = Rect { width: 10 };
static STATIC_RECT: Rect = Rect { width: 20 };
fn by_const() -> u16 { RECT.right() }
fn by_static() -> u16 { STATIC_RECT.right() }
`})
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, caller := range []string{"by_const", "by_static"} {
		id := file + "::" + caller
		target := file + "::Rect.right"
		require.Equal(t, []string{target}, callTargetsFromRust(g, id), caller)
		for _, edge := range g.GetOutEdges(id) {
			if edge.Kind == graph.EdgeCalls && edge.To == target {
				require.Equal(t, graph.OriginASTResolved, edge.Origin)
			}
		}
	}
}

func TestRustScope_BlockImportShadowsModuleConstantReceiver(t *testing.T) {
	const file = "app/src/lib.rs"
	g := buildRustGraph(t, map[string]string{file: `
struct Original;
struct Imported;
impl Original { fn right(&self) {} }
impl Imported { fn right(&self) {} }
const RECT: Original = Original;
mod other {
    pub const DIFFERENT: super::Imported = super::Imported;
}
fn shadowed() {
    use self::other::DIFFERENT as RECT;
    RECT.right();
}
fn unshadowed() { RECT.right(); }
`})
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	ResolveRustScopeCalls(g)
	require.Equal(t, []string{"unresolved::*.right"}, callTargetsFromRust(g, file+"::shadowed"))
	require.Equal(t, []string{file + "::Original.right"}, callTargetsFromRust(g, file+"::unshadowed"))
}
