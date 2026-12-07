package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustQualifiedAwaitDoesNotResolveToAnOverride(t *testing.T) {
	const file = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{file: `
trait Scanner { async fn tick(&self) {} }
struct DefaultScanner;
impl Scanner for DefaultScanner {}
struct CustomScanner;
impl Scanner for CustomScanner { async fn tick(&self) {} }
async fn run() { Scanner::tick(&DefaultScanner).await; }
async fn helper() {}
async fn bare() { helper().await; }
`})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	run := requireRustNode(t, g, "run", file, graph.KindFunction)
	requireEdge(t, g, run.ID, file+"::Scanner.tick", graph.EdgeCalls, "qualified call still binds to the trait default")
	var summaries []string
	for _, e := range g.GetOutEdges(run.ID) {
		if e.Kind == graph.EdgeSpawns {
			summaries = append(summaries, graph.UnresolvedName(e.To))
			require.Equal(t, "Scanner::tick", e.Meta["rust_path"])
		}
	}
	require.Equal(t, []string{"Scanner::tick"}, summaries, "the await summary cannot choose a target by basename")
	bare := requireRustNode(t, g, "bare", file, graph.KindFunction)
	requireEdge(t, g, bare.ID, file+"::helper", graph.EdgeSpawns, "bare awaited function still has its existing summary")
}
