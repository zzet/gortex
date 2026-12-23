//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reach"
)

type layerBuildResult struct {
	generation int64
	err        error
}

// startDirtyLayer builds req on a goroutine of its own.
func startDirtyLayer(b *SparseGenerationBuilder, req DirtyLayerRequest) <-chan layerBuildResult {
	done := make(chan layerBuildResult, 1)
	go func() {
		generation, _, err := b.BuildDirtyLayer(context.Background(), req)
		done <- layerBuildResult{generation, err}
	}()
	return done
}

// storedFile is one file's rows and every edge at its nodes.
func storedFile(store graph.Store, path string) ([]*graph.Node, []*graph.Edge) {
	nodes := store.GetFileNodes(path)
	var edges []*graph.Edge
	for _, e := range store.AllEdges() {
		if e.FilePath == path {
			edges = append(edges, e)
			continue
		}
		for _, n := range nodes {
			if e.From == n.ID || e.To == n.ID {
				edges = append(edges, e)
				break
			}
		}
	}
	return nodes, edges
}

// TestWorktreeSaveRunsBesideAPrimaryWrite: a worktree save over a published
// base neither waits for a primary write nor retires the primary's impact
// records, and the rows the write is replacing do not show in its result.
func TestWorktreeSaveRunsBesideAPrimaryWrite(t *testing.T) {
	f := newDedicatedDeltaFixture(t)
	index := func(store *store_sqlite.Store) {
		idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
		defer idx.Close()
		idx.SetRepoPrefix(f.request.RepoPrefix)
		idx.SetWorkspaceID(f.request.WorkspaceID)
		idx.SetProjectID(f.request.ProjectID)
		_, err := idx.Index(f.request.RootPath)
		require.NoError(t, err)
	}
	corpus := f.builder.Store.AtGeneration(0)
	index(corpus)
	require.NoError(t, os.WriteFile(filepath.Join(f.request.RootPath, "base.go"),
		[]byte("package dedicated\n\nfunc Committed() string { return \"edited\" }\nfunc Caller() string { Unrelated(); return Committed() }\n"), 0o600))

	before := reach.BuildCounter()
	finish := reach.BeginTopologyMutation(corpus)
	stop, stopped := make(chan struct{}), make(chan struct{})
	path := f.request.RepoPrefix + "/base.go"
	nodes, edges := storedFile(corpus, path)
	require.NotEmpty(t, nodes)
	go func() {
		defer close(stopped)
		for {
			corpus.EvictFile(path)
			corpus.AddBatch(nodes, edges)
			select {
			case <-stop:
				return
			default:
			}
		}
	}()

	base := f.base.(commitLayerBase)
	base.stack = []int64{f.baseClaim.GenerationID}
	done := startDirtyLayer(f.builder, DirtyLayerRequest{
		Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: f.request.Identity.GraphID, LayerID: "layer-worktree", CheckoutID: "checkout-worktree"},
		Base:     base, CheckoutRoot: f.request.RootPath,
		RepoPrefix: f.request.RepoPrefix, WorkspaceID: f.request.WorkspaceID, ProjectID: f.request.ProjectID,
	})
	var built layerBuildResult
	beside := true
	select {
	case built = <-done:
	case <-time.After(30 * time.Second):
		beside = false
	}
	close(stop)
	<-stopped
	finish(false)
	if !beside {
		built = <-done
	}
	require.NoError(t, built.err)
	require.True(t, beside, "the worktree save waited for the primary write")
	require.Equal(t, before, reach.BuildCounter(), "the worktree save retired the primary's impact records")

	layer, err := graphview.NewGenerationLayer(f.builder.Store.AtGeneration(built.generation))
	require.NoError(t, err)
	gotNodes, gotEdges := dedicatedDeltaStructure(graph.NewOverlaidViewWithLayer(f.base, layer))
	fresh := builderOpenStore(t, "fresh")
	index(fresh)
	wantNodes, wantEdges := dedicatedDeltaStructure(fresh)
	require.Equal(t, wantNodes, gotNodes)
	require.Equal(t, wantEdges, gotEdges)
}

// TestWorktreeSaveOverTheLiveCorpusWaitsForAPrimaryWrite: without a published
// base the save reads the primary's own rows, so it must not see a file that
// is evicted but not written again yet.
func TestWorktreeSaveOverTheLiveCorpusWaitsForAPrimaryWrite(t *testing.T) {
	for name, edit := range map[string][2]string{
		"same file": {"core.go", "package fixture\n\ntype Options struct{}\n\nfunc Compute(o Options) {\n\tHelper()\n\tIsland()\n}\n"},
		"caller":    {"caller.go", "package fixture\n\nfunc Run() {\n\tIsland()\n\tCompute(Options{})\n}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			builderIsolateGit(t)
			dir := builderTempDir(t, "checkout")
			builderGit(t, dir, "init", "--initial-branch=main")
			builderWriteTree(t, dir, builderTreeA())
			builderGit(t, dir, "add", "-A")
			builderGit(t, dir, "commit", "-m", "A")
			store := builderOpenStore(t, "base")
			builderIndex(t, store, dir)
			builderWriteFile(t, dir, edit[0], edit[1])

			path := builderRepoPrefix + "/core.go"
			nodes, edges := storedFile(store, path)
			require.NotEmpty(t, nodes)
			before := reach.BuildCounter()
			finish := reach.BeginTopologyMutation(store)
			store.EvictFile(path)
			req := DirtyLayerRequest{
				Identity: builderDirtyIdentity(), Base: commitLayerBase{Reader: store, corpus: store}, CheckoutRoot: dir,
				RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
			}
			done := startDirtyLayer(builderNewBuilder(store), req)
			var built layerBuildResult
			finished := false
			select {
			case built = <-done:
				finished = true
			case <-time.After(2 * time.Second):
			}
			store.AddBatch(nodes, edges)
			finish(false)
			if !finished {
				built = <-done
				if errors.Is(built.err, ErrDirtySnapshotChanged) {
					// The base moved after the save sampled it: the save is
					// refused and built again, as the coordinator does.
					built = <-startDirtyLayer(builderNewBuilder(store), req)
				}
			}
			require.NoError(t, built.err)
			if finished {
				t.Error("the worktree save read the primary while a file was being replaced")
			}
			require.Equal(t, before, reach.BuildCounter(), "the worktree save retired the primary's impact records")

			fresh := builderOpenStore(t, "fresh")
			builderIndex(t, fresh, dir)
			builderAssertReadersAgree(t, builderComposed(t, store, built.generation), fresh)
		})
	}
}
