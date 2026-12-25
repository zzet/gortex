package store_sqlite

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func appendGenericJSONBEdgeRow(b *jsonbIngestBuffers, viewGen int64, edge *graph.Edge, keys edgeKeys, rows int) (bool, error) {
	args, err := appendEdgeInsertArgs(b.args[:0], viewGen, edge, keys)
	if err != nil {
		return false, err
	}
	b.args = args
	return appendJSONBIngestRow(b, args, 11, rows) // metadata column in appendEdgeInsertArgs
}

// testEdgeKeys numbers the texts of edges as a new store would.
func testEdgeKeys(edges []*graph.Edge) edgeKeys {
	texts := newEdgeTexts()
	for _, edge := range edges {
		texts.add(edge.From, edge.To, edge.FilePath)
	}
	for _, set := range []*edgeTextSet{texts.symbols, texts.paths} {
		for i, text := range set.order {
			set.keys[text] = int64(i + 1)
		}
	}
	return edgeKeys{symbols: texts.symbols.keys, paths: texts.paths.keys}
}

func TestJSONBTypedEdgeRowsMatchGenericEncoder(t *testing.T) {
	edges := []*graph.Edge{
		{From: "x<>&\u2028\u2029\xff", To: "y\t\x00\n\"", Kind: graph.EdgeCalls, FilePath: "δ.go", Line: 342, Confidence: math.SmallestNonzeroFloat64, CrossRepo: true},
		{From: "x", To: "z", Kind: graph.EdgeCalls, Confidence: math.Copysign(0, -1), Meta: map[string]any{"resolve_terminal": false, "resolve_terminal_reason": "", "semantic_source": "go", "other": "payload"}},
		{From: "z", To: "x", Kind: graph.EdgeCalls, Confidence: 1e-6, Meta: map[string]any{"resolve_terminal": true, "resolve_terminal_reason": "reason"}},
	}
	// A second huge row is rejected without consuming a delimiter or BLOB.
	huge := &graph.Edge{Origin: strings.Repeat("a", jsonbIngestMaxPayload), Meta: map[string]any{"other": "payload"}}
	keys := testEdgeKeys(append(edges, huge))
	appendTyped := func(b *jsonbIngestBuffers, viewGen int64, edge *graph.Edge, keys edgeKeys, rows int) (bool, error) {
		k, err := keys.of(edge)
		require.NoError(t, err)
		return appendJSONBEdgeRow(b, viewGen, edge, k, rows)
	}
	var generic, typed jsonbIngestBuffers
	generic.reset(edgeInsertParams + 1)
	typed.reset(0)
	for i, edge := range edges {
		want, err := appendGenericJSONBEdgeRow(&generic, 123, edge, keys, i)
		require.NoError(t, err)
		got, err := appendTyped(&typed, 123, edge, keys, i)
		require.NoError(t, err)
		require.True(t, got)
		require.Equal(t, want, got)
	}

	for _, tc := range []struct {
		buffers *jsonbIngestBuffers
		append  func(*jsonbIngestBuffers, int64, *graph.Edge, edgeKeys, int) (bool, error)
	}{{&generic, appendGenericJSONBEdgeRow}, {&typed, appendTyped}} {
		payload, blob := tc.buffers.payload.Len(), tc.buffers.blobs.Len()
		added, err := tc.append(tc.buffers, 123, huge, keys, len(edges))
		require.NoError(t, err)
		require.False(t, added)
		require.Equal(t, payload, tc.buffers.payload.Len())
		require.Equal(t, blob, tc.buffers.blobs.Len())
	}
	require.Equal(t, generic.payload.String(), typed.payload.String())
	require.Equal(t, generic.blobs.Bytes(), typed.blobs.Bytes())
}

func BenchmarkJSONBEdgeRowEncoding(b *testing.B) {
	_, edges := addBatchFixture(64, 512)
	keys := testEdgeKeys(edges)
	b.Run("generic", func(b *testing.B) {
		var buffers jsonbIngestBuffers
		b.ReportAllocs()
		for b.Loop() {
			buffers.reset(edgeInsertParams + 1)
			for i, edge := range edges {
				if ok, err := appendGenericJSONBEdgeRow(&buffers, 123, edge, keys, i); !ok || err != nil {
					b.Fatalf("edge %d: admitted=%v, error=%v", i, ok, err)
				}
			}
			buffers.payload.WriteByte(']')
		}
	})
	b.Run("typed", func(b *testing.B) {
		var buffers jsonbIngestBuffers
		ctx := context.Background()
		b.ReportAllocs()
		for b.Loop() {
			_, _, next, rows, err := nextJSONBEdgePayloadContext(ctx, &buffers, 123, edges, keys, 0)
			if next != len(edges) || rows != len(edges) || err != nil {
				b.Fatalf("next=%d rows=%d error=%v", next, rows, err)
			}
		}
	})
}
