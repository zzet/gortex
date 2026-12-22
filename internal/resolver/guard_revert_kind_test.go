package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
)

// The extractor emits a callable used as a value (`h.Handle` passed, not
// called) as `reads`; binding it to a method or function turns it into
// `references`. When the cross-package guard takes that bind back, the edge
// must get the extractor's kind back too: kind is part of a stored edge's
// identity, so a leftover `references` is a row a whole index never writes.

const (
	revertCaller = "pkg/a/a.go::Caller"
	revertLine   = 5
)

var revertBackends = map[string]func(*testing.T) graph.Store{
	"memory": func(*testing.T) graph.Store { return graph.New() },
	"sqlite": openIdentitySQLite,
}

// revertPasses are the entry points that end in the guard: the whole graph,
// the caller's own file, and the files declaring the candidates.
var revertPasses = map[string]func(*Resolver) *ResolveStats{
	"whole": func(r *Resolver) *ResolveStats { return r.ResolveAll() },
	"file":  func(r *Resolver) *ResolveStats { return r.ResolveFile("pkg/a/a.go") },
	"incoming": func(r *Resolver) *ResolveStats {
		return r.ResolveFilesAndIncoming([]string{"pkg/b/b.go", "pkg/c/c.go"})
	},
}

func forEachRevertPass(t *testing.T, test func(t *testing.T, g graph.Store, pass func(*Resolver) *ResolveStats)) {
	for backend, open := range revertBackends {
		for scope, pass := range revertPasses {
			t.Run(backend+"/"+scope, func(t *testing.T) { test(t, open(t), pass) })
		}
	}
}

// siteEdge is the caller's one reference. The receiver type names nothing in
// the repository, so a lone method of the name is a guess the guard may revert.
func siteEdge(kind graph.EdgeKind, to string) *graph.Edge {
	return &graph.Edge{From: revertCaller, To: to, Kind: kind, FilePath: "pkg/a/a.go", Line: revertLine,
		Meta: map[string]any{"receiver_type": "Conn"}}
}

func handleMethod(file string) *graph.Node {
	return &graph.Node{ID: file + "::T.Handle", Kind: graph.KindMethod, Name: "Handle", FilePath: file,
		Language: "go", StartLine: 10, Meta: map[string]any{"receiver": "T"}}
}

// onlySiteRow re-reads the caller's reference and fails when the site holds
// a second row, such as one left under the other kind.
func onlySiteRow(t *testing.T, g graph.Store) *graph.Edge {
	t.Helper()
	rows := g.GetOutEdges(revertCaller)
	require.Len(t, rows, 1, "the site holds one row")
	return rows[0]
}

func assertReverted(t *testing.T, g graph.Store, kind graph.EdgeKind, to, abandoned string) {
	t.Helper()
	got := onlySiteRow(t, g)
	require.Equal(t, true, got.Meta["guard_reverted"], "the guard must have reverted this bind, got %s -> %s", got.Kind, got.To)
	assert.Equal(t, to, got.To)
	assert.Equal(t, kind, got.Kind, "a reverted edge has the kind the extractor gave it")
	assert.NotContains(t, got.Meta, PromotedReadMeta, "a reverted edge is no longer a promoted read")
	assert.Empty(t, g.GetInEdges(abandoned), "nothing points at the abandoned target")
}

func TestGuardRevertRestoresTheExtractedKind(t *testing.T) {
	for _, shape := range []struct{ name, to, target string }{
		{"member", "unresolved::*.Handle", "pkg/b/b.go::T.Handle"},
		{"bare", "unresolved::Target", "pkg/b/b.go::Target"},
	} {
		// references and calls are the controls: no bind changes their kind.
		for _, kind := range []graph.EdgeKind{graph.EdgeReads, graph.EdgeReferences, graph.EdgeCalls} {
			t.Run(shape.name+"/"+string(kind), func(t *testing.T) {
				forEachRevertPass(t, func(t *testing.T, g graph.Store, pass func(*Resolver) *ResolveStats) {
					guardFixture(t, g, siteEdge(kind, shape.to))
					g.AddNode(handleMethod("pkg/b/b.go"))
					r := scopedResolver(t, g)
					// The reverted edge is pending again, so every later pass
					// repeats the guess and the revert.
					for range 2 {
						pass(r)
						assertReverted(t, g, kind, shape.to, shape.target)
					}
				})
			})
		}
	}
}

func TestReadBoundToAReachableCallableStaysAReference(t *testing.T) {
	for _, shape := range []struct{ name, to, target string }{
		{"member", "unresolved::*.Handle", "pkg/c/c.go::T.Handle"},
		{"bare", "unresolved::Other", "pkg/c/c.go::Other"},
	} {
		t.Run(shape.name, func(t *testing.T) {
			forEachRevertPass(t, func(t *testing.T, g graph.Store, pass func(*Resolver) *ResolveStats) {
				guardFixture(t, g, siteEdge(graph.EdgeReads, shape.to))
				g.AddNode(handleMethod("pkg/c/c.go"))
				pass(scopedResolver(t, g))
				got := onlySiteRow(t, g)
				assert.Equal(t, shape.target, got.To)
				assert.Equal(t, graph.EdgeReferences, got.Kind)
				assert.Equal(t, true, got.Meta[PromotedReadMeta], "a later revert needs the record of the promotion")
			})
		})
	}
}

// The bind that changed the kind and the bind the guard reverts can be passes
// apart: the read binds to an imported method, that method is removed and the
// reference parked on its name, and the next pass guesses an unreachable one.
func TestGuardRevertRestoresTheKindOfAReadBoundInAnEarlierPass(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind graph.EdgeKind
		lsp  bool
	}{
		{"read bound by name", graph.EdgeReads, false},
		{"read bound by the language server", graph.EdgeReads, true},
		{"extracted reference", graph.EdgeReferences, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachRevertPass(t, func(t *testing.T, g graph.Store, pass func(*Resolver) *ResolveStats) {
				guardFixture(t, g, siteEdge(tc.kind, "unresolved::*.Handle"))
				bound := handleMethod("pkg/c/c.go")
				g.AddNode(bound)
				r := scopedResolver(t, g)
				if tc.lsp {
					r.SetLSPHelper(&flippingLSPHelper{defPath: bound.FilePath, defLine: bound.StartLine})
				}
				pass(r)
				row := onlySiteRow(t, g)
				require.Equal(t, bound.ID, row.To)
				require.Equal(t, graph.EdgeReferences, row.Kind)
				require.Equal(t, tc.lsp, row.Origin == graph.OriginLSPResolved)

				graph.StashRestubProvenance(row)
				row.To = "unresolved::Handle"
				g.ReindexEdges([]graph.EdgeReindex{{Edge: row, OldTo: bound.ID}})
				g.EvictFile("pkg/c/c.go")
				g.AddBatch([]*graph.Node{
					{ID: "pkg/c/c.go", Kind: graph.KindFile, Name: "c.go", FilePath: "pkg/c/c.go", Language: "go"},
					handleMethod("pkg/b/b.go"),
				}, []*graph.Edge{{From: "pkg/a/a.go", To: "pkg/c/c.go", Kind: graph.EdgeImports, FilePath: "pkg/a/a.go", Line: 2}})

				pass(scopedResolver(t, g))
				assertReverted(t, g, tc.kind, "unresolved::Handle", "pkg/b/b.go::T.Handle")
			})
		})
	}
}

func TestRefusedGuardRevertRestoresTheKindOnRetry(t *testing.T) {
	for scope, pass := range revertPasses {
		t.Run(scope, func(t *testing.T) {
			store := openRefusingReindexStore(t)
			store.refuseFunc = refuseOnceMatching(batchHasGuardRevert(revertCaller))
			guardFixture(t, store, siteEdge(graph.EdgeReads, "unresolved::*.Handle"))
			store.AddNode(handleMethod("pkg/b/b.go"))
			r := scopedResolver(t, store)
			require.True(t, pass(r).WriteRefused)
			require.Equal(t, 1, store.refused)
			require.Equal(t, "pkg/b/b.go::T.Handle", onlySiteRow(t, store).To, "the refused revert left the bind in place")

			require.False(t, pass(r).WriteRefused)
			assertReverted(t, store, graph.EdgeReads, "unresolved::*.Handle", "pkg/b/b.go::T.Handle")
		})
	}
}

// The caller can be extracted again before a refused revert is retried, and the
// site can then hold the other form of the same reference, weakly bound to the
// same target. The queued revert must not give that row its own, older kind.
func TestRetriedGuardRevertKeepsTheKindOfAReextractedReference(t *testing.T) {
	for _, tc := range []struct {
		name        string
		queued, now graph.EdgeKind
	}{
		{"read is now a reference", graph.EdgeReads, graph.EdgeReferences},
		{"reference is now a read", graph.EdgeReferences, graph.EdgeReads},
	} {
		for scope, pass := range revertPasses {
			t.Run(tc.name+"/"+scope, func(t *testing.T) {
				const target = "pkg/b/b.go::T.Handle"
				store := openRefusingReindexStore(t)
				store.refuseFunc = refuseOnceMatching(batchHasGuardRevert(revertCaller))
				guardFixture(t, store, siteEdge(tc.queued, "unresolved::*.Handle"))
				store.AddNode(handleMethod("pkg/b/b.go"))
				r := scopedResolver(t, store)
				require.True(t, pass(r).WriteRefused)
				require.True(t, r.hasPendingGuardReverts(), "the refused revert is queued")
				bound := onlySiteRow(t, store)
				require.Equal(t, target, bound.To, "the refused revert left the bind in place")

				// Both forms are stored as `references` while they are bound; only
				// the promoted read carries the record.
				again := siteEdge(graph.EdgeReferences, target)
				again.Origin, again.Confidence, again.ConfidenceLabel = bound.Origin, bound.Confidence, bound.ConfidenceLabel
				if tc.now == graph.EdgeReads {
					again.Meta[PromotedReadMeta] = true
				}
				store.EvictFile("pkg/a/a.go")
				guardFixture(t, store, again)
				require.Equal(t, again.Meta, onlySiteRow(t, store).Meta, "the site holds the new row")

				require.False(t, pass(r).WriteRefused)
				if got := onlySiteRow(t, store); graph.IsUnresolvedTarget(got.To) {
					assert.Equal(t, tc.now, got.Kind, "the retry gave the row the kind of the older extraction")
				} else {
					assert.Equal(t, graph.EdgeReferences, got.Kind, "a bound row is a reference")
				}

				require.False(t, pass(r).WriteRefused)
				assertReverted(t, store, tc.now, "unresolved::*.Handle", target)
			})
		}
	}
}

// cutOffLookupResolver resolves a read that the guard reverts, with a language
// server whose lookup phase is cut off before its first attempt in every pass.
func cutOffLookupResolver(t *testing.T, g graph.Store) *Resolver {
	t.Helper()
	guardFixture(t, g, siteEdge(graph.EdgeReads, "unresolved::*.Handle"))
	g.AddNode(handleMethod("pkg/b/b.go"))
	clock := &switchedClock{t0: time.Now()}
	clock.flip.Store(true)
	r := scopedResolver(t, g)
	r.SetLSPHelper(&flippingLSPHelper{})
	r.SetLSPResolvePassBudget(15 * time.Second)
	r.lspNow = clock.now
	t.Cleanup(func() { r.lspDeferredSpool.close() })
	return r
}

// assertOneQueuedLookup checks that the reverted read has one queued lookup and
// that it still matches the stored row; a record that does not is dropped.
func assertOneQueuedLookup(t *testing.T, r *Resolver, g graph.Store) {
	t.Helper()
	assertReverted(t, g, graph.EdgeReads, "unresolved::*.Handle", "pkg/b/b.go::T.Handle")
	require.NotNil(t, r.lspDeferredSpool, "the lookup stays queued")
	records, _, err := r.lspDeferredSpool.iterator(nil).next(16)
	require.NoError(t, err)
	live, stale := lspEdgesFromRecords(g, records, nil)
	assert.Empty(t, stale, "every queued record matches the reverted row")
	require.Len(t, live, 1, "the read has one queued lookup")
	assert.Equal(t, "*.Handle", live[0].target)
}

// A language-server lookup the pass had no time for stays queued under the
// kind the read was bound with. The revert must move the queued record along
// with the edge, or the next pass drops the lookup as stale.
func TestGuardRevertedReadKeepsItsQueuedLSPLookup(t *testing.T) {
	for backend, open := range revertBackends {
		t.Run(backend, func(t *testing.T) {
			g := open(t)
			r := cutOffLookupResolver(t, g)
			r.ResolveAll()
			assertOneQueuedLookup(t, r, g)
		})
	}
}

// The next pass binds the read again and queues its lookup beside the record
// the first revert left. The second revert moves the new record onto the old
// one's key: one record must remain, and it must match the row.
func TestSecondGuardRevertLeavesOneQueuedLSPLookup(t *testing.T) {
	for backend, open := range revertBackends {
		t.Run(backend, func(t *testing.T) {
			g := open(t)
			r := cutOffLookupResolver(t, g)
			r.ResolveAll()
			assertOneQueuedLookup(t, r, g)
			r.ResolveAll()
			assertOneQueuedLookup(t, r, g)
		})
	}
}

// Another writer can remove the guessed declaration between the revert and the
// pass's last step, which marks references nothing can bind as terminal. The
// read's lookup is still queued, so it is not one of them.
func TestGuardRevertedReadWithAQueuedLSPLookupIsNotTerminal(t *testing.T) {
	for backend, open := range revertBackends {
		t.Run(backend, func(t *testing.T) {
			g := open(t)
			r := cutOffLookupResolver(t, g)
			r.SetStampTerminal(true)
			evicted := false
			// The pass logs the start of each step after the guard.
			core, _ := observer.New(zap.InfoLevel)
			r.SetLogger(zap.New(core, zap.Hooks(func(zapcore.Entry) error {
				if !evicted && onlySiteRow(t, g).Meta["guard_reverted"] == true {
					evicted = true
					g.EvictFile("pkg/b/b.go")
				}
				return nil
			})))
			r.ResolveAll()
			require.True(t, evicted, "the declaration goes after the revert")
			assert.False(t, edgeTerminalFlag(onlySiteRow(t, g)), "a read with a queued lookup is not terminal")
			assertOneQueuedLookup(t, r, g)
		})
	}
}

// The per-repository pass reverts the read to its own unreachable Handle; the
// cross-repository pass then binds it to the Handle of an imported repository,
// which makes it a reference again.
func TestCrossRepoBindOfAGuardRevertedReadIsAReference(t *testing.T) {
	for _, shape := range []struct {
		name, to string
		kind     graph.NodeKind
	}{
		{"member to method", "unresolved::*.Handle", graph.KindMethod},
		{"bare to function", "unresolved::Handle", graph.KindFunction},
	} {
		for backend, open := range revertBackends {
			t.Run(shape.name+"/"+backend, func(t *testing.T) {
				const callerFile, decoyFile, foreignFile = "repoA/a/a.go", "repoA/b/b.go", "repoB/lib/l.go"
				g := open(t)
				g.AddBatch([]*graph.Node{
					{ID: callerFile, Kind: graph.KindFile, Name: "a.go", FilePath: callerFile, Language: "go", RepoPrefix: "repoA"},
					{ID: callerFile + "::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: callerFile, Language: "go", RepoPrefix: "repoA"},
					{ID: decoyFile + "::Handle", Kind: graph.KindFunction, Name: "Handle", FilePath: decoyFile, Language: "go", RepoPrefix: "repoA"},
					{ID: foreignFile + "::Handle", Kind: shape.kind, Name: "Handle", FilePath: foreignFile, Language: "go", RepoPrefix: "repoB"},
				}, []*graph.Edge{
					{From: callerFile + "::Caller", To: shape.to, Kind: graph.EdgeReads, FilePath: callerFile, Line: revertLine},
				})
				wireImport(g, callerFile, "repoB", foreignFile)

				scopedResolver(t, g).ResolveAll()
				rows := g.GetOutEdges(callerFile + "::Caller")
				require.Len(t, rows, 1)
				require.Equal(t, shape.to, rows[0].To)
				require.Equal(t, true, rows[0].Meta["guard_reverted"])

				NewCrossRepo(g).ResolveAll()
				rows = g.GetOutEdges(callerFile + "::Caller")
				require.Len(t, rows, 1, "the site holds one row")
				assert.Equal(t, foreignFile+"::Handle", rows[0].To)
				assert.Equal(t, graph.EdgeReferences, rows[0].Kind)
				assert.True(t, rows[0].CrossRepo)
			})
		}
	}
}

const (
	crossCallerFile = "repoA/a/a.go"
	crossTargetFile = "repoB/lib/l.go"
)

// crossRevertedRead is a read the per-repository pass left reverted, in a file
// that imports the repository declaring its real target.
func crossRevertedRead(g graph.Store, from string) {
	g.AddBatch([]*graph.Node{
		{ID: crossCallerFile, Kind: graph.KindFile, Name: "a.go", FilePath: crossCallerFile, Language: "go", RepoPrefix: "repoA"},
		{ID: crossCallerFile + "::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: crossCallerFile, Language: "go", RepoPrefix: "repoA"},
		{ID: crossTargetFile + "::Handle", Kind: graph.KindFunction, Name: "Handle", FilePath: crossTargetFile, Language: "go", RepoPrefix: "repoB"},
	}, []*graph.Edge{
		{From: from, To: "unresolved::Handle", Kind: graph.EdgeReads, FilePath: crossCallerFile, Line: revertLine,
			Meta: map[string]any{"guard_reverted": true}},
	})
	wireImport(g, crossCallerFile, "repoB", crossTargetFile)
}

func assertCrossReference(t *testing.T, g graph.Store, from string) {
	t.Helper()
	in := g.GetInEdges(crossTargetFile + "::Handle")
	require.Len(t, in, 1, "the store files the bind under its target")
	assert.Equal(t, from, in[0].From)
	assert.Equal(t, graph.EdgeReferences, in[0].Kind)
	assert.Empty(t, g.GetInEdges("unresolved::Handle"), "nothing is left under the placeholder")
}

// unknownRemote is a remote that declares nothing.
type unknownRemote struct{}

func (unknownRemote) ProbeDeclaration(context.Context, string, string) (RemoteDecl, bool) {
	return RemoteDecl{}, false
}

// The bind must reach the store, not only the edge object: the memory store
// hands out its live edges, so an out-edge can read as bound while the store
// still files it under the old target.
func TestCrossRepoBindOfAGuardRevertedReadReachesItsTarget(t *testing.T) {
	passes := map[string]func(*CrossRepoResolver){
		"whole": func(cr *CrossRepoResolver) { cr.ResolveAll() },
		"file":  func(cr *CrossRepoResolver) { cr.ResolveForFile("repoA", crossCallerFile) },
		"whole with remote lookup": func(cr *CrossRepoResolver) {
			cr.EnableRemoteStitch(unknownRemote{}, 100)
			cr.ResolveAll()
		},
	}
	for backend, open := range revertBackends {
		for scope, pass := range passes {
			t.Run(backend+"/"+scope, func(t *testing.T) {
				g := open(t)
				crossRevertedRead(g, crossCallerFile+"::Caller")
				pass(NewCrossRepo(g))
				assertCrossReference(t, g, crossCallerFile+"::Caller")
			})
		}
	}
}

// A remote repository can declare the name as anything. Only a function or a
// method makes the read a reference; a read of another declaration is a read.
func TestRemoteBindOfAGuardRevertedReadIsAReferenceOnlyToACallable(t *testing.T) {
	passes := map[string]func(*CrossRepoResolver){
		"whole": func(cr *CrossRepoResolver) { cr.ResolveAll() },
		"file":  func(cr *CrossRepoResolver) { cr.ResolveForFile("repoA", crossCallerFile) },
	}
	for kind, want := range map[graph.NodeKind]graph.EdgeKind{
		graph.KindFunction: graph.EdgeReferences,
		graph.KindMethod:   graph.EdgeReferences,
		graph.KindVariable: graph.EdgeReads,
		graph.KindConstant: graph.EdgeReads,
		graph.KindType:     graph.EdgeReads,
	} {
		for backend, open := range revertBackends {
			for scope, pass := range passes {
				// SQLite keeps no node of a remote repository, and the whole pass
				// drops a bind to a node the store does not hold.
				if backend == "sqlite" && scope == "whole" {
					continue
				}
				t.Run(string(kind)+"/"+backend+"/"+scope, func(t *testing.T) {
					g := open(t)
					from := crossCallerFile + "::Caller"
					g.AddBatch([]*graph.Node{
						{ID: crossCallerFile, Kind: graph.KindFile, Name: "a.go", FilePath: crossCallerFile, Language: "go", RepoPrefix: "repoA"},
						{ID: from, Kind: graph.KindFunction, Name: "Caller", FilePath: crossCallerFile, Language: "go", RepoPrefix: "repoA"},
					}, []*graph.Edge{
						{From: from, To: "unresolved::Helper", Kind: graph.EdgeReads, FilePath: crossCallerFile, Line: revertLine,
							Meta: map[string]any{"guard_reverted": true}},
					})
					wireImport(g, crossCallerFile, "extmod", "extmod/mod.go")
					decl := hitDecl()
					decl.Kind = kind

					cr := NewCrossRepo(g)
					cr.EnableRemoteStitch(&fakeProber{hit: true, decl: decl}, 100)
					pass(cr)

					proxy := graph.ProxyNodeID(decl.Slug, decl.RemoteID)
					in := g.GetInEdges(proxy)
					require.Len(t, in, 1, "the read is bound to the remote declaration")
					assert.Equal(t, want, in[0].Kind, "a read of a remote %s", kind)
					assert.NotContains(t, in[0].Meta, "guard_reverted", "a bound read is not reverted")
					if want == graph.EdgeReferences {
						assert.Equal(t, true, in[0].Meta[PromotedReadMeta])
					} else {
						assert.NotContains(t, in[0].Meta, PromotedReadMeta)
					}
					assert.Empty(t, g.GetInEdges("unresolved::Helper"), "nothing is left under the placeholder")
				})
			}
		}
	}
}

// The bind changes the edge's kind while other workers of the pass read the
// kinds of the same file's edges to collect its imports. Without -race this
// test does not see the conflict.
//
// Two pending edges give two workers one edge each. Workers synchronize only
// after an edge, so the detector reports the conflict in either order, with no
// overlap in time. A single-CPU machine runs one worker and cannot fail.
func TestCrossRepoBindOfAGuardRevertedReadDoesNotRaceSiblingWorkers(t *testing.T) {
	g := graph.New()
	// The read sits at file level, so it is among the edges the sibling walks.
	crossRevertedRead(g, crossCallerFile)
	g.AddEdge(&graph.Edge{From: crossCallerFile + "::Caller", To: "unresolved::Missing", Kind: graph.EdgeCalls,
		FilePath: crossCallerFile, Line: revertLine + 1})
	cr := NewCrossRepo(g)
	// Looking a name up remotely starts with the walk over the file's imports.
	cr.EnableRemoteStitch(unknownRemote{}, 100)
	cr.ResolveAll()
	assertCrossReference(t, g, crossCallerFile)
}

// A file pass can run while the cross-repository pass is between two chunks,
// and revert a read the paused pass has already loaded without the revert's
// mark. The paused pass must not write its older view over that verdict: the
// next pass binds the read, as a reference.
func TestResumedCrossRepoPassKeepsANewerGuardRevert(t *testing.T) {
	for backend, open := range revertBackends {
		t.Run(backend, func(t *testing.T) {
			t.Setenv("GORTEX_RESOLVE_CHUNK_SIZE", "1")
			g := open(t)
			from := crossCallerFile + "::Caller"
			crossRevertedRead(g, from)
			for i := 1; i <= 2; i++ {
				g.AddEdge(&graph.Edge{From: from, To: "unresolved::Handle", Kind: graph.EdgeReads,
					FilePath: crossCallerFile, Line: revertLine + i})
			}
			boundKinds := func() []graph.EdgeKind {
				var kinds []graph.EdgeKind
				for _, e := range g.GetInEdges(crossTargetFile + "::Handle") {
					kinds = append(kinds, e.Kind)
				}
				return kinds
			}

			cr := NewCrossRepo(g)
			reverted := 0
			cr.chunkYieldHook = func() {
				cr.chunkYieldHook = nil
				g.AddNode(&graph.Node{ID: "repoA/b/b.go::Handle", Kind: graph.KindFunction, Name: "Handle",
					FilePath: "repoA/b/b.go", Language: "go", RepoPrefix: "repoA"})
				scopedResolver(t, g).ResolveFile(crossCallerFile)
				for _, e := range g.GetInEdges("unresolved::Handle") {
					if e.Line > revertLine && e.Meta["guard_reverted"] == true {
						reverted++
					}
				}
			}
			cr.ResolveAll()
			require.Positive(t, reverted, "the file pass reverted a read the paused pass still holds")
			assert.NotContains(t, boundKinds(), graph.EdgeReads, "the resumed pass wrote its older view of a reverted read")

			cr.ResolveAll()
			assert.Equal(t, []graph.EdgeKind{graph.EdgeReferences, graph.EdgeReferences, graph.EdgeReferences}, boundKinds())
		})
	}
}

// A save leaves a file's unchanged unresolved references parked, matched by
// shape. A reverted read is resolved again, and so is every reference sharing
// its shape: the shape cannot tell them apart.
func TestIncrementalSkipLeavesOutAGuardRevertedRead(t *testing.T) {
	parked := siteEdge(graph.EdgeReads, "unresolved::*.Handle")
	parked.Line++
	reverted := siteEdge(graph.EdgeReads, "unresolved::*.Handle")
	reverted.Meta["guard_reverted"] = true
	for _, tc := range []struct {
		name  string
		prior []*graph.Edge
		want  graph.EdgeKind
	}{
		{"parked only", []*graph.Edge{parked}, graph.EdgeReads},
		{"reverted only", []*graph.Edge{reverted}, graph.EdgeReferences},
		{"reverted first", []*graph.Edge{reverted, parked}, graph.EdgeReferences},
		{"reverted last", []*graph.Edge{parked, reverted}, graph.EdgeReferences},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			guardFixture(t, g, siteEdge(graph.EdgeReads, "unresolved::*.Handle"))
			g.AddNode(handleMethod("pkg/c/c.go"))
			r := scopedResolver(t, g)
			r.SetIncrementalSkip(tc.prior)
			r.ResolveFile("pkg/a/a.go")
			assert.Equal(t, tc.want, onlySiteRow(t, g).Kind)
		})
	}
}
