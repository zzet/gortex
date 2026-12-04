package store_sqlite

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func appendGenericJSONBEdgeRow(b *jsonbIngestBuffers, viewGen int64, edge *graph.Edge, rows int) (bool, error) {
	args, err := appendEdgeInsertArgs(b.args[:0], viewGen, edge)
	if err != nil {
		return false, err
	}
	b.args = args
	return appendJSONBIngestRow(b, args, 11, rows) // metadata column in appendEdgeInsertArgs
}

func TestJSONBTypedEdgeRowsMatchGenericEncoder(t *testing.T) {
	edges := []*graph.Edge{
		{From: "x<>&\u2028\u2029\xff", To: "y\t\x00\n\"", Kind: graph.EdgeCalls, FilePath: "δ.go", Line: 342, Confidence: math.SmallestNonzeroFloat64, CrossRepo: true},
		{From: "x", To: "z", Kind: graph.EdgeCalls, Confidence: math.Copysign(0, -1), Meta: map[string]any{"resolve_terminal": false, "resolve_terminal_reason": "", "semantic_source": "go", "other": "payload"}},
		{From: "z", To: "x", Kind: graph.EdgeCalls, Confidence: 1e-6, Meta: map[string]any{"resolve_terminal": true, "resolve_terminal_reason": "reason"}},
	}
	var generic, typed jsonbIngestBuffers
	generic.reset(edgeInsertParams + 1)
	typed.reset(0)
	for i, edge := range edges {
		want, err := appendGenericJSONBEdgeRow(&generic, 123, edge, i)
		require.NoError(t, err)
		got, err := appendJSONBEdgeRow(&typed, 123, edge, i)
		require.NoError(t, err)
		require.True(t, got)
		require.Equal(t, want, got)
	}

	// A second huge row is rejected without consuming a delimiter or BLOB.
	edge := &graph.Edge{From: strings.Repeat("a", jsonbIngestMaxPayload), Meta: map[string]any{"other": "payload"}}
	for _, tc := range []struct {
		buffers *jsonbIngestBuffers
		append  func(*jsonbIngestBuffers, int64, *graph.Edge, int) (bool, error)
	}{{&generic, appendGenericJSONBEdgeRow}, {&typed, appendJSONBEdgeRow}} {
		payload, blob := tc.buffers.payload.Len(), tc.buffers.blobs.Len()
		added, err := tc.append(tc.buffers, 123, edge, len(edges))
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
	b.Run("generic", func(b *testing.B) {
		var buffers jsonbIngestBuffers
		b.ReportAllocs()
		for b.Loop() {
			buffers.reset(edgeInsertParams + 1)
			for i, edge := range edges {
				if ok, err := appendGenericJSONBEdgeRow(&buffers, 123, edge, i); !ok || err != nil {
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
			_, _, next, rows, err := nextJSONBEdgePayloadContext(ctx, &buffers, 123, edges, 0)
			if next != len(edges) || rows != len(edges) || err != nil {
				b.Fatalf("next=%d rows=%d error=%v", next, rows, err)
			}
		}
	})
}
