//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func openRetiringLeafStore(t testing.TB, path string) *store_sqlite.Store {
	t.Helper()
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
	t.Setenv("GORTEX_SQLITE_ROW_COUNTERS", "1")
	s, err := store_sqlite.Open(path)
	require.NoError(t, err)
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	return s
}

func retirementLeafRequest(layer string, base int64) store_sqlite.PayloadGenerationRequest {
	return store_sqlite.PayloadGenerationRequest{
		OwnerKind: checkoutLayerOwnerKind, CheckoutID: "removed", LayerID: layer,
		GenerationKind: CommitLayerGenerationKind, BaseGenerationID: base, CreatedAt: time.Now().Unix(),
	}
}

// The three fenced children can finish immediately. The newest generation is
// also a fenced only child but has many quanta left, despite its small rollup.
func retirementLeafQueue(t testing.TB, s *store_sqlite.Store, size int) (ordered, parents []int64) {
	t.Helper()
	for i := range size - 4 {
		id := seedRetirementPayload(t, s, retirementLeafRequest("", 0), fmt.Sprintf("other-%d", i), 16, 1024)
		ordered = append(ordered, id)
	}
	for i := range 4 {
		base := seedLifecycleListingGeneration(t, s, retirementLeafRequest(fmt.Sprintf("base-%d", i), 0), store_sqlite.ViewGenerationReady)
		req := retirementLeafRequest(fmt.Sprintf("leaf-%d", i), base)
		var id int64
		if i == 3 {
			id = seedRetirementPayload(t, s, req, req.LayerID, 512, 1)
		} else {
			parents = append(parents, base)
			id = seedRetirementPayload(t, s, req, req.LayerID, 0, 1<<20)
		}
		require.NoError(t, s.FencePayloadGenerationRetirement(t.Context(), id, nil))
		ordered = append(ordered, id)
	}
	retireNewestFirst(ordered)
	return ordered, parents
}

// End each admitted burst after one real narrow quantum, as when a writer
// queues. Count through the last parent release and then drain the whole queue.
func drainRetirementLeafQueue(t testing.TB, s *store_sqlite.Store, ordered, parents []int64) (turns int, released time.Duration, rows int64) {
	t.Helper()
	l, gate := agedRetirementLifecycle(s, time.Now())
	l.retirementBurst = time.Second
	for _, id := range ordered {
		l.owed[id] = struct{}{}
	}
	for _, id := range parents {
		l.parkReferencedRetirement(id, time.Now(), retirementReleaseSeq(), basedRefusal)
	}
	large := ordered[0]
	l.noteDeferredRetirementServed(large, true, false, time.Now())
	var served int64
	l.retireQuantum = func(ctx context.Context, id int64, inUse func(int64) bool) (store_sqlite.PayloadRetirementProgress, error) {
		if served != 0 {
			return store_sqlite.PayloadRetirementProgress{}, store_sqlite.ErrPayloadRetirementWriteWanted
		}
		served = id
		p, err := s.RetirePayloadGenerationQuantum(ctx, id, inUse)
		rows += p.RowsDeleted
		return p, err
	}
	start := time.Now()
	for turn := 1; len(ordered) > 0; turn++ {
		if turn > 1024 {
			t.Fatal("retirement queue did not drain")
		}
		served = 0
		n, _, err := l.serveDeferredRetirementBurst(t.Context(), gate, ordered, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			continue
		}
		ordered = withoutGeneration(ordered, served)
		if turns != 0 {
			continue
		}
		parked := false
		for _, id := range parents {
			parked = l.retirementParkedNow(id, time.Now()) || parked
		}
		if !parked {
			turns, released = turn, time.Since(start)
			require.Positive(t, rows, "large retiree made no progress before last release")
		}
	}
	require.NotZero(t, turns, "a parent never received its release")
	return turns, released, rows
}

func TestRetiringLastChildrenFinishBesideActiveRetiree(t *testing.T) {
	s := openRetiringLeafStore(t, filepath.Join(t.TempDir(), "store.sqlite"))
	defer s.Close()
	ordered, parents := retirementLeafQueue(t, s, 4)
	turns, _, rows := drainRetirementLeafQueue(t, s, ordered, parents)
	require.LessOrEqual(t, turns, 12, "three last children should not wait for even one cursor lap")
	require.EqualValues(t, 512, rows)
	for _, id := range ordered {
		requireGenerationRetired(t, s, id)
	}
}

func TestRetiringLeafRechecksSiblingsOutsideActiveQueue(t *testing.T) {
	s := openRetiringLeafStore(t, filepath.Join(t.TempDir(), "store.sqlite"))
	defer s.Close()
	ordered, parents := retirementLeafQueue(t, s, 4)
	var sibling int64
	for _, parent := range parents {
		sibling = seedLifecycleListingGeneration(t, s, retirementLeafRequest("sibling", parent), store_sqlite.ViewGenerationReady)
	}
	l := newGenerationRetirementLifecycle(s, time.Now())
	l.noteDeferredRetirementServed(ordered[0], true, false, time.Now())
	pick := func() int64 {
		return l.pickDeferredRetirement(ordered, l.retirementShapes(t.Context(), ordered), time.Now())
	}
	require.Equal(t, ordered[0], pick(), "all fenced leaves still have siblings or graph rows")
	// The offered IDs stay identical, but a different collector removes a
	// sibling. The next finish opportunity must observe the new last child.
	require.NoError(t, s.RetirePayloadGeneration(t.Context(), sibling, nil))
	for range 4 {
		if pick() == ordered[1] {
			return
		}
	}
	t.Fatal("an unchanged queue hid the last child")
}

func BenchmarkRetiringLeafOrder(b *testing.B) {
	for _, size := range []int{4, 512} {
		b.Run(fmt.Sprintf("queue-%d", size), func(b *testing.B) {
			s := openRetiringLeafStore(b, filepath.Join(b.TempDir(), "store.sqlite"))
			defer s.Close()
			ids, _ := retirementLeafQueue(b, s, size)
			l := newGenerationRetirementLifecycle(s, time.Now())
			l.noteDeferredRetirementServed(ids[0], true, false, time.Now())
			b.ReportAllocs()
			for b.Loop() {
				shapes := l.retirementShapes(b.Context(), ids)
				if len(shapes) != size {
					b.Fatal("incomplete queue")
				}
				l.pickDeferredRetirement(ids, shapes, time.Now())
			}
		})
	}
}

func BenchmarkRetiringLeafDrain(b *testing.B) {
	for _, size := range []int{4, 64} {
		b.Run(fmt.Sprintf("queue-%d", size), func(b *testing.B) {
			s := openRetiringLeafStore(b, filepath.Join(b.TempDir(), "store.sqlite"))
			defer s.Close()
			var totalRows int64
			var totalTurns int
			var totalRelease time.Duration
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				ids, parents := retirementLeafQueue(b, s, size)
				b.StartTimer()
				turns, released, rows := drainRetirementLeafQueue(b, s, ids, parents)
				totalTurns += turns
				totalRelease += released
				totalRows += rows
			}
			b.ReportMetric(float64(totalRows)/b.Elapsed().Seconds(), "rows/s")
			b.ReportMetric(float64(totalTurns)/float64(b.N), "turns/release")
			b.ReportMetric(float64(totalRelease.Microseconds())/float64(b.N), "us/release")
		})
	}
}

// Stop the process without closing SQLite, first after sealing, then inside
// the post-commit release callback before the lifecycle can receive it.
func TestRetiringLastChildRestart(t *testing.T) {
	const pathEnv = "GORTEX_TEST_RETIRING_LEAF_DB"
	const stopped = 23
	ctx := t.Context()
	if path := os.Getenv(pathEnv); path != "" {
		s := openRetiringLeafStore(t, path)
		rows, err := s.Catalog().ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{})
		require.NoError(t, err)
		require.Len(t, rows, 2)
		child := rows[0]
		require.Equal(t, rows[1].GenerationID, child.BaseGenerationID)
		if child.State != store_sqlite.ViewGenerationRetiring {
			require.NoError(t, s.FencePayloadGenerationRetirement(ctx, child.GenerationID, nil))
			os.Exit(stopped)
		}
		store_sqlite.OnGenerationReferencesReleased(func(r store_sqlite.GenerationReferenceRelease) {
			if r.Removed == child.GenerationID {
				require.Equal(t, []int64{child.BaseGenerationID}, r.Released)
				os.Exit(stopped)
			}
		})
		l, _ := agedRetirementLifecycle(s, time.Now())
		sweepUntilReadyOrphanRetired(t, l, child.GenerationID)
		t.Fatal("missed post-delete release")
	}

	path := filepath.Join(t.TempDir(), "store.sqlite")
	s := openRetiringLeafStore(t, path)
	parent := seedLifecycleListingGeneration(t, s, retirementLeafRequest("parent", 0), store_sqlite.ViewGenerationReady)
	child, h, err := s.BeginPayloadGeneration(ctx, retirementLeafRequest("child", parent))
	require.NoError(t, err)
	require.NoError(t, h.SetFileMetas("repo", []graph.FileMetaRow{{FilePath: "repo/file.go", ContentHash: "hash", Size: 1}}))
	require.NoError(t, h.SetFileMasks([]store_sqlite.FileMask{{RepoPrefix: "repo", FilePath: "repo/gone.go", Mode: store_sqlite.OwnershipDelete}}))
	require.NoError(t, h.Close())
	require.NoError(t, s.Close())
	for stage := range 2 {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRetiringLastChildRestart$")
		cmd.Env = append(os.Environ(), pathEnv+"="+path)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, "%s", out)
		require.Equal(t, stopped, exit.ExitCode(), "%s", out)
		s = openRetiringLeafStore(t, path)
		requireCatalogGenerationPresent(t, s, parent)
		census, err := s.GenerationPayloadRowCensus(ctx, child)
		require.NoError(t, err)
		if stage == 0 {
			shapes, err := s.Catalog().RetirementCandidateShapes(ctx, []int64{child})
			require.NoError(t, err)
			require.Equal(t, store_sqlite.ViewGenerationRetiring, shapes[child].State)
			require.Zero(t, census.Tables["nodes"]+census.Tables["edges"])
			require.GreaterOrEqual(t, census.Total(), int64(2))
			require.NoError(t, s.Close())
			continue
		}
		defer s.Close()
		requireGenerationRetired(t, s, child)
		require.Zero(t, census.Total(), "sidecars survived the child's removal")
		l, _ := agedRetirementLifecycle(s, time.Now())
		sweepUntilReadyOrphanRetired(t, l, parent)
	}
}
