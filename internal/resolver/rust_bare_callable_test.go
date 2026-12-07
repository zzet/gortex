package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustLocalCallableDoesNotUseTheGlobalFunctionName(t *testing.T) {
	const file = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{file: `pub struct DeadlineSocket;
impl DeadlineSocket { pub fn read(&self) -> u8 { 7 } }
fn read() -> u8 { 5 }
fn wrapper(read: impl FnOnce() -> u8) -> u8 {
    read()
}
fn local() -> u8 {
    let read = || 11;
    read()
}
fn pattern_local() -> u8 {
    let (read, _) = (|| 1, 0);
    read()
}
fn initializer() -> u8 { let read = read(); read }
fn after_block() -> u8 { { let read = || 1; } read() }
fn free_function() -> u8 { read() }
fn typed_member(socket: &DeadlineSocket) -> u8 { socket.read() }`})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, name := range []string{"wrapper", "local", "pattern_local"} {
		fn := requireRustNode(t, g, name, file, graph.KindFunction)
		seen := false
		for _, e := range g.GetOutEdges(fn.ID) {
			if e.Kind != graph.EdgeCalls {
				continue
			}
			require.True(t, graph.IsUnresolvedTarget(e.To), "%s calls a local value, not %s", name, e.To)
			seen = true
		}
		require.True(t, seen, "retain the source call on the local callable")
	}
	for _, name := range []string{"free_function", "initializer", "after_block"} {
		fn := requireRustNode(t, g, name, file, graph.KindFunction)
		requireEdge(t, g, fn.ID, file+"::read", graph.EdgeCalls, "an unshadowed free function still binds")
	}
	fn := requireRustNode(t, g, "typed_member", file, graph.KindFunction)
	requireEdge(t, g, fn.ID, file+"::DeadlineSocket.read", graph.EdgeCalls, "a typed selector still binds")
}
