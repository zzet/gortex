package store_sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func openEdgeScanStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	return s
}

// jumpEdgeIDs makes the next inserted edge take an id past next.
func jumpEdgeIDs(t *testing.T, s *Store, next int64) {
	t.Helper()
	_, err := s.writerDB.Exec(`UPDATE sqlite_sequence SET seq = ? WHERE name = 'edges'`, next)
	require.NoError(t, err)
}

// Outside a cold bulk window the batched scans read on the read pool and do
// not hold the writer gate while their page statements run, so a long scan of
// a sparse kind no longer stalls every writer.
func TestBatchedEdgeScansDoNotHoldWriterGateWhileReading(t *testing.T) {
	s := openEdgeScanStore(t)
	var edges []*graph.Edge
	for i := range 20 {
		edges = append(edges, &graph.Edge{From: fmt.Sprintf("repo/a.go::f%d", i), To: "unresolved::Target",
			Kind: graph.EdgeCalls, FilePath: "repo/a.go", Line: i + 1})
	}
	require.NoError(t, s.AddBatchChecked(nil, edges))

	var mu sync.Mutex
	var reads, heldReads int
	readStatementObserver = func(q string) {
		if !strings.Contains(q, "FROM edges") {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		reads++
		if s.writeMu.held() {
			heldReads++
		}
	}
	t.Cleanup(func() { readStatementObserver = nil })

	got := 0
	s.ScanEdgesByKindsBatched([]graph.EdgeKind{graph.EdgeCalls}, 7, func(batch []*graph.Edge) bool {
		got += len(batch)
		return true
	})
	require.Equal(t, 20, got)
	identities := 0
	s.ScanUnresolvedEdgeIdentitiesBatched([]graph.EdgeKind{graph.EdgeCalls}, 7, func(batch []graph.EdgeIdentity) bool {
		identities += len(batch)
		return true
	})
	require.Equal(t, 20, identities)
	require.Len(t, s.GetDataflowCallEdgesByCallerIDs([]string{"repo/a.go::f0"})["repo/a.go::f0"], 1)

	readStatementObserver = nil
	mu.Lock()
	defer mu.Unlock()
	require.NotZero(t, reads, "the scans must read on the read pool")
	require.Zero(t, heldReads, "a scan statement ran while holding the writer gate")

	// Even while a non-bulk writer holds writeMu, queryReadOrActiveBulk skips
	// the lock when bulkWindowOpen is false so batched scans do not queue behind
	// ordinary writers.
	s.writeMu.Lock()
	done := make(chan int, 1)
	go func() {
		n := 0
		s.ScanEdgesByKindsBatched([]graph.EdgeKind{graph.EdgeCalls}, 7, func(batch []*graph.Edge) bool {
			n += len(batch)
			return true
		})
		done <- n
	}()
	n := <-done
	s.writeMu.Unlock()
	require.Equal(t, 20, n)
}

// One page statement reads at most edgeRowIDScanWindow row ids: two matching
// rows further apart than that come back in separate pages even though one
// batch could hold both.
func TestBatchedEdgeScansBoundEachPageToARowIDWindow(t *testing.T) {
	s := openEdgeScanStore(t)
	require.NoError(t, s.AddBatchChecked(nil, []*graph.Edge{
		{From: "repo/a.go::first", To: "unresolved::A", Kind: graph.EdgeCalls, FilePath: "repo/a.go", Line: 1},
	}))
	const gap = 1_000_000
	require.Greater(t, int64(gap), int64(edgeRowIDScanWindow))
	jumpEdgeIDs(t, s, gap)
	require.NoError(t, s.AddBatchChecked(nil, []*graph.Edge{
		{From: "repo/a.go::second", To: "unresolved::B", Kind: graph.EdgeCalls, FilePath: "repo/a.go", Line: 2},
	}))

	var pages [][]string
	s.ScanEdgesByKindsBatched([]graph.EdgeKind{graph.EdgeCalls}, 100, func(batch []*graph.Edge) bool {
		var page []string
		for _, e := range batch {
			page = append(page, e.From)
		}
		pages = append(pages, page)
		return true
	})
	require.Equal(t, [][]string{{"repo/a.go::first"}, {"repo/a.go::second"}}, pages)

	pages = nil
	s.ScanUnresolvedEdgeIdentitiesBatched([]graph.EdgeKind{graph.EdgeCalls}, 100, func(batch []graph.EdgeIdentity) bool {
		var page []string
		for _, e := range batch {
			page = append(page, e.From)
		}
		pages = append(pages, page)
		return true
	})
	require.Equal(t, [][]string{{"repo/a.go::first"}, {"repo/a.go::second"}}, pages)
}

// A generation whose rows sit at high row ids, or far apart, is not walked one
// empty window at a time: the walk seeks the generation's next row.
func TestBatchedEdgeScansSkipRowIDGapsOfTheGeneration(t *testing.T) {
	s := openEdgeScanStore(t)
	require.NoError(t, s.AddBatchChecked(nil, []*graph.Edge{
		{From: "repo/a.go::base", To: "unresolved::X", Kind: graph.EdgeCalls, FilePath: "repo/a.go", Line: 1},
	}))
	derived := s.AtGeneration(7)
	for i, next := range []int64{50_000_000, 2_000_000_000} {
		jumpEdgeIDs(t, s, next)
		require.NoError(t, derived.AddBatchChecked(nil, []*graph.Edge{
			{From: fmt.Sprintf("wt/a.go::d%d", i), To: "unresolved::Y", Kind: graph.EdgeCalls, FilePath: "wt/a.go", Line: i + 1},
		}))
	}
	for _, h := range []*Store{s, derived} {
		statements := 0
		readStatementObserver = func(string) { statements++ }
		got := 0
		h.ScanUnresolvedEdgeIdentitiesBatched([]graph.EdgeKind{graph.EdgeCalls}, 100, func(batch []graph.EdgeIdentity) bool {
			got += len(batch)
			return true
		})
		h.ScanEdgesByKindsBatched([]graph.EdgeKind{graph.EdgeCalls}, 100, func(batch []*graph.Edge) bool {
			got += len(batch)
			return true
		})
		readStatementObserver = nil
		want := 2
		if h == derived {
			want = 4
		}
		require.Equal(t, want, got, "generation %d", h.viewGen)
		require.Less(t, statements, 30, "generation %d walked %d statements", h.viewGen, statements)
	}
}

// Without edges_by_generation the walk keeps its plain windows and still
// returns every row.
func TestBatchedEdgeScansWithoutGenerationIndex(t *testing.T) {
	s := openEdgeScanStore(t)
	require.NoError(t, s.AddBatchChecked(nil, []*graph.Edge{
		{From: "repo/a.go::first", To: "unresolved::A", Kind: graph.EdgeCalls, FilePath: "repo/a.go", Line: 1},
	}))
	jumpEdgeIDs(t, s, 3*edgeRowIDScanWindow)
	require.NoError(t, s.AddBatchChecked(nil, []*graph.Edge{
		{From: "repo/a.go::second", To: "unresolved::B", Kind: graph.EdgeCalls, FilePath: "repo/a.go", Line: 2},
	}))
	_, err := s.writerDB.Exec(`DROP INDEX ` + edgesByGenerationIndexName)
	require.NoError(t, err)
	require.False(t, s.edgeGenerationIndexPresent())
	got := 0
	s.ScanUnresolvedEdgeIdentitiesBatched([]graph.EdgeKind{graph.EdgeCalls}, 100, func(batch []graph.EdgeIdentity) bool {
		got += len(batch)
		return true
	})
	s.ScanEdgesByKindsBatched([]graph.EdgeKind{graph.EdgeCalls}, 100, func(batch []*graph.Edge) bool {
		got += len(batch)
		return true
	})
	require.Equal(t, 4, got)
}
