package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// TestTSBufferFromNotMisclassifiedAsArrayFrom is the #764 fixture: an
// imported Buffer.from must not share the Array.from builtin target id
// once extraction + resolution run end to end (no LSP).
func TestTSBufferFromNotMisclassifiedAsArrayFrom(t *testing.T) {
	g := graph.New()
	edges := extractTSInto(t, g, "buffer-receiver", "src/app.ts", `
import { Buffer } from "node:buffer";
export function bytes() { return Buffer.from("hello"); }
export function items() { return Array.from("hello"); }
`)

	var bufferCall, arrayCall *graph.Edge
	for _, e := range edges {
		if e.Kind != graph.EdgeCalls || !strings.HasSuffix(e.To, ".from") {
			continue
		}
		switch {
		case strings.HasSuffix(e.From, "::bytes"):
			bufferCall = e
		case strings.HasSuffix(e.From, "::items"):
			arrayCall = e
		}
	}
	require.NotNil(t, bufferCall, "expected Buffer.from call")
	require.NotNil(t, arrayCall, "expected Array.from call")
	assert.Equal(t, "Buffer", bufferCall.Meta["receiver_name"])
	assert.Equal(t, "Array", arrayCall.Meta["receiver_name"])

	New(g).ResolveAll()

	assert.Equal(t, "buffer-receiver::builtin::ts::buffer.static::from", bufferCall.To)
	assert.Equal(t, "buffer-receiver::builtin::ts::array.static::from", arrayCall.To)
	assert.NotEqual(t, bufferCall.To, arrayCall.To,
		"Buffer.from must not reuse the Array.from builtin id")
}
