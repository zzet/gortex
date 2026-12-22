//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// benchmarkOutlineImportStore builds one frozen single-repository store:
// `imports` import edges cycle over `targets` distinct target nodes, and
// `calls` unrelated call edges share the same endpoints.
func benchmarkOutlineImportStore(b *testing.B, calls, imports, targets int) *store_sqlite.Store {
	b.Helper()
	store, err := store_sqlite.Open(filepath.Join(b.TempDir(), "outline-imports.sqlite"))
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close() })

	const sources = 256
	nodes := make([]*graph.Node, 0, sources+targets)
	for i := range sources {
		nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("src-%04d", i), Kind: graph.KindFile, FilePath: fmt.Sprintf("src/%04d.go", i)})
	}
	for i := range targets {
		nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("tgt-%04d", i), Kind: graph.KindFile, FilePath: fmt.Sprintf("pkg/t%04d.go", i)})
	}
	edges := make([]*graph.Edge, 0, calls+imports)
	for i := range imports {
		edges = append(edges, &graph.Edge{From: fmt.Sprintf("src-%04d", i%sources), To: fmt.Sprintf("tgt-%04d", i%targets), Kind: graph.EdgeImports, Line: i + 1})
	}
	for i := range calls {
		edges = append(edges, &graph.Edge{From: fmt.Sprintf("src-%04d", i%sources), To: fmt.Sprintf("tgt-%04d", i%targets), Kind: graph.EdgeCalls, Line: i + 1})
	}
	store.AddBatch(nodes, edges)
	return store
}

// BenchmarkOutlineUnboundImports isolates the import ranking mechanism on one
// frozen store. "legacy" hides the kind counter on the same filtered reader
// production wrapped, so it takes the pre-change AllEdges scan plus one point
// lookup per import edge; "kind-count" is that reader with the checked kind
// counter and bounded target batches. Output parity is asserted before either
// timer runs.
func BenchmarkOutlineUnboundImports(b *testing.B) {
	for _, tc := range []struct {
		name                    string
		calls, imports, targets int
	}{
		{name: "unrelated-edge-heavy", calls: 20000, imports: 200, targets: 5},
		{name: "fan-in", imports: 4000, targets: 8},
		{name: "import-heavy-little-reuse", imports: 3000, targets: 3000},
	} {
		b.Run(tc.name, func(b *testing.B) {
			store := benchmarkOutlineImportStore(b, tc.calls, tc.imports, tc.targets)
			ctx := withContractCoreReadErrors(context.Background())
			selected := newContractCoreEdges(store, ctx, nil)
			legacy := legacyOutlineReader{Reader: selected}

			want, err := mostImportedFiles(ctx, legacy, nil, outlineMostImportedLimit)
			require.NoError(b, err)
			got, err := mostImportedFiles(ctx, selected, nil, outlineMostImportedLimit)
			require.NoError(b, err)
			require.Equal(b, want, got)

			distinct := min(tc.imports, tc.targets)
			batches := (distinct + outlineImportTargetBatchSize - 1) / outlineImportTargetBatchSize

			b.Run("legacy", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					rows, err := mostImportedFiles(ctx, legacy, nil, outlineMostImportedLimit)
					if err != nil || len(rows) != len(want) {
						b.Fatalf("legacy rows=%d err=%v, want %d", len(rows), err, len(want))
					}
				}
				// Derived from the fixture shape, not measured. Loop resets the
				// timer (and user metrics) on entry.
				b.ReportMetric(0, "derived-target-batches/op")
				b.ReportMetric(float64(tc.imports), "derived-point-lookups/op")
			})
			b.Run("kind-count", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					rows, err := mostImportedFiles(ctx, selected, nil, outlineMostImportedLimit)
					if err != nil || len(rows) != len(want) {
						b.Fatalf("kind-count rows=%d err=%v, want %d", len(rows), err, len(want))
					}
				}
				// Derived from the fixture shape, not measured. Loop resets the
				// timer (and user metrics) on entry.
				b.ReportMetric(float64(batches), "derived-target-batches/op")
				b.ReportMetric(0, "derived-point-lookups/op")
			})
		})
	}
}
