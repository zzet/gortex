//go:build performance

package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// A controlled overlap, not a startup simulator. Queue one burst of real
// point mutations before commit (the second page for a stepped copy). Both
// arms include the complete burst and its readback before resuming the copy,
// without the indexer's quiet-period wait.
func TestPerformanceInitialCopyWriterBurst(t *testing.T) {
	for _, workers := range []int{0, 1, 8, 32} {
		for _, stepped := range []bool{false, true} {
			t.Run(fmt.Sprintf("stepped=%t/writers=%d", stepped, workers), func(t *testing.T) {
				s := openCatalogStore(t)
				s.stopCheckpointLoop()
				seedGenerationZero(t, s, copyFixtureRepo, 1200, 2400)
				to := reservedGeneration(t, s, "burst")
				destination, err := s.AtManagedGeneration(to)
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				begin := make(chan struct{})
				type sample struct {
					ack, read time.Duration
					err       error
				}
				samples := make(chan sample, workers)
				for i := range workers {
					go func() {
						node := &graph.Node{ID: fmt.Sprintf("other/file.go::N%d", i), Name: "N", RepoPrefix: "other", FilePath: "other/file.go", Kind: graph.KindFunction}
						select {
						case <-begin:
						case <-ctx.Done():
							return
						}
						started := time.Now()
						err := s.AddBatchChecked([]*graph.Node{node}, nil)
						ack := time.Since(started)
						if err == nil && s.GetNode(node.ID) == nil {
							err = fmt.Errorf("missing edit %s", node.ID)
						}
						samples <- sample{ack, time.Since(started), err}
					}()
				}
				var ack, read []time.Duration
				awaitBurst := func() {
					// The first queued writer cancels the transaction. A released
					// worker may not yet have reached the gate at that point.
					for len(ack) < workers {
						select {
						case m := <-samples:
							require.NoError(t, m.err)
							ack = append(ack, m.ack)
							read = append(read, m.read)
						case <-ctx.Done():
							t.Fatal(ctx.Err())
						}
					}
				}
				calls := 0
				burst := 1
				if stepped {
					burst = 2
				}
				restore := s.SetInitialCopyHookForTest(func(step context.Context) {
					calls++
					if workers != 0 && calls == burst {
						close(begin)
						<-step.Done()
					}
				})
				defer restore()
				before := s.WALWriteMark()
				started := time.Now()
				var counts GenerationCopyCounts
				var retained int64
				if stepped {
					w, err := s.CaptureInitialCopyWitness(ctx, copyFixtureRepo)
					require.NoError(t, err)
					defer w.ReleaseInitialCopyWitness(s)
					counts, err = s.CopyPayloadGenerationCooperatively(ctx, to, w, func(y *GenerationCopyYield) {
						retained = y.Rows
						awaitBurst()
					})
					require.NoError(t, err)
					require.NoError(t, s.PublishPayloadGenerationWithInputWitness(ctx, to, 123, w))
					if workers > 0 {
						require.Positive(t, retained)
					}
				} else {
					for attempt := 0; attempt < 2; attempt++ {
						err = s.withInitialCopyTx(ctx, destination, func(step context.Context, tx *sql.Tx) error {
							var copyErr error
							counts, copyErr = copyGenerationPayloadTx(step, tx, 0, to, copyFixtureRepo)
							return copyErr
						})
						if attempt == 0 && workers > 0 {
							require.ErrorIs(t, err, ErrGenerationCopyYielded)
							awaitBurst()
							continue
						}
						require.NoError(t, err)
						break
					}
					require.NoError(t, s.PublishPayloadGeneration(ctx, to, 123))
				}
				elapsed := time.Since(started)
				require.Len(t, ack, workers)
				p95 := func(d []time.Duration) time.Duration {
					if len(d) == 0 {
						return 0
					}
					slices.Sort(d)
					return d[(95*len(d)-1)/100]
				}
				require.EqualValues(t, 1200, counts.Nodes)
				require.EqualValues(t, 2400, counts.Edges)
				require.Equal(t, counts.Edges, rawGenerationRowCount(t, s, "edges", to))
				delta := WALWrittenBetween(before, s.WALWriteMark())
				require.True(t, delta.Valid && !delta.Reset)
				fmt.Printf("initial-copy stepped=%t writers=%d rows=%d retained=%d publish=%s wal_delta=%d physical=%d ack_p95=%s read_p95=%s\n", stepped, workers, counts.Rows, retained, elapsed, delta.Bytes, walFileSize(s.dbPath+"-wal"), p95(ack), p95(read))
			})
		}
	}
}
