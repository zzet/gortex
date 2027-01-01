package resolver

import (
	"fmt"
	"iter"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// ResolveIncomingForNames is the receipt-exact eviction companion: it must
// reach pending references parked under BOTH stub forms (bare and
// repo-prefixed) for a name no frontier file declares anymore.
func TestResolveIncomingForNamesRebindsBothStubForms(t *testing.T) {
	bare := &graph.Edge{From: "repo/c.go::CallerA", To: graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: "repo/c.go", Line: 3}
	prefixed := &graph.Edge{From: "repo/d.go::CallerB", To: "repo::" + graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: "repo/d.go", Line: 4}
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "repo/c.go::CallerA", Kind: graph.KindFunction, Name: "CallerA", FilePath: "repo/c.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/d.go::CallerB", Kind: graph.KindFunction, Name: "CallerB", FilePath: "repo/d.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/b.go::Target", Kind: graph.KindFunction, Name: "Target", FilePath: "repo/b.go", RepoPrefix: "repo", Language: "go"},
	}, []*graph.Edge{bare, prefixed})

	r := New(g)
	stats := r.ResolveIncomingForNames([]string{"Target"}, []string{"repo"})

	if bare.To != "repo/b.go::Target" {
		t.Fatalf("bare-stub edge target = %q, want repo/b.go::Target", bare.To)
	}
	if prefixed.To != "repo/b.go::Target" {
		t.Fatalf("prefixed-stub edge target = %q, want repo/b.go::Target", prefixed.To)
	}
	if stats == nil {
		t.Fatal("nil stats")
	}
}

func TestResolveIncomingForNamesEmptyInputsAreNoOps(t *testing.T) {
	r := New(graph.New())
	if stats := r.ResolveIncomingForNames(nil, []string{"repo"}); stats == nil {
		t.Fatal("nil stats for empty names")
	}
	if stats := r.ResolveIncomingForNames([]string{""}, nil); stats == nil {
		t.Fatal("nil stats for blank name")
	}
}

// Member references park under the wildcard stub forms
// (`unresolved::*.<Name>` and `<repo>::unresolved::*.<Name>`) — the other two
// of graph.UnresolvedNameCandidateIDs' four name-owned forms. The names pass
// must enumerate them too, or member references outside every receipt file
// frontier stay pending forever once the whole-graph fallback is gone.
func TestResolveIncomingForNamesRebindsWildcardMemberStubs(t *testing.T) {
	bare := &graph.Edge{From: "repo/c.go::CallerA", To: graph.UnresolvedMarker + "*.Target", Kind: graph.EdgeCalls, FilePath: "repo/c.go", Line: 3}
	prefixed := &graph.Edge{From: "repo/d.go::CallerB", To: "repo::" + graph.UnresolvedMarker + "*.Target", Kind: graph.EdgeCalls, FilePath: "repo/d.go", Line: 4}
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "repo/c.go::CallerA", Kind: graph.KindFunction, Name: "CallerA", FilePath: "repo/c.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/d.go::CallerB", Kind: graph.KindFunction, Name: "CallerB", FilePath: "repo/d.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/b.go::T.Target", Kind: graph.KindMethod, Name: "Target", QualName: "T.Target", FilePath: "repo/b.go", RepoPrefix: "repo", Language: "go"},
	}, []*graph.Edge{bare, prefixed})

	r := New(g)
	r.ResolveIncomingForNames([]string{"Target"}, []string{"repo"})

	if bare.To != "repo/b.go::T.Target" {
		t.Fatalf("bare wildcard-stub edge target = %q, want repo/b.go::T.Target", bare.To)
	}
	if prefixed.To != "repo/b.go::T.Target" {
		t.Fatalf("prefixed wildcard-stub edge target = %q, want repo/b.go::T.Target", prefixed.To)
	}
}

// A wildcard member stub with two same-name method candidates on different
// receivers must stay parked: the names pass runs resolveEdge with its gates
// unchanged, so a still-ambiguous member reference binds no differently than
// it would on any other pass. Paired with the wildcard-rebind test above,
// this pins that enumerating the wildcard forms adds reach, not laxity.
func TestResolveIncomingForNamesAmbiguousWildcardStaysUnresolved(t *testing.T) {
	pending := &graph.Edge{From: "repo/c.go::Caller", To: graph.UnresolvedMarker + "*.Target", Kind: graph.EdgeCalls, FilePath: "repo/c.go", Line: 3}
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "repo/c.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repo/c.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/x/a.go::X.Target", Kind: graph.KindMethod, Name: "Target", QualName: "X.Target", FilePath: "repo/x/a.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/y/b.go::Y.Target", Kind: graph.KindMethod, Name: "Target", QualName: "Y.Target", FilePath: "repo/y/b.go", RepoPrefix: "repo", Language: "go"},
	}, []*graph.Edge{pending})

	r := New(g)
	r.ResolveIncomingForNames([]string{"Target"}, []string{"repo"})

	if !graph.IsUnresolvedTarget(pending.To) {
		t.Fatalf("ambiguous member reference bound to %q, must stay parked", pending.To)
	}
}

// incomingNamesCountingStore records every GetInEdgesByNodeIDs batch so a
// test can assert how often the pending frontier is materialized.
type incomingNamesCountingStore struct {
	graph.Store
	inEdgeBatches [][]string
}

func (s *incomingNamesCountingStore) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.inEdgeBatches = append(s.inEdgeBatches, append([]string(nil), ids...))
	return s.Store.GetInEdgesByNodeIDs(ids)
}

// The successful path must not pay for the pending frontier twice: the
// probe's materialized read is the same batch the resolution helper needs,
// so the stub-key batch may hit the store exactly once. On SQLite the
// duplicate read doubled both time and allocations at scale.
func TestResolveIncomingForNamesHitPathReadsPendingEdgesOnce(t *testing.T) {
	bare := &graph.Edge{From: "repo/c.go::CallerA", To: graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: "repo/c.go", Line: 3}
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "repo/c.go::CallerA", Kind: graph.KindFunction, Name: "CallerA", FilePath: "repo/c.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/b.go::Target", Kind: graph.KindFunction, Name: "Target", FilePath: "repo/b.go", RepoPrefix: "repo", Language: "go"},
	}, []*graph.Edge{bare})

	store := &incomingNamesCountingStore{Store: g}
	r := New(store)
	r.ResolveIncomingForNames([]string{"Target"}, []string{"repo"})

	if bare.To != "repo/b.go::Target" {
		t.Fatalf("hit-path edge target = %q, want repo/b.go::Target", bare.To)
	}
	stubBatches := 0
	for _, batch := range store.inEdgeBatches {
		for _, id := range batch {
			if id == graph.UnresolvedMarker+"Target" {
				stubBatches++
				break
			}
		}
	}
	if stubBatches != 1 {
		t.Fatalf("stub-key frontier materialized %d times, want exactly 1", stubBatches)
	}
}

// The receipt consumers call the names pass on every apply, usually with no
// pending edge parked under any requested name. That call must cost a probe,
// not a graph-wide index build - this benchmark is the regression guard for
// the probe-first fast path.
// BenchmarkResolveIncomingForNamesPending guards the hit path: pending
// edges parked under the requested name must be materialized from the store
// exactly once per call. The two candidates keep every edge legitimately
// ambiguous, so each iteration repeats the same full read-and-refuse work
// instead of draining the frontier on the first pass.
func BenchmarkResolveIncomingForNamesPending(b *testing.B) {
	g := graph.New()
	nodes := []*graph.Node{
		{ID: "repo/x/a.go::X.Target", Kind: graph.KindMethod, Name: "Target", QualName: "X.Target", FilePath: "repo/x/a.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/y/b.go::Y.Target", Kind: graph.KindMethod, Name: "Target", QualName: "Y.Target", FilePath: "repo/y/b.go", RepoPrefix: "repo", Language: "go"},
	}
	edges := make([]*graph.Edge, 0, 2000)
	for i := 0; i < 2000; i++ {
		caller := fmt.Sprintf("repo/c%d.go::Caller%d", i, i)
		nodes = append(nodes, &graph.Node{
			ID: caller, Kind: graph.KindFunction, Name: fmt.Sprintf("Caller%d", i),
			FilePath: fmt.Sprintf("repo/c%d.go", i), RepoPrefix: "repo", Language: "go",
		})
		edges = append(edges, &graph.Edge{
			From: caller, To: graph.UnresolvedMarker + "*.Target", Kind: graph.EdgeCalls,
			FilePath: fmt.Sprintf("repo/c%d.go", i), Line: 3,
		})
	}
	g.AddBatch(nodes, edges)
	r := New(g)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.ResolveIncomingForNames([]string{"Target"}, []string{"repo"})
	}
}

func BenchmarkResolveIncomingForNamesNoPending(b *testing.B) {
	g := graph.New()
	nodes := make([]*graph.Node, 0, 2000)
	for i := 0; i < 2000; i++ {
		nodes = append(nodes, &graph.Node{
			ID:         fmt.Sprintf("repo/f%d.go::Fn%d", i, i),
			Kind:       graph.KindFunction,
			Name:       fmt.Sprintf("Fn%d", i),
			FilePath:   fmt.Sprintf("repo/f%d.go", i),
			RepoPrefix: "repo",
			Language:   "go",
		})
	}
	g.AddBatch(nodes, nil)
	r := New(g)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.ResolveIncomingForNames([]string{"NoSuchName"}, []string{"repo"})
	}
}

// The no-pending fast path still pays one probe read whose batch is
// len(names) x 4 stub forms x len(prefixes), and the single-name benchmark
// above cannot see that. This is the shape the receipt consumers actually
// produced before the name pass narrowed to evicted names: a whole batch of
// added definitions, each contributing a Name and a QualName, against every
// tracked repository prefix. It exists so the probe's cost stays a function of
// the evictions and not of the batch.
func BenchmarkResolveIncomingForNamesNoPendingManyNames(b *testing.B) {
	g := graph.New()
	nodes := make([]*graph.Node, 0, 4000)
	edges := make([]*graph.Edge, 0, 4000)
	for i := 0; i < 4000; i++ {
		caller := fmt.Sprintf("repo/c%d.go::Caller%d", i, i)
		nodes = append(nodes, &graph.Node{
			ID: caller, Kind: graph.KindFunction, Name: fmt.Sprintf("Caller%d", i),
			FilePath: fmt.Sprintf("repo/c%d.go", i), RepoPrefix: "repo", Language: "go",
		})
		edges = append(edges, &graph.Edge{
			From: caller, To: graph.UnresolvedMarker + fmt.Sprintf("Pending%d", i), Kind: graph.EdgeCalls,
			FilePath: fmt.Sprintf("repo/c%d.go", i), Line: 3,
		})
	}
	g.AddBatch(nodes, edges)
	r := New(g)

	names := make([]string, 0, 2000)
	for i := 0; i < 1000; i++ {
		names = append(names, fmt.Sprintf("Added%d", i), fmt.Sprintf("pkg.Added%d", i))
	}
	prefixes := make([]string, 0, 20)
	for i := 0; i < 20; i++ {
		prefixes = append(prefixes, fmt.Sprintf("repo%d", i))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.ResolveIncomingForNames(names, prefixes)
	}
}

// The batched file frontier is the third stub-key builder, and it owns the
// incoming leg of every incremental resolve. A definition a frontier file
// declares must have its pending references reached under all four name-owned
// forms, exactly as the names pass does: the wildcard member forms are how a
// member reference with an unknown receiver parks, and a file pass that
// enumerates only the bare forms strands them until the next whole-graph
// resolve. This is what lets the names pass narrow to evicted names.
func TestResolveFilesAndIncomingRebindsWildcardMemberStubs(t *testing.T) {
	bare := &graph.Edge{From: "repo/c.go::CallerA", To: graph.UnresolvedMarker + "*.Target", Kind: graph.EdgeCalls, FilePath: "repo/c.go", Line: 3}
	prefixed := &graph.Edge{From: "repo/d.go::CallerB", To: "repo::" + graph.UnresolvedMarker + "*.Target", Kind: graph.EdgeCalls, FilePath: "repo/d.go", Line: 4}
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "repo/c.go::CallerA", Kind: graph.KindFunction, Name: "CallerA", FilePath: "repo/c.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/d.go::CallerB", Kind: graph.KindFunction, Name: "CallerB", FilePath: "repo/d.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "repo/b.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/b.go::T.Target", Kind: graph.KindMethod, Name: "Target", QualName: "T.Target", FilePath: "repo/b.go", RepoPrefix: "repo", Language: "go"},
	}, []*graph.Edge{bare, prefixed})

	New(g).ResolveFilesAndIncoming([]string{"repo/b.go"})

	if bare.To != "repo/b.go::T.Target" {
		t.Fatalf("bare wildcard-stub edge target = %q, want repo/b.go::T.Target", bare.To)
	}
	if prefixed.To != "repo/b.go::T.Target" {
		t.Fatalf("prefixed wildcard-stub edge target = %q, want repo/b.go::T.Target", prefixed.To)
	}
}

// The laxity control for the widened file frontier, mirroring the names-pass
// pair: two same-name methods on different receivers keep a wildcard member
// stub parked. Enumerating the wildcard forms adds reach, not laxity.
func TestResolveFilesAndIncomingAmbiguousWildcardStaysUnresolved(t *testing.T) {
	pending := &graph.Edge{From: "repo/c.go::Caller", To: graph.UnresolvedMarker + "*.Target", Kind: graph.EdgeCalls, FilePath: "repo/c.go", Line: 3}
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "repo/c.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repo/c.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/x/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "repo/x/a.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/x/a.go::X.Target", Kind: graph.KindMethod, Name: "Target", QualName: "X.Target", FilePath: "repo/x/a.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/y/b.go::Y.Target", Kind: graph.KindMethod, Name: "Target", QualName: "Y.Target", FilePath: "repo/y/b.go", RepoPrefix: "repo", Language: "go"},
	}, []*graph.Edge{pending})

	New(g).ResolveFilesAndIncoming([]string{"repo/x/a.go"})

	if pending.To != graph.UnresolvedMarker+"*.Target" {
		t.Fatalf("ambiguous wildcard-stub edge target = %q, want it to stay parked", pending.To)
	}
}

// namesScopeStore records the repository scopes the directory index is read
// with.
type namesScopeStore struct {
	graph.Store
	scopes [][]string
}

func (s *namesScopeStore) FileNodeIdentitiesSeq(repoPrefixes []string) iter.Seq[graph.FileNodeIdentity] {
	s.scopes = append(s.scopes, append([]string(nil), repoPrefixes...))
	if repoPrefixes == nil {
		s.scopes[len(s.scopes)-1] = nil
	}
	return graph.FileNodeIdentitiesSeq(s.Store, repoPrefixes)
}

// The names pass builds its indexes for the references it resolves: their
// repository, never a graph-wide index over every tracked repository (tens of
// seconds per renamed declaration on a large store).
func TestResolveIncomingForNamesBuildsIndexesForItsReferences(t *testing.T) {
	bare := &graph.Edge{From: "repo/c.go::CallerA", To: graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: "repo/c.go", Line: 3}
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "repo/c.go", Kind: graph.KindFile, Name: "c.go", FilePath: "repo/c.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "repo/b.go", RepoPrefix: "repo", Language: "go"},
		{ID: "other/o.go", Kind: graph.KindFile, Name: "o.go", FilePath: "other/o.go", RepoPrefix: "other", Language: "go"},
		{ID: "repo/c.go::CallerA", Kind: graph.KindFunction, Name: "CallerA", FilePath: "repo/c.go", RepoPrefix: "repo", Language: "go"},
		{ID: "repo/b.go::Target", Kind: graph.KindFunction, Name: "Target", FilePath: "repo/b.go", RepoPrefix: "repo", Language: "go"},
	}, []*graph.Edge{bare})
	store := &namesScopeStore{Store: g}
	New(store).ResolveIncomingForNames([]string{"Target"}, []string{"repo"})
	if bare.To != "repo/b.go::Target" {
		t.Fatalf("edge target = %q, want repo/b.go::Target", bare.To)
	}
	for _, scope := range store.scopes {
		if scope == nil {
			t.Fatalf("the names pass read the directory index graph-wide: %v", store.scopes)
		}
		for _, prefix := range scope {
			if prefix != "repo" {
				t.Fatalf("the names pass read another repository's directory index: %v", store.scopes)
			}
		}
	}
}

func waitingFunc(file, name string) *graph.Node {
	return &graph.Node{ID: file + "::" + name, Kind: graph.KindFunction, Name: name, FilePath: file, RepoPrefix: graph.RepoPrefixOfID(file), Language: "go"}
}

// boundFilesPasses are the two passes of a save that try references waiting for
// a name. They run here for a save of repo/a.go that leaves Kept as it was and
// takes Target, Moved and Gone away.
var boundFilesPasses = []struct {
	name string
	run  func(*Resolver) *ResolveStats
}{
	{"over the file", func(r *Resolver) *ResolveStats {
		r.SetPriorDeclarations(map[string]DeclarationSurface{"repo/a.go": DeclarationSurfaceOf([]*graph.Node{
			waitingFunc("repo/a.go", "Kept"), waitingFunc("repo/a.go", "Target"), waitingFunc("repo/a.go", "Moved"), waitingFunc("repo/a.go", "Gone"),
		})})
		return r.ResolveFilesAndIncoming([]string{"repo/a.go"})
	}},
	{"over the names", func(r *Resolver) *ResolveStats {
		return r.ResolveIncomingForNames([]string{"Target", "Moved", "Gone"}, []string{"repo"})
	}},
}

// A save hands on the files its passes wrote at. Both passes list the file of
// every waiting reference they bound, in any repository, also of one that is
// back at the target it held before the save, which ReboundFiles leaves out
// although its edge was written. One bound to something in the saved file is
// found from there. Listing those would list every file that refers to it.
func TestBoundFilesListsTheFileOfEveryBoundReference(t *testing.T) {
	for _, pass := range boundFilesPasses {
		t.Run(pass.name, func(t *testing.T) {
			g := graph.New()
			g.AddBatch([]*graph.Node{
				waitingFunc("repo/a.go", "Kept"), waitingFunc("repo/b.go", "Target"), waitingFunc("other/b.go", "Moved"),
				waitingFunc("repo/back.go", "Caller"), waitingFunc("repo/new.go", "Caller"), waitingFunc("repo/open.go", "Caller"),
				waitingFunc("repo/kept.go", "Caller"), waitingFunc("other/c.go", "Caller"),
			}, []*graph.Edge{
				restubbedCall("repo/back.go::Caller", "repo/back.go", 3, "Target", "repo/b.go::Target", "", 0),
				restubbedCall("repo/kept.go::Caller", "repo/kept.go", 3, "Kept", "repo/a.go::Kept", "", 0),
				{From: "repo/new.go::Caller", To: graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: "repo/new.go", Line: 4},
				{From: "repo/open.go::Caller", To: graph.UnresolvedMarker + "Gone", Kind: graph.EdgeCalls, FilePath: "repo/open.go", Line: 5},
				{From: "other/c.go::Caller", To: graph.UnresolvedMarker + "Moved", Kind: graph.EdgeCalls, FilePath: "other/c.go", Line: 6},
			})
			stats := pass.run(New(g))
			if _, rebound := stats.ReboundFiles["repo/back.go"]; rebound {
				t.Fatal("ReboundFiles lists a reference that is back at its old target: this test no longer shows the difference")
			}
			kept := storedOutEdge(t, g, "repo/kept.go::Caller", graph.EdgeCalls)
			if bound := kept.To == "repo/a.go::Kept"; bound != (pass.name == "over the file") {
				t.Fatalf("the reference to the saved file has the target %q: this test no longer shows that it is left out", kept.To)
			}
			files, complete := stats.BoundFiles()
			if want := []string{"other/c.go", "repo/back.go", "repo/new.go"}; !complete || !slices.Equal(files, want) {
				t.Fatalf("files of the bound references = %v (complete: %v), want %v", files, complete, want)
			}
		})
	}
}

// The list is not complete, and says so, when the pass wrote or left to write
// something at a file it cannot name. A save must then reckon with every file.
func TestBoundFilesSaysWhenItMissesAFile(t *testing.T) {
	for _, tc := range []struct {
		name     string
		file     string
		refuse   bool
		before   func(*Resolver)
		complete bool
	}{
		{name: "nothing is missed", file: "repo/c.go", complete: true},
		{name: "a bound reference has no file"},
		{name: "the write was refused", file: "repo/c.go", refuse: true},
		{name: "an earlier pass left a target to write", file: "repo/c.go", before: func(r *Resolver) {
			r.InheritPendingGuardReverts([]PendingGuardRevert{{Reindexes: []graph.EdgeReindex{{
				Edge:  &graph.Edge{From: "repo/old.go::Caller", To: graph.UnresolvedMarker + "Decoy", Kind: graph.EdgeCalls, FilePath: "repo/old.go", Line: 8},
				OldTo: "repo/decoy.go::Decoy",
			}}}})
		}},
		{name: "an earlier pass left a source to write", file: "repo/c.go", before: func(r *Resolver) {
			r.InheritPendingPlaceholderRepoints([]graph.PlaceholderRepoint{
				{OldFrom: graph.UnresolvedMarker + "Other", FilePath: "repo/old.go", Line: 5, NewFrom: "repo/b.go::Other"},
			})
		}},
	} {
		for _, pass := range boundFilesPasses {
			t.Run(tc.name+"/"+pass.name, func(t *testing.T) {
				store := &refusingReindexStore{Store: openIdentitySQLite(t).(*store_sqlite.Store)}
				if tc.refuse {
					store.refuseFunc = func(int, []graph.EdgeReindex) bool { return true }
				}
				store.AddBatch([]*graph.Node{waitingFunc("repo/c.go", "Caller"), waitingFunc("repo/b.go", "Target")}, []*graph.Edge{
					{From: "repo/c.go::Caller", To: graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: tc.file, Line: 3},
				})
				r := New(store)
				if tc.before != nil {
					tc.before(r)
				}
				if files, complete := pass.run(r).BoundFiles(); complete != tc.complete {
					t.Fatalf("list %v called complete: %v, want %v", files, complete, tc.complete)
				}
			})
		}
	}
	for what, stats := range map[string]*ResolveStats{
		"dropped a file": {boundKnown: true, DroppedFiles: []string{"repo/c.go"}},
		"keeps no list":  {},
		"did not run":    nil,
	} {
		if _, complete := stats.BoundFiles(); complete {
			t.Errorf("the list of a pass that %s is called complete", what)
		}
	}
}

// When a target is deleted in one batch (clearing restub_* and leaving
// FormerTargetMeta) and restored in a later batch, regaining the former target
// must classify the caller in RestoredFiles instead of ReboundFiles.
func TestRestoredFilesIncludesFormerTargetRegain(t *testing.T) {
	target := waitingFunc("repo/target.go", "Target")
	caller := waitingFunc("repo/caller.go", "Caller")
	edge := &graph.Edge{
		From:       caller.ID,
		To:         target.ID,
		Kind:       graph.EdgeCalls,
		FilePath:   caller.FilePath,
		Line:       3,
		Origin:     graph.OriginASTResolved,
		Confidence: 0.9,
	}
	marks := NewTargetMarks([]*graph.Node{target}, nil)
	graph.StashRestubProvenance(edge)
	marks.Note(edge, target)
	edge.To = graph.UnresolvedMarker + "Target"
	// Simulate the end of the delete batch: restub stash is dropped and the
	// target is preserved only in FormerTargetMeta.
	graph.RestoreRestubProvenance(edge)
	if graph.HasRestubProvenance(edge) {
		t.Fatal("expected restub stash to be cleared before restore batch")
	}
	if len(graph.FormerTargets(edge)) == 0 {
		t.Fatal("expected FormerTargetMeta to preserve the deleted target")
	}

	g := graph.New()
	g.AddBatch([]*graph.Node{caller, target}, []*graph.Edge{edge})
	stats := New(g).ResolveIncomingForNames([]string{"Target"}, []string{"repo"})
	if _, restored := stats.RestoredFiles[caller.FilePath]; !restored {
		t.Fatalf("RestoredFiles = %v, want %q", stats.RestoredFiles, caller.FilePath)
	}
	if _, rebound := stats.ReboundFiles[caller.FilePath]; rebound {
		t.Fatalf("ReboundFiles = %v, must not include restored caller %q", stats.ReboundFiles, caller.FilePath)
	}
}
