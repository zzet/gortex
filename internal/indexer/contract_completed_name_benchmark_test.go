//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Each arm reuses warm scratch rows while creating fresh evidence per operation.
// Sixteen repeated lookups measure this fixture only, not the historical cohort.
func BenchmarkContractCompletedCoreNames(b *testing.B) {
	s, err := store_sqlite.Open(filepath.Join(b.TempDir(), "source.sqlite"))
	require.NoError(b, err)
	b.Cleanup(func() { _ = s.Close() })
	var nodes []*graph.Node
	for _, repo := range []string{"a", "b", "c", "d"} {
		for i := range 16 {
			nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("%s/f::Shared%d", repo, i), Name: "Shared", Kind: graph.KindFunction, RepoPrefix: repo, FilePath: repo + "/f", Meta: map[string]any{"owner": repo}})
		}
	}
	require.NoError(b, s.AddBatchChecked(nodes, nil))
	for _, mode := range []string{"legacy", "completed"} {
		b.Run(mode, func(b *testing.B) {
			readers := map[string]graph.Reader{}
			var counts []*capturedRepoNameCounter
			for _, repo := range []string{"a", "b", "c", "d"} {
				r := &capturedRepoNameCounter{Reader: s, store: s}
				readers[repo] = r
				counts = append(counts, r)
			}
			core := &contractCapturedCore{Reader: s, readers: readers}
			scratch, err := store_sqlite.Open(filepath.Join(b.TempDir(), "scratch.sqlite"))
			require.NoError(b, err)
			b.Cleanup(func() { _ = scratch.Close() })
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				e := &contractFollowupEvidence{Store: scratch, scratch: scratch, ctx: context.Background(), core: core, allowedRepos: map[string]bool{"a": true, "b": true, "c": true, "d": true}}
				for range 16 {
					var got map[string][]*graph.Node
					if mode == "legacy" {
						got = legacyContractCompletedNameReference(e, []string{"Shared", "Missing"})
					} else {
						got = e.FindNodesByNames([]string{"Shared", "Missing"})
					}
					if e.err != nil || len(got["Shared"]) != 64 || len(got["Missing"]) != 0 {
						b.Fatalf("parity: counts=%d/%d err=%v", len(got["Shared"]), len(got["Missing"]), e.err)
					}
				}
			}
			b.StopTimer()
			visits, decoded := 0, 0
			for _, r := range counts {
				visits += r.scoped
				decoded += r.decoded
				require.Zero(b, r.broad)
			}
			b.ReportMetric(16, "lookups/op")
			b.ReportMetric(float64(visits)/float64(b.N), "scoped_core_visits/op")
			b.ReportMetric(float64(decoded)/float64(b.N), "decoded_core_rows/op")
		})
	}
}
