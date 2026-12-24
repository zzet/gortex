package store_sqlite

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// TestRebindOutlastsTheStoresOwnIndexBuild: an index build of the store itself
// can hold the write gate for longer than the window after which a contended
// rebind is dropped. A rebind without a caller's limit waits for the end of the
// build; one with a limit still gives up there. Any other holder still runs the
// window out, also after a build.
func TestRebindOutlastsTheStoresOwnIndexBuild(t *testing.T) {
	const window = 40 * time.Millisecond

	// onWriterConnection starts run, which takes the gate and then waits for
	// the store's only writer connection until finish gives it back.
	onWriterConnection := func(run func(*Store) error) func(*testing.T, *Store) func() {
		return func(t *testing.T, s *Store) func() {
			conn, err := s.writerDB.Conn(t.Context())
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() { done <- run(s) }()
			require.Eventually(t, s.writeMu.held, 10*time.Second, time.Millisecond, "the build never took the write gate")
			return func() {
				require.NoError(t, conn.Close())
				require.NoError(t, <-done)
			}
		}
	}
	dense := bulkDroppableIndexes[0]
	builds := []struct {
		name string
		// load opens the window the rows are written in; nil writes them as usual.
		load func(*Store)
		// begin returns once the build holds the gate and cannot go on.
		begin func(*testing.T, *Store) (finish func())
	}{
		{name: "lazy index", begin: func(t *testing.T, s *Store) func() {
			_, err := s.writerDB.Exec(`DROP INDEX IF EXISTS ` + edgesByFileGenerationIndexName)
			require.NoError(t, err)
			s.forgetFileGenerationIndex()
			return onWriterConnection(func(s *Store) error { return s.buildLazyIndexOnce(context.Background()) })(t, s)
		}},
		{name: "dense index repair", begin: func(t *testing.T, s *Store) func() {
			_, err := s.writerDB.Exec(`DROP INDEX IF EXISTS ` + dense.name)
			require.NoError(t, err)
			return onWriterConnection(func(s *Store) error { return s.repairDenseIndex(context.Background(), dense) })(t, s)
		}},
		{name: "end of a first load", load: (*Store).BeginBulkLoad, begin: func(t *testing.T, s *Store) func() {
			require.NotNil(t, s.bulkConn, "the first load did not take its fast path")
			building, goOn, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			first := sync.OnceFunc(func() { close(building) })
			restore := s.SetBulkSealHookForTest(func(string) error {
				first()
				<-goOn
				return nil
			})
			go func() { done <- s.FlushBulk() }()
			<-building
			return func() {
				close(goOn)
				require.NoError(t, <-done)
				restore()
			}
		}},
	}

	const from, unresolved, target = "repo/caller.go::Caller", "unresolved::Target", "repo/target.go::Target"
	edge := graph.Edge{From: from, To: unresolved, Kind: graph.EdgeCalls, FilePath: "repo/caller.go", Line: 7, Origin: "parser"}
	bound := edge
	bound.To, bound.Origin = target, "resolver"
	edges := []graph.EdgeReindex{{Edge: &bound, OldTo: unresolved}}
	targets := []graph.UnresolvedEdgeTargetReindex{{
		Old:   graph.EdgeIdentity{From: from, To: unresolved, Kind: graph.EdgeCalls, FilePath: edge.FilePath, Line: edge.Line},
		NewTo: target,
	}}
	rebinds := []struct {
		name  string
		apply func(*Store) bool
	}{
		{"edges", func(s *Store) bool { return s.ReindexEdgesApplied(edges) }},
		{"unresolved targets", func(s *Store) bool { return s.ReindexUnresolvedEdgeTargetsApplied(targets) }},
	}

	for _, build := range builds {
		for _, rebind := range rebinds {
			t.Run(build.name+"/"+rebind.name, func(t *testing.T) {
				t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
				s, _ := openTempStore(t)
				s.stopCheckpointLoop()
				s.stopMaintenanceLane()
				if build.load != nil {
					build.load(s)
				}
				stored := edge
				s.AddBatch([]*graph.Node{
					{ID: from, Kind: graph.KindFunction, Name: "Caller", FilePath: "repo/caller.go", RepoPrefix: "repo"},
					{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "repo/target.go", RepoPrefix: "repo"},
				}, []*graph.Edge{&stored})
				restore := s.SetBusyRetryTimeoutForTest(window)
				defer restore()

				finish := sync.OnceFunc(build.begin(t, s))
				t.Cleanup(finish)
				require.False(t, s.ReindexEdgesTryApplied(edges, window/2), "a caller's limit ends the wait, whoever holds the gate")
				applied := make(chan bool, 1)
				go func() { applied <- rebind.apply(s) }()
				select {
				case got := <-applied:
					t.Fatalf("the rebind stopped waiting for the store's own index build: applied=%v", got)
				case <-time.After(5 * window):
				}
				finish()
				require.True(t, <-applied)
				requireReindexedTarget(t, s, target)

				release, err := s.HoldWriteGate(t.Context())
				require.NoError(t, err)
				defer release()
				require.False(t, rebind.apply(s), "a build that is over must not extend the wait for another holder")
				require.EqualValues(t, 1, s.RefusedRebinds(), "the store counts what it dropped, but not what ended at a caller's limit")
			})
		}
	}
}
