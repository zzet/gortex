package resolver

import (
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const closeStub = graph.UnresolvedMarker + "Close"

// sqliteFanOut is incomingFanOutGraph in a store that reads a key in pages.
func sqliteFanOut(t *testing.T, fanIn int) (*store_sqlite.Store, string) {
	t.Helper()
	g, changed := incomingFanOutGraph(t, fanIn)
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.AddBatch(g.AllNodes(), g.AllEdges())
	return store, changed
}

func parkedOn(g graph.Store, key string) (parked []*graph.Edge) {
	for _, edge := range g.GetInEdges(key) {
		if graph.IsUnresolvedTarget(edge.To) {
			parked = append(parked, edge)
		}
	}
	return parked
}

// One reference more than an admission takes must not leave callers unresolved.
func TestIncomingLegPastTheCeilingIsFinishedInPages(t *testing.T) {
	const fanIn = graph.MaxIncomingSourceCandidateRows + 1
	for _, entry := range []struct {
		name string
		run  func(*Resolver, string) *ResolveStats
	}{
		{"files", func(r *Resolver, file string) *ResolveStats { return r.ResolveFilesAndIncoming([]string{file}) }},
		{"file", func(r *Resolver, file string) *ResolveStats { return r.ResolveFileAndIncoming(file) }},
		{"incoming_for_file", func(r *Resolver, file string) *ResolveStats { return r.ResolveIncomingForFile(file) }},
		{"names", func(r *Resolver, _ string) *ResolveStats { return r.ResolveIncomingForNames([]string{"Close"}, nil) }},
	} {
		check := func(t *testing.T, g graph.Store, changed string, pages int) {
			logs, observed := observedResolverLogger()
			r := New(g)
			r.SetLogger(logs)
			stats := entry.run(r, changed)
			require.Empty(t, parkedOn(g, closeStub), "callers stayed unresolved")
			require.GreaterOrEqual(t, stats.Resolved, fanIn)
			require.Equal(t, pages, stats.IncomingPages)
			require.False(t, stats.IncomingAdmissionRefused)
			require.Zero(t, stats.IncomingAdmissionDropped)
			require.False(t, stats.WriteRefused)
			require.Zero(t, observed.FilterMessage("resolver: incoming stub admission refused").Len())
		}
		t.Run(entry.name+"/memory", func(t *testing.T) {
			g, changed := incomingFanOutGraph(t, fanIn)
			check(t, g, changed, 1)
		})
		if entry.name != "files" && entry.name != "names" {
			continue // the same pages, and a store of this size takes seconds
		}
		t.Run(entry.name+"/sqlite", func(t *testing.T) {
			g, changed := sqliteFanOut(t, fanIn)
			check(t, g, changed, 2)
		})
	}
}

// A save that leaves the declaration as it was attempts again only the callers
// it unlinked itself, past the ceiling too.
func TestIncomingPagesAttemptOnlyUnlinkedCallersOfAnUnchangedDeclaration(t *testing.T) {
	const fanIn, unlinked = graph.MaxIncomingSourceCandidateRows + 100, 7
	g, changed := incomingFanOutGraph(t, fanIn)
	target := changed + "::Close"
	var restubbed []*graph.Edge
	for _, edge := range parkedOn(g, closeStub)[:unlinked] {
		edge.To = target
		graph.StashRestubProvenance(edge)
		edge.To = closeStub
		restubbed = append(restubbed, edge)
	}
	r := scopedResolver(t, g)
	r.SetPriorDeclarations(map[string]DeclarationSurface{changed: DeclarationSurfaceOf(g.GetFileNodes(changed))})
	stats := r.ResolveFilesAndIncoming([]string{changed})
	for _, edge := range restubbed {
		require.Equal(t, target, edge.To, "a caller that the save unlinked stayed unresolved")
	}
	require.Len(t, parkedOn(g, closeStub), fanIn-unlinked, "references that nothing changed for were attempted again")
	require.Equal(t, unlinked+1, stats.Resolved) // and the file's own call
	require.False(t, stats.IncomingAdmissionRefused)
}

func TestIncomingPagesStayWithinTheCeiling(t *testing.T) {
	const limit = graph.MaxIncomingSourceCandidateRows
	pages := &incomingPages{graph: graph.New(), parked: []parkedKey{{"a", limit - 1}, {"b", 1}, {"c", 1}, {"d", limit + 1}, {"e", limit}}}
	var got [][]string
	for !pages.done() {
		keys, _ := pages.next()
		got = append(got, keys)
	}
	// A store without InEdgePageReader reads a key like d whole.
	require.Equal(t, [][]string{{"a", "b"}, {"c"}, {"d"}, {"e"}}, got)
}

// pageHookStore calls hook before each page of a key.
type pageHookStore struct {
	*store_sqlite.Store
	hook  func(page int)
	pages int
	// refuse makes the store refuse every resolver write.
	refuse bool
}

func (s *pageHookStore) InEdgesPage(id string, after graph.InEdgeCursor, limit int) ([]*graph.Edge, graph.InEdgeCursor, bool) {
	s.pages++
	s.hook(s.pages)
	return s.Store.InEdgesPage(id, after, limit)
}

func (s *pageHookStore) ReindexEdges(batch []graph.EdgeReindex) { s.ReindexEdgesApplied(batch) }

func (s *pageHookStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	return !s.refuse && s.Store.ReindexEdgesApplied(batch)
}

// A pass of another repository that waits for the resolve lock gets it between
// two pages, not after the last one.
func TestIncomingPagesLetAnotherPassIn(t *testing.T) {
	base, changed := sqliteFanOut(t, 2*graph.MaxIncomingSourceCandidateRows+1)
	store := &pageHookStore{Store: base}
	var gotLock atomic.Bool
	between := false
	store.hook = func(page int) {
		if page == 1 {
			started := make(chan struct{})
			go func() {
				close(started)
				store.ResolveMutex().Lock()
				gotLock.Store(true)
				store.ResolveMutex().Unlock()
			}()
			<-started
		}
		between = gotLock.Load()
	}
	stats := New(store).ResolveFilesAndIncoming([]string{changed})
	require.Equal(t, 3, stats.IncomingPages)
	require.True(t, between, "the lock was held from the first page to the last")
	require.Empty(t, parkedOn(store, closeStub))
}

// The caller learns of a write that a page could not make, and running the pass
// again finishes the leg.
func TestIncomingPagesReportARefusedWrite(t *testing.T) {
	base, changed := sqliteFanOut(t, graph.MaxIncomingSourceCandidateRows+1)
	store := &pageHookStore{Store: base}
	store.hook = func(page int) { store.refuse = page == 2 }
	r := New(store)
	stats := r.ResolveFilesAndIncoming([]string{changed})
	require.True(t, stats.WriteRefused)
	require.True(t, stats.IncomingAdmissionRefused, "an unfinished leg was reported as complete")
	require.Len(t, parkedOn(base, closeStub), 1, "the page before the refused write was lost")

	store.refuse = false
	stats = r.ResolveFilesAndIncoming([]string{changed})
	require.False(t, stats.WriteRefused)
	require.False(t, stats.IncomingAdmissionRefused)
	require.Empty(t, parkedOn(base, closeStub))
}
