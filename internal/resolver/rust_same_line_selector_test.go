package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Two same-line selector calls with the same name but differently
// typed receivers must keep distinct edges and resolve to their own
// owners; an untyped receiver on the same line stays unresolved
// rather than borrowing a same-named method by name alone.
func TestRustSameLineSelectorDistinctReceivers(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub struct Alpha;
impl Alpha { pub fn foo(&self) -> u8 { 1 } }
pub struct Beta;
impl Beta { pub fn foo(&self) -> u8 { 2 } }
pub fn call(a: &Alpha, b: &Beta, raw: &str) {
    a.foo(); b.foo(); raw.foo();
}`,
	})
	targets := callTargetsFromRust(g, "src/lib.rs::call")
	require.Contains(t, targets, "src/lib.rs::Alpha.foo")
	require.Contains(t, targets, "src/lib.rs::Beta.foo")
	alpha, beta, unresolved := 0, 0, 0
	for _, to := range targets {
		switch to {
		case "src/lib.rs::Alpha.foo":
			alpha++
		case "src/lib.rs::Beta.foo":
			beta++
		default:
			if graph.IsUnresolvedTarget(to) {
				unresolved++
			}
		}
	}
	assert.Equal(t, 1, alpha, "Alpha.foo must be credited exactly once (no name-only leakage to raw.foo())")
	assert.Equal(t, 1, beta)
	assert.Equal(t, 1, unresolved, "the untyped receiver call must stay unresolved, as its own edge")
}
