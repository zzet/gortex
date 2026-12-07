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
	assert.Equal(t, "buffer", bufferCall.Meta["receiver_builtin"])
	assert.Equal(t, "Array", arrayCall.Meta["receiver_name"])
	assert.Equal(t, "array", arrayCall.Meta["receiver_builtin"])
	assert.Equal(t, "unresolved::Buffer.from", bufferCall.To)
	assert.Equal(t, "unresolved::Array.from", arrayCall.To)

	New(g).ResolveAll()

	assert.Equal(t, "buffer-receiver::builtin::ts::buffer.static::from", bufferCall.To)
	assert.Equal(t, "buffer-receiver::builtin::ts::array.static::from", arrayCall.To)
	assert.NotEqual(t, bufferCall.To, arrayCall.To,
		"Buffer.from must not reuse the Array.from builtin id")
}

// TestTSSameLineBufferAndArrayFromBothSurvive asserts two distinct
// receivers on one line keep distinct staged edges and resolve to
// different builtins (#1828 review).
func TestTSSameLineBufferAndArrayFromBothSurvive(t *testing.T) {
	g := graph.New()
	edges := extractTSInto(t, g, "same-line", "src/app.ts", `
import { Buffer } from "node:buffer";
export function both() {
  Buffer.from("a"); Array.from("b");
}
`)

	var staged []*graph.Edge
	for _, e := range edges {
		if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.To, ".from") {
			staged = append(staged, e)
		}
	}
	require.Len(t, staged, 2, "extractor must emit both same-line receivers")
	require.NotEqual(t, staged[0].To, staged[1].To, "receivers must differ in To before staging")
	require.Equal(t, staged[0].Line, staged[1].Line)
	require.Equal(t, staged[0].From, staged[1].From)

	// Graph staging uses EdgeIdentity (To participates); both must survive.
	require.Equal(t, 2, countCallSuffix(g.GetOutEdges(staged[0].From), ".from"))

	New(g).ResolveAll()

	targets := map[string]bool{}
	for _, e := range staged {
		targets[e.To] = true
	}
	assert.True(t, targets["same-line::builtin::ts::buffer.static::from"],
		"Buffer.from missing after same-line staging: %#v", targets)
	assert.True(t, targets["same-line::builtin::ts::array.static::from"],
		"Array.from missing after same-line staging: %#v", targets)
}

func countCallSuffix(edges []*graph.Edge, suffix string) int {
	n := 0
	for _, e := range edges {
		if e != nil && e.Kind == graph.EdgeCalls && strings.HasSuffix(e.To, suffix) {
			n++
		}
	}
	return n
}

// TestTSShadowedBufferFromStaysUnresolved covers a local Buffer binding
// that must not be treated as Node's Buffer (#1828 review).
func TestTSShadowedBufferFromStaysUnresolved(t *testing.T) {
	g := graph.New()
	edges := extractTSInto(t, g, "shadowed-buffer", "src/app.ts", `
export function bytes(Buffer: { from(s: string): string }) {
  return Buffer.from("hello");
}
`)

	var call *graph.Edge
	for _, e := range edges {
		if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.To, ".from") && strings.HasSuffix(e.From, "::bytes") {
			call = e
			break
		}
	}
	require.NotNil(t, call, "expected Buffer.from call")
	assert.Equal(t, graph.JSPendingParameter, call.Meta[graph.JSLexicalBindingMeta])
	assert.Nil(t, call.Meta["receiver_builtin"])

	New(g).ResolveAll()
	assert.True(t, graph.IsUnresolvedTarget(call.To),
		"shadowed Buffer.from must stay unresolved, got %s", call.To)
}

// TestTSOrdinaryReceiverMethodLookupPreserved is the #1828 P1 regression:
// encoding receivers into To must not break ordinary untyped member calls
// such as items.map — those keep unresolved::*.method and still resolve.
func TestTSOrdinaryReceiverMethodLookupPreserved(t *testing.T) {
	g := graph.New()
	edges := extractTSInto(t, g, "ordinary-recv", "src/lib.ts", `
export function mapAll(items: string[]) {
  return items.map((x) => x);
}
export function mapper() {
  return mapAll(["a", "b"]);
}
`)

	var mapCall *graph.Edge
	for _, e := range edges {
		if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.From, "::mapAll") && strings.Contains(e.To, "map") {
			mapCall = e
			break
		}
	}
	require.NotNil(t, mapCall, "expected items.map call")
	assert.Equal(t, "unresolved::*.map", mapCall.To,
		"ordinary receivers must keep the *.<method> unresolved form")
	assert.Equal(t, "items", mapCall.Meta["receiver_name"])

	// A same-file function call must still resolve after ResolveAll.
	var callMapAll *graph.Edge
	for _, e := range edges {
		if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.From, "::mapper") {
			callMapAll = e
			break
		}
	}
	require.NotNil(t, callMapAll, "expected mapAll call")
	New(g).ResolveAll()
	assert.False(t, graph.IsUnresolvedTarget(callMapAll.To),
		"ordinary function call must still resolve, got %s", callMapAll.To)
}
