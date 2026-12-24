//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graphview"
)

// contractCommitFixture is a repository whose checkout has moved on since an
// older commit, with a view of that commit. The store for accepted text is
// too small for any of the files.
func contractCommitFixture(t *testing.T, older, now map[string]string) (*contractLinkedWorktree, *graphview.RepoView) {
	t.Helper()
	builderIsolateGit(t)
	f := newContractJobFixture(t, now)
	w := newContractLinkedWorktree(t, f, now, "routes.go")
	owner := &CheckoutLifecycle{mi: f.mi}
	require.NoError(t, owner.SetContractCoreRuntime(*w.builder.contractCoreRuntime))
	w.builder = owner.installContractCoreBuilder(w.builder)
	cache := f.mi.contractAcceptedSources()
	cache.mu.Lock()
	cache.limit = 1
	cache.mu.Unlock()
	cache.put(contractInputHash([]byte("!")), []byte("!"))

	builderGit(t, f.root, "init", "-q")
	commit := func(files map[string]string) string {
		builderWriteTree(t, f.root, files)
		builderGit(t, f.root, "add", "-A")
		builderGit(t, f.root, "commit", "-q", "-m", "files")
		return builderGit(t, f.root, "rev-parse", "HEAD^{tree}")
	}
	olderTree, nowTree := commit(older), commit(now)
	generation, report, err := w.builder.BuildCommitLayer(t.Context(), CommitLayerRequest{
		Identity:      GenerationIdentity{OwnerKind: refViewOwnerKind, GraphID: w.graphID, LayerID: "older", ProvenanceCommitOID: "commit-older", CreatedAt: time.Now().Unix()},
		Base:          f.store.AtGeneration(0),
		RepoDir:       f.root,
		BaseTreeOID:   nowTree,
		TargetTreeOID: olderTree,
		RootPath:      f.root,
		RepoPrefix:    "fixture",
		WorkspaceID:   "fixture",
		ProjectID:     "fixture",
	})
	require.NoError(t, err)
	require.False(t, report.ClosureTruncated)
	return w, w.generationView(t, generation)
}

func contractCommitFiles() (older, now map[string]string) {
	now = map[string]string{"routes.go": jobRoutes, "consts.go": jobConsts, "helper.go": jobHelper}
	older = map[string]string{
		"routes.go":  strings.ReplaceAll(jobRoutes, "RoutePath", `"/older"`),
		"consts.go":  jobConsts,
		"removed.go": "package fixture\nfunc registerRemoved(r Router) { r.POST(\"/removed\", removed) }\nfunc removed() {}\n",
	}
	return older, now
}

// TestContractsOfACommitWhoseFilesLeftTheDisk: the contracts of an older
// commit are those of a checkout of it, also when the disk has another version
// of a file, or none, and no text is kept in memory.
func TestContractsOfACommitWhoseFilesLeftTheDisk(t *testing.T) {
	older, now := contractCommitFiles()
	w, view := contractCommitFixture(t, older, now)
	report, err := w.jobOf(t, view, "", nil)
	require.NoError(t, err)
	require.True(t, report.Published)
	contracts := w.contractsOf(t, view, "")
	require.Subset(t, contractIDs(contracts), []string{"http::GET::/older", "http::POST::/removed"})
	require.Equal(t, contractMeta(coldContracts(t, older)), contractMeta(contracts))
}

func TestContractCommitTextIsReadFromGitOnlyWhenNeeded(t *testing.T) {
	older, now := contractCommitFiles()
	w, view := contractCommitFixture(t, older, now)
	f := w.f
	inputs, err := f.options.Materializer.CaptureContractInputs(t.Context(), view, "fixture", "")
	require.NoError(t, err)
	snapshot, _, err := NewContractFollowupCapture(f.options)(t.Context(), view, inputs, "fixture", "")
	require.NoError(t, err)
	defer snapshot.Release()
	files := make(map[string]ContractFollowupFile)
	for _, file := range snapshot.Files {
		files[file.Path] = file
	}
	var processes atomic.Int64
	ctx := gitcmd.WithSpawnCounter(t.Context(), &processes)
	read := func(ctx context.Context, name string) (string, error) {
		file, found := files["fixture/"+name]
		require.True(t, found, name)
		text, err := snapshot.ReadPinned(ctx, file, file.SourceFingerprint)
		return string(text), err
	}

	text, err := read(ctx, "consts.go")
	require.NoError(t, err)
	require.Equal(t, older["consts.go"], text)
	require.Zero(t, processes.Load(), "the disk has this text")

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = read(canceled, "routes.go")
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, processes.Load())

	text, err = read(ctx, "routes.go")
	require.NoError(t, err)
	require.Equal(t, older["routes.go"], text)
	listed := processes.Load()
	require.Positive(t, listed)
	text, err = read(ctx, "removed.go")
	require.NoError(t, err)
	require.Equal(t, older["removed.go"], text)

	// Neither the disk nor the commit has this text.
	routes := files["fixture/routes.go"]
	other := contractInputHash([]byte("another text"))
	for _, path := range []string{"fixture/routes.go", "fixture/helper.go", "fixture/nowhere.go"} {
		file := routes
		file.Path = path
		data, err := snapshot.ReadPinned(ctx, file, other)
		require.ErrorIs(t, err, errContractSourceMoved, path)
		require.Nil(t, data, path)
	}
	outside := routes
	outside.Path = "fixture/../routes.go"
	_, err = snapshot.ReadPinned(ctx, outside, routes.SourceFingerprint)
	require.ErrorIs(t, err, errContractSourcePath)
	require.Equal(t, listed, processes.Load(), "the tree is listed once")
}

func TestContractCommitSource(t *testing.T) {
	older, now := contractCommitFiles()
	w, view := contractCommitFixture(t, older, now)
	catalog := w.f.store.Catalog()
	prepared, err := PrepareContractCaptureSource(view)
	require.NoError(t, err)
	defer prepared.Release()
	commit := newContractCommitSource(catalog, prepared, w.f.root, nil)
	require.NotNil(t, commit)
	defer commit.close()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = commit.open(canceled)
	require.Error(t, err)
	tree, err := commit.open(t.Context())
	require.NoError(t, err, "a caller that gave up does not end the reads of the others")
	again, err := commit.open(t.Context())
	require.NoError(t, err)
	require.Same(t, tree, again)
	commit.close()
	_, err = commit.open(t.Context())
	require.Error(t, err)

	// A tree that cannot be read is asked for once.
	var processes atomic.Int64
	ctx := gitcmd.WithSpawnCounter(t.Context(), &processes)
	broken := newContractCommitSource(catalog, prepared, t.TempDir(), nil)
	_, err = broken.open(ctx)
	require.Error(t, err)
	asked := processes.Load()
	_, err = broken.open(ctx)
	require.Error(t, err)
	require.Equal(t, asked, processes.Load())

	// The main checkout and a worktree have their files on disk.
	require.Nil(t, newContractCommitSource(catalog, nil, w.f.root, nil))
	route, found, err := catalog.GetCheckoutRoute(t.Context(), contractLinkedCheckout)
	require.NoError(t, err)
	require.True(t, found)
	route.RouteEpoch++
	require.NoError(t, catalog.UpsertCheckoutRoute(t.Context(), route))
	linked, err := PrepareContractCaptureSource(w.view(t))
	require.NoError(t, err)
	defer linked.Release()
	require.Nil(t, newContractCommitSource(catalog, linked, w.f.root, nil))
}
