package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// TestVueInlineScriptBufferFromResolvesLocalStaticMethod is the #1828
// host-script regression: encoded Buffer.from edges from a <script>
// block keep the .vue FilePath, so langFromFilePath alone would skip
// the constructor rewrite. Extractor Meta["inline_script"] must still
// allow resolveMethodCall onto a local static from.
func TestVueInlineScriptBufferFromResolvesLocalStaticMethod(t *testing.T) {
	g := buildGraphFromSources(t, map[string]string{
		"Comp.vue": `<script setup lang="ts">
class Buffer {
  static from(s: string) { return s }
}
export function bytes() {
  return Buffer.from("hi")
}
</script>
`,
	})

	var call *graph.Edge
	for _, e := range g.AllEdges() {
		if e.Kind == graph.EdgeCalls && e.To == "unresolved::Buffer.from" {
			call = e
			break
		}
	}
	require.NotNil(t, call, "extractor must emit encoded Buffer.from from vue script")
	require.Equal(t, "Comp.vue", call.FilePath)
	assert.Equal(t, "", langFromFilePath(call.FilePath),
		".vue host path must not classify as js/ts via extension alone")

	source := g.GetNode(call.From)
	require.NotNil(t, source)
	require.Equal(t, true, source.Meta["inline_script"],
		"caller must carry inline_script provenance")

	New(g).ResolveAll()

	assert.False(t, graph.IsUnresolvedTarget(call.To),
		"host-script Buffer.from should resolve, got %s", call.To)
	assert.Contains(t, call.To, "from",
		"should bind the local static from method, got %s", call.To)
	assert.NotEqual(t, "unresolved::Buffer.from", call.To)
}

// TestIdentifierFromTargetKeepsEncodedStaticReceiver covers the LSP
// side of #1828: Buffer.from keeps the receiver so the column locator
// can disambiguate same-line Array.from / Buffer.from.
func TestIdentifierFromTargetKeepsEncodedStaticReceiver(t *testing.T) {
	assert.Equal(t, "Buffer.from", identifierFromTarget("Buffer.from"))
	assert.Equal(t, "Array.from", identifierFromTarget("Array.from"))
	assert.Equal(t, "map", identifierFromTarget("*.map"))
	assert.Equal(t, "bytes", identifierFromTarget("bytes"))
}
