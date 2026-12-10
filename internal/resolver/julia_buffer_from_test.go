package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// TestJuliaModuleQualifiedBufferFromDoesNotBindLocalDecoy is the #1828
// review regression: a Julia module named Buffer that exports from must
// not lose its qualifier to the JS Buffer.from constructor rewrite. A
// same-named local decoy from would otherwise steal the call when
// jsStaticReceiverTarget stripped "Buffer." and resolveMethodCall bound
// the bare method name.
func TestJuliaModuleQualifiedBufferFromDoesNotBindLocalDecoy(t *testing.T) {
	g := buildJuliaGraph(t, map[string]string{
		"run.jl": `module Buffer
from(x) = string(x)
end

function from(x)
  x
end

function run()
  Buffer.from("hi")
end
`,
	})

	var call *graph.Edge
	for _, e := range juliaOutEdge(g, "run.jl::run", graph.EdgeCalls) {
		if e.To == "unresolved::Buffer.from" {
			call = e
			break
		}
	}
	require.NotNil(t, call, "extractor must emit module-qualified Buffer.from")
	require.Equal(t, "run.jl", call.FilePath)
	assert.Equal(t, "", langFromFilePath(call.FilePath),
		".jl must not classify as js/ts for the constructor rewrite gate")

	New(g).ResolveAll()

	assert.NotEqual(t, "run.jl::from_L5", call.To,
		"Buffer.from must not rewrite through jsStaticReceiverTarget onto the local decoy")
	assert.NotEqual(t, "from", graph.UnresolvedName(call.To),
		"qualifier must not be stripped to a bare from target")
	// Prefer the module member when resolution lands; otherwise stay
	// module-qualified / unresolved rather than the decoy.
	if !graph.IsUnresolvedTarget(call.To) {
		assert.Equal(t, "run.jl::from", call.To,
			"module-qualified Buffer.from should bind the Buffer member, not the decoy")
	} else {
		assert.Equal(t, "unresolved::Buffer.from", call.To,
			"if unresolved, keep the module-qualified spelling")
	}
}
