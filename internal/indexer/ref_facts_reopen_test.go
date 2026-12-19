//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func TestRefFactsReopenParkedCallerDifferential(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprint(keep), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(t.TempDir(), "graph.sqlite")
			a := filepath.Join(root, "a.go")
			writeFile(t, a, "package p\nfunc F() int {return 1}\n")
			writeFile(t, filepath.Join(root, "b.go"), "package p\nfunc Caller() int {return F()}\n")
			reg := parser.NewRegistry()
			reg.Register(languages.NewGoExtractor())
			store, err := store_sqlite.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() {
				if !store.Closed() {
					require.NoError(t, store.Close())
				}
			})
			idx := New(store, reg, config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			_, err = idx.Index(root)
			require.NoError(t, err)
			idx.ResolveAll()
			caller := fnNodeID(t, store, "b.go", "Caller")
			old := fnNodeID(t, store, "a.go", "F")
			require.Equal(t, old, callTargetFrom(t, store, caller))
			_, err = idx.restubIncomingRefs("a.go")
			require.NoError(t, err)
			require.True(t, graph.IsUnresolvedTarget(callTargetFrom(t, store, caller)))
			if !keep {
				require.NoError(t, store.DeleteRefFactsByFiles("", []string{"b.go"}))
			}
			idx.Close()
			require.NoError(t, store.Close())

			reopened, err := store_sqlite.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			resumed := New(reopened, reg, config.Default().Index, zap.NewNop())
			t.Cleanup(resumed.Close)
			resumed.SetFileMtimes(reopened.LoadFileMtimes(""))
			snap := resumed.snapshotAffectedBy("a.go")
			require.NotNil(t, snap)
			var keys []string
			for key := range snap.idsByKey {
				keys = append(keys, key)
			}
			affected := resumed.affectedFilesFor("a.go", keys, snap)
			if keep {
				require.Contains(t, affected, "b.go")
			} else {
				require.NotContains(t, affected, "b.go")
			}
			bumpMtime(t, a, "package p\n\nfunc F(n int) int {return n}\n")
			_, err = resumed.IncrementalReindexPaths(root, []string{a})
			require.NoError(t, err)
			target := callTargetFrom(t, reopened, caller)
			require.Equal(t, fnNodeID(t, reopened, "a.go", "F"), target, "incremental resolution repairs the parked caller with or without the optional sidecar")
		})
	}
}

func TestRefFactsReopenClosurePreservesHistoricalDependency(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprint(keep), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "graph.sqlite")
			store, err := store_sqlite.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() {
				if !store.Closed() {
					require.NoError(t, store.Close())
				}
			})
			target := &graph.Node{ID: "repo/lib/a.py::F", Name: "F", Kind: graph.KindFunction, FilePath: "repo/lib/a.py", RepoPrefix: "repo", Language: "python"}
			caller := &graph.Node{ID: "repo/app/b.py::Caller", Name: "Caller", Kind: graph.KindFunction, FilePath: "repo/app/b.py", RepoPrefix: "repo", Language: "python"}
			store.AddBatch([]*graph.Node{target, caller}, []*graph.Edge{{From: caller.ID, To: "unresolved::F", Kind: graph.EdgeCalls, FilePath: caller.FilePath}})
			if keep {
				require.NoError(t, store.BulkSetRefFacts("repo", []graph.RefFact{{FromID: caller.ID, ToID: target.ID, Kind: string(graph.EdgeCalls), RefName: "F", FilePath: caller.FilePath, Lang: "python"}}))
			}
			require.NoError(t, store.Close())
			reopened, err := store_sqlite.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			reg := parser.NewRegistry()
			reg.Register(languages.NewPythonExtractor())
			builder := &SparseGenerationBuilder{Registry: reg, Logger: zap.NewNop()}
			bodies := map[string]string{"app/b.py": "def Caller():\n    return 0\n", "lib/a.py": "def F():\n    return 1\n"}
			files := make(map[string]source.FileMeta)
			for path, body := range bodies {
				files[path] = source.FileMeta{Path: path, Size: int64(len(body))}
			}
			req := BuildRequest{Base: reopened, RepoPrefix: "repo", Target: semanticPlanningSource{files: files, bodies: bodies}}
			var report BuildReport
			closure, err := builder.affectedClosureContext(t.Context(), req, map[string]struct{}{"app/b.py": {}}, nil, &report)
			require.NoError(t, err)
			if keep {
				require.Contains(t, closure, "lib/a.py")
			} else {
				require.NotContains(t, closure, "lib/a.py")
			}
		})
	}
}

func TestColdOptionalFactsNormalEditSurvivesReopen(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "graph.sqlite")
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	writeFile(t, filepath.Join(root, "a.py"), "def F():\n    return 1\n")
	callerPath := filepath.Join(root, "b.py")
	writeFile(t, callerPath, "from a import F\ndef Caller():\n    return F()\n")
	store, err := store_sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() {
		if !store.Closed() {
			require.NoError(t, store.Close())
		}
	})
	reg := parser.NewRegistry()
	reg.Register(languages.NewPythonExtractor())
	mi := NewMultiIndexer(store, reg, search.NewNull(), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() {
		if !store.Closed() {
			require.NoError(t, mi.Close(context.Background()))
		}
	})
	_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root})
	require.NoError(t, err)
	facts, err := store.LoadRefFactsByFiles("repo", nil)
	require.NoError(t, err)
	require.Empty(t, facts, "cold completion should not eagerly duplicate all references")
	idx := mi.GetIndexer("repo")
	bumpMtime(t, callerPath, "from a import F\ndef Caller():\n    return F() + 1\n")
	_, err = idx.IncrementalReindexPaths(root, []string{callerPath})
	require.NoError(t, err)
	facts, err = store.LoadRefFactsByFiles("repo", []string{"repo/b.py"})
	require.NoError(t, err)
	require.NotEmpty(t, facts, "normal edit lifecycle must record its own facts")
	_, err = idx.restubIncomingRefs("repo/a.py")
	require.NoError(t, err)
	callerID := fnNodeID(t, store, "repo/b.py", "Caller")
	require.True(t, graph.IsUnresolvedTarget(callTargetFrom(t, store, callerID)))
	require.NoError(t, mi.Close(context.Background()))
	require.NoError(t, store.Close())
	reopened, err := store_sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	builder := &SparseGenerationBuilder{Registry: reg, Logger: zap.NewNop()}
	bodies := map[string]string{"b.py": "def Caller():\n    return 0\n", "a.py": "def F():\n    return 1\n"}
	files := make(map[string]source.FileMeta)
	for path, body := range bodies {
		files[path] = source.FileMeta{Path: path, Size: int64(len(body))}
	}
	var report BuildReport
	closure, err := builder.affectedClosureContext(t.Context(), BuildRequest{Base: reopened, RepoPrefix: "repo", Target: semanticPlanningSource{files: files, bodies: bodies}}, map[string]struct{}{"b.py": {}}, nil, &report)
	require.NoError(t, err)
	require.Contains(t, closure, "a.py")
}

func TestRefFactsReopenOldLineIDDiscovery(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprint(keep), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "graph.sqlite")
			store, err := store_sqlite.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() {
				if !store.Closed() {
					require.NoError(t, store.Close())
				}
			})
			old := &graph.Node{ID: "a.ts::F@10", Name: "F", Kind: graph.KindFunction, FilePath: "a.ts", Language: "typescript"}
			caller := &graph.Node{ID: "b.ts::Caller@2", Name: "Caller", Kind: graph.KindFunction, FilePath: "b.ts", Language: "typescript"}
			store.AddBatch([]*graph.Node{old, caller}, []*graph.Edge{{From: caller.ID, To: "unresolved::F", Kind: graph.EdgeCalls, FilePath: "b.ts"}})
			if keep {
				require.NoError(t, store.BulkSetRefFacts("", []graph.RefFact{{FromID: caller.ID, ToID: old.ID, Kind: string(graph.EdgeCalls), RefName: "F", FilePath: "b.ts", Lang: "typescript"}}))
			}
			require.NoError(t, store.Close())
			reopened, err := store_sqlite.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			idx := New(reopened, parser.NewRegistry(), config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			snap := idx.snapshotAffectedBy("a.ts")
			require.NotNil(t, snap)
			moved := &graph.Node{ID: "a.ts::F@20", Name: "F", Kind: graph.KindFunction, FilePath: "a.ts", Language: "typescript", Meta: map[string]any{"signature": "F(n: number)"}}
			delta := affectedByDelta(reopened, snap, []*graph.Node{moved})
			require.NotEmpty(t, delta)
			affected := idx.affectedFilesFor("a.ts", delta, snap)
			if keep {
				require.Contains(t, affected, "b.ts")
			} else {
				require.Empty(t, affected)
			}
		})
	}
}
