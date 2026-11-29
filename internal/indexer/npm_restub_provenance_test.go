package indexer

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// advanceMtimeWrite writes content and strictly advances path's mtime past
// max(prevModTime, time.Now()) + 2s so consecutive edits in fast tests never
// tie on filesystem timestamp granularity.
func advanceMtimeWrite(t *testing.T, path, content string) {
	t.Helper()
	var prev time.Time
	if info, err := os.Stat(path); err == nil {
		prev = info.ModTime()
	}
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	base := time.Now()
	if prev.After(base) {
		base = prev
	}
	future := base.Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, future, future))
}

// A provider save parks ES-import tracked-npm consumers with restub provenance
// (keeping unchanged ES-import consumer files out of receipt.UnresolvedFiles),
// while the provider's npmConsumerFiles list triggers the cross-repo re-bind.
// An unrelated function of the same name in the consumer repository must not
// capture the call: it binds what a cold index binds. In another directory that
// is the provider. In the caller's own directory main's locality tier already
// wins on a cold index (the per-repo pass sees only an external import); the
// save must not change that either way.
func TestTrackedNpmCallReturnsToProviderPastSameNamedConsumerFunction(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, layout := range []string{"same directory", "other directory"} {
			t.Run(backend+"/"+layout, func(t *testing.T) {
				var g graph.Store = graph.New()
				if backend == "sqlite" {
					db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, db.Close()) })
					g = db
				}
				provider, consumer := t.TempDir(), t.TempDir()
				writePackageJSON(t, provider, `{"name":"p","exports":"./index.ts"}`)
				providerFile := filepath.Join(provider, "index.ts")
				writeWorkspaceFile(t, provider, "index.ts", "export function f() { return 42; }\n")
				writePackageJSON(t, consumer, `{"name":"app","dependencies":{"p":"^1"}}`)
				writeWorkspaceFile(t, consumer, "app.ts", "import { f } from 'p'; export function run() { return f(); }\n")
				local := "local.ts"
				if layout == "other directory" {
					local = "util/local.ts"
				}
				writeWorkspaceFile(t, consumer, local, "export function f() { return 1; }\n")

				reg := newTestRegistry()
				reg.Register(languages.NewTypeScriptExtractor())
				mi := NewMultiIndexer(g, reg, search.NewNull(), newTestConfigManager(t), zap.NewNop())
				t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
				for _, entry := range []config.RepoEntry{
					{Name: "lib", Path: provider, Workspace: "shared"},
					{Name: "app", Path: consumer, Workspace: "shared"},
				} {
					_, err := mi.TrackRepoCtx(t.Context(), entry)
					require.NoError(t, err)
				}
				target := func() string {
					t.Helper()
					var to []string
					for _, edge := range g.GetOutEdges("app/app.ts::run") {
						if edge.Kind == graph.EdgeCalls {
							to = append(to, edge.To)
						}
					}
					require.Len(t, to, 1)
					return to[0]
				}
				cold := target()
				if layout == "other directory" {
					require.Equal(t, "lib/index.ts::f", cold)
				}

				// Save 1: structural edit inspecting the inner parse/evict/restub
				// receipt directly before resolution runs.
				advanceMtimeWrite(t, providerFile, "export function f() { return 43; }\nexport function extra() { return 0; }\n")
				idxLib := mi.GetIndexer("lib")
				require.NotNil(t, idxLib)
				res, receipt, batch, err := idxLib.incrementalReindexPathsWithReceiptMode(
					provider,
					[]string{providerFile},
					incrementalPathMode{detectDeletions: true},
				)
				require.NoError(t, err)
				require.NotNil(t, receipt)
				require.True(t, receipt.Complete, "tracked-npm provider save must keep MutationReceipt complete (incompleteReason=%q)", receipt.IncompleteReason)
				require.Contains(t, receipt.DefinitionFiles, "lib/index.ts")
				if layout == "other directory" {
					require.NotNil(t, batch)
					require.Contains(t, batch.npmConsumerFiles, "app/app.ts")
					require.NotContains(t, receipt.UnresolvedFiles, "app/app.ts",
						"ES-import consumer must retain restub provenance and stay out of receipt.UnresolvedFiles")
					var calls []*graph.Edge
					var crossCalls []*graph.Edge
					for _, edge := range g.GetOutEdges("app/app.ts::run") {
						switch edge.Kind {
						case graph.EdgeCalls:
							calls = append(calls, edge)
						case graph.EdgeCrossRepoCalls:
							crossCalls = append(crossCalls, edge)
						}
					}
					require.Len(t, calls, 1)
					require.True(t, graph.HasRestubProvenance(calls[0]),
						"parked ES-import call must carry restub provenance before resolution")
					require.Empty(t, crossCalls,
						"eviction must delete stale EdgeCrossRepoCalls before resolution")
				}
				mi.resolveIncrementalRepoMutationMode("lib", res, receipt, batch, false)
				require.Equal(t, cold, target(), "save 1 must rebind what a cold index binds")

				// Save 2: structural edit through public IncrementalReindexRepo to
				// exercise lane coordination, topology gates, publishFileMtimes, and
				// derived passes end-to-end.
				advanceMtimeWrite(t, providerFile, "export function f() { return 44; }\nexport function extra() { return 0; }\nexport function extra2() { return 1; }\n")
				res2, err := mi.IncrementalReindexRepo("lib", []string{providerFile})
				require.NoError(t, err)
				require.Equal(t, 1, res2.StaleFileCount)
				require.Zero(t, res2.DerivedInvalidation.InertFiles)
				require.Zero(t, res2.DerivedInvalidation.MetadataOnlyFiles)
				require.NotNil(t, g.GetNode("lib/index.ts::extra2"))
				require.Equal(t, cold, target(), "save 2 through IncrementalReindexRepo must rebind what a cold index binds")
			})
		}
	}
}

// receiptObservingSQLiteStore embeds *store_sqlite.Store so every SQLite
// capability (including graph.RefFactsRebuilder) remains promoted while
// tests observe every closed MutationReceipt.
type receiptObservingSQLiteStore struct {
	*store_sqlite.Store
	onReceipt func(graph.MutationReceipt)
}

func (s *receiptObservingSQLiteStore) EndMutationReceipt(tok graph.MutationReceiptToken) graph.MutationReceipt {
	r := s.Store.EndMutationReceipt(tok)
	if s.onReceipt != nil {
		s.onReceipt(r)
	}
	return r
}

// nonRebuilderRefFactsStore wraps a SQLite store exposing graph.Store,
// graph.RefFactsWriter, graph.RefFactsReader, and graph.MutationReceiptStore
// while intentionally omitting graph.RefFactsRebuilder so tests exercise the
// delete-then-walk RefFactsWriter path.
type nonRebuilderRefFactsStore struct {
	graph.Store
	rw        graph.RefFactsWriter
	rr        graph.RefFactsReader
	mrs       graph.MutationReceiptStore
	onReceipt func(graph.MutationReceipt)
}

func (s *nonRebuilderRefFactsStore) BulkSetRefFacts(repoPrefix string, facts []graph.RefFact) error {
	return s.rw.BulkSetRefFacts(repoPrefix, facts)
}

func (s *nonRebuilderRefFactsStore) DeleteRefFactsByFiles(repoPrefix string, files []string) error {
	return s.rw.DeleteRefFactsByFiles(repoPrefix, files)
}

func (s *nonRebuilderRefFactsStore) LoadRefFactsByFiles(repoPrefix string, files []string) ([]graph.RefFact, error) {
	return s.rr.LoadRefFactsByFiles(repoPrefix, files)
}

func (s *nonRebuilderRefFactsStore) LoadRefFactsByTargets(repoPrefix string, targetIDs []string) (map[string][]graph.RefFact, error) {
	return s.rr.LoadRefFactsByTargets(repoPrefix, targetIDs)
}

func (s *nonRebuilderRefFactsStore) BeginMutationReceipt() graph.MutationReceiptToken {
	return s.mrs.BeginMutationReceipt()
}

func (s *nonRebuilderRefFactsStore) EndMutationReceipt(tok graph.MutationReceiptToken) graph.MutationReceipt {
	r := s.mrs.EndMutationReceipt(tok)
	if s.onReceipt != nil {
		s.onReceipt(r)
	}
	return r
}

func TestResolveIncrementalRepoMutation_ForeignNpmConsumerIsolationAndPostCrossRepoRefresh(t *testing.T) {
	hasRefFact := func(t *testing.T, reader graph.RefFactsReader, repo, file, fromID, toID string) bool {
		t.Helper()
		facts, err := reader.LoadRefFactsByFiles(repo, []string{file})
		require.NoError(t, err)
		for _, f := range facts {
			if f.FromID == fromID && f.ToID == toID {
				return true
			}
		}
		return false
	}

	for _, mode := range []string{"sqlite_rebuilder", "non_rebuilder_writer"} {
		t.Run(mode, func(t *testing.T) {
			db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })

			var receiptMu sync.Mutex
			var observedReceipts []graph.MutationReceipt
			recordReceipt := func(r graph.MutationReceipt) {
				receiptMu.Lock()
				observedReceipts = append(observedReceipts, r)
				receiptMu.Unlock()
			}
			resetReceipts := func() {
				receiptMu.Lock()
				observedReceipts = nil
				receiptMu.Unlock()
			}
			requireCompleteReceiptWithForeignUnresolved := func(t *testing.T, label string) {
				t.Helper()
				receiptMu.Lock()
				snapshot := append([]graph.MutationReceipt(nil), observedReceipts...)
				receiptMu.Unlock()
				require.NotEmpty(t, snapshot, "%s must close at least one MutationReceipt", label)
				matched := false
				for _, r := range snapshot {
					if r.Complete &&
						slices.Contains(r.DefinitionFiles, "lib/index.ts") &&
						slices.Contains(r.UnresolvedFiles, "app/app.ts") {
						matched = true
						break
					}
				}
				require.True(t, matched,
					"%s must produce a complete MutationReceipt with DefinitionFiles containing lib/index.ts and UnresolvedFiles containing app/app.ts; got %+v",
					label, snapshot)
			}

			var g graph.Store
			if mode == "non_rebuilder_writer" {
				g = &nonRebuilderRefFactsStore{Store: db, rw: db, rr: db, mrs: db, onReceipt: recordReceipt}
				_, isRebuilder := g.(graph.RefFactsRebuilder)
				require.False(t, isRebuilder)
				_, isWriter := g.(graph.RefFactsWriter)
				require.True(t, isWriter)
				_, isReceipt := g.(graph.MutationReceiptStore)
				require.True(t, isReceipt)
			} else {
				g = &receiptObservingSQLiteStore{Store: db, onReceipt: recordReceipt}
				_, isRebuilder := g.(graph.RefFactsRebuilder)
				require.True(t, isRebuilder)
				_, isReceipt := g.(graph.MutationReceiptStore)
				require.True(t, isReceipt)
			}

			provider, consumer := t.TempDir(), t.TempDir()
			writePackageJSON(t, provider, `{"name":"p","exports":"./index.ts"}`)
			providerFile := filepath.Join(provider, "index.ts")
			writeWorkspaceFile(t, provider, "index.ts", "export function f(x: number) { return x; }\n")
			writePackageJSON(t, consumer, `{"name":"app","dependencies":{"p":"^1"}}`)
			writeWorkspaceFile(t, consumer, "app.ts", "export function run(v: number) { const { f } = require('p'); return f(v); }\n")

			reg := newTestRegistry()
			reg.Register(languages.NewTypeScriptExtractor())
			mi := NewMultiIndexer(g, reg, search.NewNull(), newTestConfigManager(t), zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })

			for _, entry := range []config.RepoEntry{
				{Name: "lib", Path: provider, Workspace: "shared"},
				{Name: "app", Path: consumer, Workspace: "shared"},
			} {
				_, err := mi.TrackRepoCtx(t.Context(), entry)
				require.NoError(t, err)
			}

			requireCallBound := func() {
				t.Helper()
				var found []*graph.Edge
				for _, e := range g.GetOutEdges("app/app.ts::run") {
					if e != nil && e.Kind == graph.EdgeCalls && e.Meta[graph.JSLexicalBindingMeta] == graph.JSLexicalRequire {
						found = append(found, e)
					}
				}
				require.Len(t, found, 1)
				require.Equal(t, "lib/index.ts::f", found[0].To)
				require.True(t, found[0].CrossRepo)
			}
			requireCallBound()

			// TrackRepoCtx persists per-repo ref_facts before runCrossRepoResolveFiles,
			// so seed app's cross-repo ref_facts explicitly before Edit 1.
			persistRefFactsForFilesInGraph(g, "app", []string{"app/app.ts"}, nil)
			require.True(t, hasRefFact(t, db, "app", "app/app.ts", "app/app.ts::run", "lib/index.ts::f"),
				"pre-Edit-1 cross-repo ref_fact must be seeded under repo_prefix=app")

			var catchupMu sync.Mutex
			catchups := make(map[string][]string)
			resetCatchups := func() {
				catchupMu.Lock()
				clear(catchups)
				catchupMu.Unlock()
			}
			idxLib := mi.GetIndexer("lib")
			require.NotNil(t, idxLib)
			idxLib.incrementalCatchupHook = func(kind string, files []string) {
				catchupMu.Lock()
				catchups[kind] = append(catchups[kind], files...)
				catchupMu.Unlock()
			}

			// Edit 1: signature-preserving structural edit. Foreign npm consumer must
			// stay out of lib's same-repo catchup passes and keep its persisted ref_facts.
			resetCatchups()
			resetReceipts()
			advanceMtimeWrite(t, providerFile, "export function f(x: number) { return x; }\nexport function extra() { return 0; }\n")
			res1, err := mi.IncrementalReindexRepo("lib", []string{providerFile})
			require.NoError(t, err)
			require.Equal(t, 1, res1.StaleFileCount)
			require.NotNil(t, g.GetNode("lib/index.ts::extra"))
			requireCompleteReceiptWithForeignUnresolved(t, "Edit 1")

			for _, kind := range []string{"resolve", "dataflow", "affected_by", "ref_facts"} {
				require.NotContains(t, catchups[kind], "app/app.ts",
					"Edit 1 must exclude foreign consumer from lib's %s pass", kind)
			}
			require.Contains(t, catchups["cross_repo"], "app/app.ts")
			requireCallBound()
			require.True(t, hasRefFact(t, db, "app", "app/app.ts", "app/app.ts::run", "lib/index.ts::f"),
				"Edit 1 must preserve app/app.ts cross-repo ref_facts")

			// Before Edit 2: synthetically seed EdgeArgOf and EdgeReturnsTo in app/app.ts.
			require.NotNil(t, g.GetNode("lib/index.ts::f#param:x@0"))
			require.NotNil(t, g.GetNode("app/app.ts::run#param:v@0"))
			g.AddBatch(
				[]*graph.Node{
					{ID: "app/app.ts::run#local:res", Kind: graph.KindLocal, Name: "res", FilePath: "app/app.ts", RepoPrefix: "app"},
				},
				[]*graph.Edge{
					{
						From: "app/app.ts::run#param:v@0", To: "lib/index.ts::f#param:x@0",
						Kind: graph.EdgeArgOf, FilePath: "app/app.ts", Line: 1,
						Meta: map[string]any{"arg_position": 0},
					},
					{
						From: "app/app.ts::run", To: "app/app.ts::run#local:res",
						Kind: graph.EdgeReturnsTo, FilePath: "app/app.ts", Line: 1,
						Meta: map[string]any{"returns_to_call": true, "call_line": 1, "callee_target": "f"},
					},
				},
			)

			// Edit 2: signature-changing structural edit. Foreign consumer must be
			// taken out of lib's deferredAffectedFiles and refreshed post-cross-repo.
			resetCatchups()
			resetReceipts()
			advanceMtimeWrite(t, providerFile, "export function f(y: string) { return y; }\nexport function extra() { return 0; }\n")
			res2, err := mi.IncrementalReindexRepo("lib", []string{providerFile})
			require.NoError(t, err)
			require.Equal(t, 1, res2.StaleFileCount)
			require.NotNil(t, g.GetNode("lib/index.ts::f#param:y@0"))
			requireCompleteReceiptWithForeignUnresolved(t, "Edit 2")

			for _, kind := range []string{"resolve", "dataflow", "affected_by", "ref_facts"} {
				require.NotContains(t, catchups[kind], "app/app.ts",
					"Edit 2 must exclude foreign consumer from lib's %s pass", kind)
			}
			require.Contains(t, catchups["cross_repo"], "app/app.ts")
			requireCallBound()

			var argOfTargets []string
			for _, e := range g.GetOutEdges("app/app.ts::run#param:v@0") {
				if e != nil && e.Kind == graph.EdgeArgOf {
					argOfTargets = append(argOfTargets, e.To)
				}
			}
			require.Contains(t, argOfTargets, "lib/index.ts::f#param:y@0",
				"post-cross-repo dataflow refresh must rewrite EdgeArgOf to lib/index.ts::f#param:y@0")

			var returnsFrom []string
			for _, e := range g.GetInEdges("app/app.ts::run#local:res") {
				if e != nil && e.Kind == graph.EdgeReturnsTo {
					returnsFrom = append(returnsFrom, e.From)
				}
			}
			require.Contains(t, returnsFrom, "lib/index.ts::f",
				"post-cross-repo dataflow refresh must rewrite EdgeReturnsTo.From to lib/index.ts::f")

			require.True(t, hasRefFact(t, db, "app", "app/app.ts", "app/app.ts::run", "lib/index.ts::f"),
				"Edit 2 must preserve app/app.ts cross-repo ref_facts under repo_prefix=app")
		})
	}
}

func TestResolveIncrementalRepoMutation_EmptyAfterFilterPreservesEvictedNamesWithoutWholeRepoFallback(t *testing.T) {
	g := graph.New()
	g.AddBatch(
		[]*graph.Node{
			{ID: "lib/caller.go", Kind: graph.KindFile, Name: "caller.go", FilePath: "lib/caller.go", Language: "go", RepoPrefix: "lib"},
			{ID: "lib/caller.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "lib/caller.go", Language: "go", RepoPrefix: "lib"},
			{ID: "lib/def.go", Kind: graph.KindFile, Name: "def.go", FilePath: "lib/def.go", Language: "go", RepoPrefix: "lib"},
			{ID: "lib/def.go::vanishedFn", Kind: graph.KindFunction, Name: "vanishedFn", FilePath: "lib/def.go", Language: "go", RepoPrefix: "lib"},
			{ID: "lib/def.go::otherFn", Kind: graph.KindFunction, Name: "otherFn", FilePath: "lib/def.go", Language: "go", RepoPrefix: "lib"},
			{ID: "app/app.ts", Kind: graph.KindFile, Name: "app.ts", FilePath: "app/app.ts", Language: "typescript", RepoPrefix: "app"},
		},
		[]*graph.Edge{
			{From: "lib/caller.go::Caller", To: graph.UnresolvedMarker + "vanishedFn", Kind: graph.EdgeCalls, FilePath: "lib/caller.go", Line: 3},
			{From: "lib/caller.go::Caller", To: graph.UnresolvedMarker + "otherFn", Kind: graph.EdgeCalls, FilePath: "lib/caller.go", Line: 4},
		},
	)

	reg := newTestRegistry()
	reg.Register(languages.NewGoExtractor())
	mi := NewMultiIndexer(g, reg, search.NewNull(), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })

	libIdx := New(g, reg, config.Default().Index, zap.NewNop())
	libIdx.SetRepoPrefix("lib")
	mi.mu.Lock()
	mi.indexers["lib"] = libIdx
	mi.mu.Unlock()

	syntheticReceipt := &graph.MutationReceipt{
		Complete:           true,
		ResolutionRelevant: true,
		UnresolvedFiles:    []string{"app/app.ts"},
		EvictedNames:       []string{"vanishedFn"},
	}
	batch := &reparsePendingEnrichmentBatch{
		npmConsumerFiles: []string{"app/app.ts"},
	}

	mi.resolveIncrementalRepoMutationMode("lib", &IndexResult{}, syntheticReceipt, batch, false)

	var targets []string
	for _, e := range g.GetOutEdges("lib/caller.go::Caller") {
		if e != nil && e.Kind == graph.EdgeCalls {
			targets = append(targets, e.To)
		}
	}
	require.Contains(t, targets, "lib/def.go::vanishedFn",
		"hoisted vanishedReceiptNames must still resolve EvictedNames when files becomes empty after foreign filtering")
	require.Contains(t, targets, graph.UnresolvedMarker+"otherFn",
		"unrelated unresolved call must stay unresolved, proving whole-repo fallback did not fire")
}

func TestResolveIncrementalRepoMutation_NonJSTSControlAndNilBatchSafety(t *testing.T) {
	t.Run("excludeForeignPaths preserves non-tracked foreign paths and avoids alloc on no-op", func(t *testing.T) {
		in := []string{"lib/a.go", "other/b.go", "app/app.ts"}
		got := excludeForeignPaths("lib", in, []string{"app/app.ts"}, nil)
		require.Equal(t, []string{"lib/a.go", "other/b.go"}, got)

		noOpIn := []string{"lib/a.go", "other/b.go"}
		noOpGot := excludeForeignPaths("lib", noOpIn, nil, nil)
		require.Equal(t, noOpIn, noOpGot)
		require.Same(t, &noOpIn[0], &noOpGot[0], "no-op excludeForeignPaths must return input slice unchanged")

		noMatchGot := excludeForeignPaths("lib", noOpIn, []string{"app/app.ts"}, nil)
		require.Equal(t, noOpIn, noMatchGot)
		require.Same(t, &noOpIn[0], &noMatchGot[0], "non-matching excludeForeignPaths must return input slice unchanged")
	})

	t.Run("takeForeignDeferredAffected preserves non-tracked foreign paths and handles nil batch", func(t *testing.T) {
		var nilBatch *reparsePendingEnrichmentBatch
		require.Nil(t, nilBatch.takeForeignDeferredAffected("lib", []string{"app/app.ts"}))

		b := &reparsePendingEnrichmentBatch{
			deferredAffectedFiles: map[string]struct{}{
				"lib/a.go":   {},
				"other/b.go": {},
				"app/app.ts": {},
			},
		}
		taken := b.takeForeignDeferredAffected("lib", []string{"app/app.ts", "app/app.ts", "lib/a.go"})
		require.Equal(t, []string{"app/app.ts"}, taken)
		require.Contains(t, b.deferredAffectedFiles, "lib/a.go")
		require.Contains(t, b.deferredAffectedFiles, "other/b.go")
		require.NotContains(t, b.deferredAffectedFiles, "app/app.ts")
	})

	t.Run("resolveIncrementalRepoMutationMode handles nil batch without panic", func(t *testing.T) {
		g := graph.New()
		g.AddBatch(
			[]*graph.Node{
				{ID: "lib/caller.go", Kind: graph.KindFile, Name: "caller.go", FilePath: "lib/caller.go", Language: "go", RepoPrefix: "lib"},
				{ID: "lib/caller.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "lib/caller.go", Language: "go", RepoPrefix: "lib"},
				{ID: "lib/def.go", Kind: graph.KindFile, Name: "def.go", FilePath: "lib/def.go", Language: "go", RepoPrefix: "lib"},
				{ID: "lib/def.go::Target", Kind: graph.KindFunction, Name: "Target", FilePath: "lib/def.go", Language: "go", RepoPrefix: "lib"},
			},
			[]*graph.Edge{
				{From: "lib/caller.go::Caller", To: graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: "lib/caller.go", Line: 3},
			},
		)
		reg := newTestRegistry()
		reg.Register(languages.NewGoExtractor())
		mi := NewMultiIndexer(g, reg, search.NewNull(), newTestConfigManager(t), zap.NewNop())
		t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })

		libIdx := New(g, reg, config.Default().Index, zap.NewNop())
		libIdx.SetRepoPrefix("lib")
		mi.mu.Lock()
		mi.indexers["lib"] = libIdx
		mi.mu.Unlock()

		require.NotPanics(t, func() {
			mi.resolveIncrementalRepoMutationMode("lib", nil, nil, nil, false)
			mi.resolveIncrementalRepoMutationMode("lib", &IndexResult{}, &graph.MutationReceipt{
				Complete:           true,
				ResolutionRelevant: true,
				UnresolvedFiles:    []string{"lib/caller.go"},
			}, nil, false)
		})
		var bound bool
		for _, e := range g.GetOutEdges("lib/caller.go::Caller") {
			if e != nil && e.Kind == graph.EdgeCalls && e.To == "lib/def.go::Target" {
				bound = true
			}
		}
		require.True(t, bound)
	})
}
