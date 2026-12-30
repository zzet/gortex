package resolver

import (
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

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
	g := graph.New()
	pages := &incomingPages{graph: g}
	var edges []*graph.Edge
	for i, key := range []parkedKey{{"a", limit - 1}, {"b", 1}, {"c", 1}, {"d", limit + 1}, {"e", limit}} {
		for line := range key.rows {
			edges = append(edges, &graph.Edge{From: "f", To: key.key, Kind: graph.EdgeCalls, FilePath: "f.go", Line: i*2*limit + line})
		}
		pages.owed = owe(pages.owed, key)
	}
	g.AddBatch(nil, edges)
	type page map[string]int
	var got []page
	for !pages.done() {
		keys, byKey, err := pages.next()
		require.NoError(t, err)
		for ; len(keys) > 0; keys, byKey = pages.rest() {
			rows := page{}
			for _, key := range keys {
				rows[key] = len(byKey[key])
			}
			got = append(got, rows)
		}
	}
	// This store reads d whole, and its page is cut.
	require.Equal(t, []page{{"a": limit - 1, "b": 1}, {"c": 1}, {"d": limit}, {"d": 1}, {"e": limit}}, got)
}

// countingDelta notes the size of each edge write.
type countingDelta struct {
	*graph.DeltaWriter
	writes []int
}

func (d *countingDelta) ReindexEdges(batch []graph.EdgeReindex) {
	d.writes = append(d.writes, len(batch))
	d.DeltaWriter.ReindexEdges(batch)
}

// A delta cannot read a key in pages, and no later pass goes on with it. It
// binds every caller, and still no write is larger than one admission.
func TestIncomingPagesOfADeltaAreCut(t *testing.T) {
	base, changed := sqliteFanOut(t, graph.MaxIncomingSourceCandidateRows+1)
	delta := &countingDelta{DeltaWriter: graph.NewDeltaWriter(base, nil)}
	r := New(delta)
	r.incomingBacklog.pages = 1
	stats := r.ResolveFilesAndIncoming([]string{changed})
	require.Empty(t, parkedOn(delta, closeStub))
	require.False(t, stats.IncomingAdmissionRefused)
	require.False(t, r.OwesIncoming())
	total := 0
	for _, size := range delta.writes {
		require.LessOrEqual(t, size, graph.MaxIncomingSourceCandidateRows)
		total += size
	}
	require.GreaterOrEqual(t, total, graph.MaxIncomingSourceCandidateRows+1)
}

// One pass resolves a bounded number of pages. Passes over other files of the
// repository go on where it stopped.
func TestIncomingPagesPastTheLimitWaitForTheNextPass(t *testing.T) {
	const page = graph.MaxIncomingSourceCandidateRows
	store, changed := sqliteFanOut(t, 2*page+1)
	r := New(store)
	r.incomingBacklog.pages = 1
	acquired := 0
	stats := r.ResolveFilesAndIncomingObserved([]string{changed}, func(_, _ time.Time) { acquired++ })
	require.Equal(t, 1, stats.IncomingPages)
	require.Equal(t, 2, acquired, "the lock wait of the page was not observed")
	require.True(t, stats.IncomingAdmissionRefused)
	require.Equal(t, page+1, stats.IncomingAdmissionDropped)
	require.Len(t, parkedOn(store, closeStub), page+1)
	require.True(t, r.OwesIncoming())

	// A pass that must stay short leaves the backlog alone.
	r.ResolveFilesAndIncomingObservedWithTimeout([]string{"pkg/helper.go"}, nil, time.Second)
	require.Len(t, parkedOn(store, closeStub), page+1)

	r.ResolveFilesAndIncoming([]string{"pkg/helper.go"})
	require.Len(t, parkedOn(store, closeStub), 1)
	stats = r.ResolveIncomingForNames([]string{"Other"}, nil)
	require.Empty(t, parkedOn(store, closeStub))
	require.False(t, stats.IncomingAdmissionRefused)
	require.False(t, r.OwesIncoming())
}

// What most likely binds does not wait behind a common name.
func TestIncomingPagesLinkTheRareNewNamesFirst(t *testing.T) {
	const page = graph.MaxIncomingSourceCandidateRows
	store, changed := sqliteFanOut(t, 2*page)
	rare := graph.UnresolvedMarker + "Rare"
	store.AddBatch([]*graph.Node{{ID: changed + "::Rare", Kind: graph.KindFunction, Name: "Rare", FilePath: changed}},
		[]*graph.Edge{{From: "caller/c000001.go::Caller", To: rare, Kind: graph.EdgeCalls, FilePath: "caller/c000001.go", Line: 4}})
	r := scopedResolver(t, store)
	r.incomingBacklog.pages = 1
	r.SetPriorDeclarations(map[string]DeclarationSurface{changed: {}})
	logs, seen := observedResolverLogger()
	r.SetLogger(logs)
	stats := r.ResolveFilesAndIncoming([]string{changed})
	require.Equal(t, 1, stats.IncomingPages)
	require.Empty(t, parkedOn(store, rare))
	require.Len(t, parkedOn(store, closeStub), page)
	require.True(t, r.OwesIncoming())
	require.Zero(t, seen.FilterMessage("resolver: uses of new declarations are over the limit too").Len(), "the pages come to them")
}

func TestShortPassesLeaveARefusedLegToTheNextPass(t *testing.T) {
	const fanIn = graph.MaxIncomingSourceCandidateRows + 1
	store, changed := sqliteFanOut(t, fanIn)
	r := New(store)
	stats := r.ResolveFilesAndIncomingObservedWithTimeout([]string{changed}, nil, time.Second)
	require.Zero(t, stats.IncomingPages)
	require.True(t, stats.IncomingAdmissionRefused)
	require.Len(t, parkedOn(store, closeStub), fanIn)
	r.ResolveFilesAndIncoming([]string{"pkg/helper.go"})
	require.Empty(t, parkedOn(store, closeStub))
}

func TestWholeGraphPassSettlesTheIncomingBacklog(t *testing.T) {
	store, changed := sqliteFanOut(t, graph.MaxIncomingSourceCandidateRows+1)
	r := New(store)
	r.ResolveFilesAndIncomingObservedWithTimeout([]string{changed}, nil, time.Second)
	require.True(t, r.OwesIncoming())
	r.ResolveAll()
	require.False(t, r.OwesIncoming())
	require.Empty(t, parkedOn(store, closeStub))
}

// An owed key that is owed again goes one whole round from where it stands.
func TestOwedKeyRounds(t *testing.T) {
	at := func(row int64) graph.InEdgeCursor { return graph.InEdgeCursor{Kind: graph.EdgeCalls, Row: row} }
	owed := owe(nil, parkedKey{"a", 30})
	require.True(t, owed[0].passed(at(10), 10, true))
	owed = owe(owed, parkedKey{"a", 31})
	require.Len(t, owed, 1)
	key := &owed[0]
	require.Equal(t, at(10), key.at)
	require.True(t, key.passed(at(20), 10, true))
	require.True(t, key.passed(at(31), 11, false), "the round ended before the part it had skipped")
	require.Equal(t, graph.InEdgeCursor{}, key.at)
	require.True(t, key.passed(at(9), 9, true))
	require.False(t, key.passed(at(10), 1, true))
}

// A save that changed no declaration reads none of the waiting references of a
// common name, only the callers it unlinked.
func TestIncomingPagesOfAnUnchangedDeclarationAreNotRead(t *testing.T) {
	const fanIn, unlinked = graph.MaxIncomingSourceCandidateRows + 1, 7
	base, changed := sqliteFanOut(t, fanIn)
	target := changed + "::Close"
	var batch []graph.EdgeReindex
	for _, edge := range parkedOn(base, closeStub)[:unlinked] {
		edge.To = target
		graph.StashRestubProvenance(edge)
		edge.To = closeStub
		batch = append(batch, graph.EdgeReindex{Edge: edge, OldTo: closeStub})
	}
	base.ReindexEdges(batch)
	store := &pageHookStore{Store: base, hook: func(int) {}}
	r := scopedResolver(t, store)
	prior := map[string]DeclarationSurface{changed: DeclarationSurfaceOf(base.GetFileNodes(changed))}
	for _, bound := range []int{unlinked, 0} { // the second save unlinks nothing
		r.SetPriorDeclarations(prior)
		stats := r.ResolveFilesAndIncoming([]string{changed})
		require.False(t, stats.IncomingAdmissionRefused)
		require.Zero(t, store.pages, "the whole list was read")
		require.Equal(t, min(bound, 1), stats.IncomingPages)
		require.Len(t, parkedOn(base, closeStub), fanIn-unlinked)
		require.NotNil(t, stats.IncomingEvidence())
		require.False(t, stats.IncomingEvidence().covers(closeStub), "nothing changed for this name")
	}
}

// A read that fails must not count as the end of the list.
func TestIncomingPagesReportAFailedRead(t *testing.T) {
	const page = graph.MaxIncomingSourceCandidateRows
	base, changed := sqliteFanOut(t, page+1)
	store := &pageHookStore{Store: base}
	store.hook = func(n int) { store.fail = n == 2 }
	r := New(store)
	stats := r.ResolveFilesAndIncoming([]string{changed})
	require.True(t, stats.IncomingAdmissionRefused, "an unfinished leg was reported as complete")
	require.Len(t, parkedOn(base, closeStub), 1)
	require.True(t, r.OwesIncoming())
	r.ResolveFilesAndIncoming([]string{"pkg/helper.go"})
	require.Empty(t, parkedOn(base, closeStub))
	require.False(t, r.OwesIncoming())
}

// The same for the read of what a save unlinked on an unchanged declaration.
func TestIncomingPagesOweUnlinkedCallersOfAFailedRead(t *testing.T) {
	base, changed := sqliteFanOut(t, graph.MaxIncomingSourceCandidateRows+1)
	edge := parkedOn(base, closeStub)[0]
	edge.To = changed + "::Close"
	graph.StashRestubProvenance(edge)
	edge.To = closeStub
	base.ReindexEdges([]graph.EdgeReindex{{Edge: edge, OldTo: closeStub}})
	store := &pageHookStore{Store: base, hook: func(int) {}, failRestubbed: true}
	r := scopedResolver(t, store)
	r.SetPriorDeclarations(map[string]DeclarationSurface{changed: DeclarationSurfaceOf(base.GetFileNodes(changed))})
	stats := r.ResolveFilesAndIncoming([]string{changed})
	require.True(t, stats.IncomingAdmissionRefused)
	require.True(t, r.OwesIncoming())
	require.True(t, stats.IncomingEvidence().covers(closeStub), "the cross-repo pass would skip the callers")
	r.ResolveFilesAndIncoming([]string{"pkg/helper.go"})
	require.Empty(t, parkedOn(base, closeStub))
	require.False(t, r.OwesIncoming())
}

// The cross-repository pass takes over what the pass of the repository learned.
func TestCrossRepoPagesFollowTheEvidence(t *testing.T) {
	const page = graph.MaxIncomingSourceCandidateRows
	store, changed := sqliteFanOut(t, 2*page+1)
	backlog := NewIncomingBacklog()
	backlog.pages = 2
	run := func(files []string, evidence *IncomingEvidence) {
		cr := NewCrossRepo(store)
		cr.SetIncomingBacklog(backlog)
		cr.SetMutation("target", evidence)
		require.False(t, cr.ResolveMutationFrontiers(files, files, files).WriteRefused)
	}
	run([]string{changed}, &IncomingEvidence{changed: map[string]struct{}{"unresolved::Other": {}}})
	require.Len(t, parkedOn(store, closeStub), 2*page+1, "references that nothing changed for were attempted")
	require.False(t, backlog.Owes("target"))

	run([]string{changed}, &IncomingEvidence{changed: map[string]struct{}{closeStub: {}}})
	require.Len(t, parkedOn(store, closeStub), 1)
	require.True(t, backlog.Owes("target"))
	require.False(t, backlog.Owes("other"))
	run([]string{"pkg/helper.go"}, nil)
	require.Empty(t, parkedOn(store, closeStub))
	require.False(t, backlog.Owes("target"))
}

// pageHookStore calls hook before each page of a key.
type pageHookStore struct {
	*store_sqlite.Store
	hook  func(page int)
	pages int
	// refuse makes the store refuse every resolver write, fail every page read.
	refuse, fail, failRestubbed bool
}

func (s *pageHookStore) InEdgesPage(id string, after graph.InEdgeCursor, limit int) ([]*graph.Edge, graph.InEdgeCursor, bool, error) {
	s.pages++
	s.hook(s.pages)
	if s.fail {
		return nil, after, true, errors.New("store closed")
	}
	return s.Store.InEdgesPage(id, after, limit)
}

func (s *pageHookStore) ReindexEdges(batch []graph.EdgeReindex) { s.ReindexEdgesApplied(batch) }

func (s *pageHookStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	return !s.refuse && s.Store.ReindexEdgesApplied(batch)
}

// Cancellation on a page must finish its writes, save the cursor of the
// next page and let a later unrelated pass pay down that debt.
func TestIncomingPagesStopAfterCurrentPage(t *testing.T) {
	const page = graph.MaxIncomingSourceCandidateRows
	for _, leg := range []string{"same", "cross"} {
		t.Run(leg, func(t *testing.T) {
			base, changed := sqliteFanOut(t, page+1)
			stopped := false
			store := &pageHookStore{Store: base, hook: func(int) { stopped = true }}
			backlog := NewIncomingBacklog()
			files := []string{changed}
			stop := func() bool { return stopped }
			var resume func()
			if leg == "same" {
				r := New(store)
				r.SetIncomingBacklog(backlog)
				r.SetRetryBridgeRepoPrefix("target")
				stats := r.ResolveFilesAndIncomingUntil(files, nil, 0, stop)
				require.True(t, stats.IncomingAdmissionRefused)
				require.Equal(t, 1, stats.IncomingAdmissionDropped)
				resume = func() { r.ResolveFilesAndIncoming([]string{"pkg/helper.go"}) }
			} else {
				cr := NewCrossRepo(store)
				cr.SetIncomingBacklog(backlog)
				cr.SetMutation("target", nil)
				cr.ResolveMutationFrontiersUntil(files, files, files, nil, 0, stop)
				resume = func() { cr.ResolveFilesAndIncoming([]string{"pkg/helper.go"}) }
			}
			require.Len(t, parkedOn(store, closeStub), 1)
			require.True(t, backlog.Owes("target"))
			resume()
			require.Empty(t, parkedOn(store, closeStub))
			require.False(t, backlog.Owes("target"))
		})
	}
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

func (s *pageHookStore) RestubbedInEdges(nodeIDs []string, limit int) ([]*graph.Edge, error) {
	if s.failRestubbed {
		return nil, errors.New("store closed")
	}
	return s.Store.RestubbedInEdges(nodeIDs, limit)
}
