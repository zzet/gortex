//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
)

func externalLifetimeCheckout(t *testing.T, store *store_sqlite.Store) string {
	t.Helper()
	builderIsolateGit(t)
	dir := builderTempDir(t, "checkout")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, externalLifetimeTree("ToLower"))
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-q", "-m", "base")
	builderIndex(t, store, dir)
	externalLifetimeRequireBase(t, store)
	builderWriteFile(t, dir, "util.go", externalLifetimeTree("ToUpper")["util.go"])
	return dir
}

// A working-tree layer built by the per-file edit delta must compose to the
// same graph as a clean index of the edited tree.
func TestExternalLifetimeDirtyDelta(t *testing.T) {
	store := builderOpenStore(t, "dirty-base")
	dir := externalLifetimeCheckout(t, store)
	recordLastEditDelta(nil)
	generation, _, err := builderNewBuilder(store).BuildDirtyLayer(context.Background(), DirtyLayerRequest{
		Identity: builderDirtyIdentity(), Base: store, CheckoutRoot: dir,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	require.NoError(t, err)
	delta := LastEditDeltaReport()
	require.NotNil(t, delta, "must reach edit delta rather than sparse fallback")
	require.Contains(t, delta.Paths, "util.go")
	clean := builderOpenStore(t, "dirty-clean")
	builderIndex(t, clean, dir)
	externalLifetimeCompare(t, builderComposed(t, store, generation), clean)
}

// The sparse closure builder (forced here by a dependency-manifest hint) must
// withdraw the same dead stub.
func TestExternalLifetimeSparseFallback(t *testing.T) {
	store := builderOpenStore(t, "sparse-base")
	dir := externalLifetimeCheckout(t, store)
	target, err := source.NewFilesystemSource(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = target.Close() })
	recordLastEditDelta(nil)
	identity := builderDirtyIdentity()
	identity.GenerationKind = DirtyLayerGenerationKind
	generation, _, err := builderNewBuilder(store).buildWorkingTreeLayer(context.Background(), BuildRequest{
		Identity: identity, Base: store, Target: target, RootPath: dir,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		Changes: []LayerPathChange{{Path: "util.go", Kind: LayerPathModified}, {Path: "go.mod", Kind: LayerPathModified}},
	})
	require.NoError(t, err)
	require.Nil(t, LastEditDeltaReport(), "manifest fallback must bypass edit delta")
	clean := builderOpenStore(t, "sparse-clean")
	builderIndex(t, clean, dir)
	externalLifetimeCompare(t, builderComposed(t, store, generation), clean)
}

// The per-file delta re-derives inert files and then restates their prior
// rows. Retirement waits for the restatement: a stub only the re-derived rows
// lost must survive, while a candidate with no reference after it still goes.
func TestExternalLifetimeDirtyDeltaInertRestatement(t *testing.T) {
	store := builderOpenStore(t, "inert-stdlib")
	path := builderGraphPath(builderRepoPrefix, "inert.go")
	owner := &graph.Node{ID: path + "::Env", FilePath: path, Kind: graph.KindFunction, Name: "Env"}
	live := externalLifetimeSymbol("os", "Getenv")
	dead := externalLifetimeSymbol("os", "Getpid")
	module := &graph.Node{ID: builderRepoPrefix + "::module::go:os", Kind: graph.KindModule, Name: "os", Language: "go", RepoPrefix: builderRepoPrefix}
	flow := &graph.Edge{From: live.ID, To: owner.ID, Kind: graph.EdgeValueFlow, FilePath: path, Origin: graph.OriginASTResolved}
	member := func(n *graph.Node) *graph.Edge {
		return &graph.Edge{From: n.ID, To: module.ID, Kind: graph.EdgeMemberOf, Origin: graph.OriginASTResolved}
	}
	store.AddBatch([]*graph.Node{owner, live, dead, module}, []*graph.Edge{flow, member(live), member(dead)})
	dw := graph.NewDeltaWriter(store, builderContextDerivedHandle(t, store))
	idx := externalLifetimeIndexer(t, dw)
	idx.inertReparsed = map[string]struct{}{path: {}}
	dw.RemoveEdgesExact([]*graph.Edge{flow})
	dw.AddBatch([]*graph.Node{owner}, nil)
	idx.stdlibStubs.ids = map[string]struct{}{live.ID: {}, dead.ID: {}}
	require.False(t, idx.retireUnreferencedStdlibStubs(), "must wait for the inert restatement")
	_, _, skipped := dw.RestateBelowRows([]string{path})
	require.Empty(t, skipped)
	idx.inertReparsed = nil
	require.True(t, idx.retireUnreferencedStdlibStubs())

	require.NotNil(t, dw.GetNode(live.ID))
	require.NotNil(t, dw.GetNode(module.ID))
	require.Nil(t, dw.GetNode(dead.ID))
	require.Len(t, dw.GetOutEdges(live.ID), 2, "the restated flow and the membership survive")
	require.Empty(t, dw.Unsupported())
}

// Both ways to build a working-tree layer must hide the nodes of a package that
// the edited tree no longer calls.
func TestUnusedExternalPackagesLeaveWorkingTreeLayers(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "checkout")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, externalPackageTree())
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-q", "-m", "base")
	store := builderOpenStore(t, "packages-base")
	builderIndex(t, store, dir)

	changes := []LayerPathChange{{Path: "go.mod", Kind: LayerPathModified}}
	for i, step := range externalPackageSteps[:4] {
		kind := LayerPathModified
		switch {
		case step.content == "":
			kind = LayerPathDeleted
			require.NoError(t, os.Remove(filepath.Join(dir, step.file)))
		case externalPackageTree()[step.file] == "":
			kind = LayerPathAdded
			fallthrough
		default:
			builderWriteFile(t, dir, step.file, step.content)
		}
		changes = append(changes, LayerPathChange{Path: step.file, Kind: kind})
		clean := builderOpenStore(t, fmt.Sprintf("packages-clean-%d", i))
		builderIndex(t, clean, dir)

		recordLastEditDelta(nil)
		generation, _, err := builderNewBuilder(store).BuildDirtyLayer(context.Background(), DirtyLayerRequest{
			Identity: builderDirtyIdentity(), Base: store, CheckoutRoot: dir,
			RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		})
		require.NoError(t, err)
		require.NotNil(t, LastEditDeltaReport())
		externalPackageRequireFresh(t, step.name+", delta", builderComposed(t, store, generation), clean)

		target, err := source.NewFilesystemSource(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = target.Close() })
		identity := builderDirtyIdentity()
		identity.GenerationKind = DirtyLayerGenerationKind
		recordLastEditDelta(nil)
		generation, _, err = builderNewBuilder(store).buildWorkingTreeLayer(context.Background(), BuildRequest{
			Identity: identity, Base: store, Target: target, RootPath: dir,
			RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
			Changes: changes,
		})
		require.NoError(t, err)
		require.Nil(t, LastEditDeltaReport(), "a changed go.mod must bypass the edit delta")
		externalPackageRequireFresh(t, step.name+", sparse", builderComposed(t, store, generation), clean)
	}
}

func externalLifetimeSymbol(pkg, name string) *graph.Node {
	return &graph.Node{ID: builderRepoPrefix + "::stdlib::" + pkg + "::" + name, Kind: graph.KindFunction,
		Name: name, Language: "go", RepoPrefix: builderRepoPrefix,
		Meta: map[string]any{"external": true, "module_path": pkg, "module_role": "stdlib"}}
}
