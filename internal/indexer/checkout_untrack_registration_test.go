package indexer

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type committedUntrackRegistrationBarrier struct {
	*store_sqlite.Store
	entered chan struct{}
	release chan struct{}
}

func (s *committedUntrackRegistrationBarrier) PurgeUncatalogedRepoWithRestubsContext(
	ctx context.Context, prefix string, witness store_sqlite.PayloadInputRevision, restubs [][]graph.EdgeReindex,
) (bool, error) {
	committed, err := s.Store.PurgeUncatalogedRepoWithRestubsContext(ctx, prefix, witness, restubs)
	if committed && prefix == "notes" {
		close(s.entered)
		<-s.release
	}
	return committed, err
}

func TestConfirmedUntrackFencesSameRootRegistrationAcrossCommit(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	barrier := &committedUntrackRegistrationBarrier{Store: f.store, entered: make(chan struct{}), release: make(chan struct{})}
	f.mi.graph = barrier
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	makeNonGit := func(name string) config.RepoEntry {
		root := filepath.Join(f.dir, name)
		require.NoError(t, os.Mkdir(root, 0o700))
		writeFile(t, filepath.Join(root, name+".go"), "package notes\n\nfunc BeforeGit() {}\n")
		entry := config.RepoEntry{Path: root, Name: name}
		tracked, err := f.lc.Register(ctx, entry, TrackSourceMCP)
		require.NoError(t, err)
		require.NoError(t, tracked.CatalogErr)
		require.Empty(t, tracked.CheckoutID)
		return entry
	}
	target, survivor := makeNonGit("notes"), makeNonGit("survivor")
	oldMeta := f.mi.GetMetadata("notes")
	const originalNode = "notes/notes.go::BeforeGit"
	require.NotNil(t, f.store.GetNode(originalNode))
	preview, err := f.lc.PreviewUntrack(ctx, target.Path)
	require.NoError(t, err)
	require.Equal(t, UntrackPlanEvict, preview.Plan)
	require.Empty(t, preview.CheckoutID)
	require.Equal(t, target.Path, f.gitRepo("notes"), "turn the already indexed root into a real checkout")

	release := sync.OnceFunc(func() { close(barrier.release) })
	result := make(chan error, 1)
	joined := make(chan struct{})
	t.Cleanup(func() {
		release()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("owned committed untrack did not join")
		}
	})
	go func() {
		defer close(joined)
		_, err := f.lc.ApplyConfirmedUntrack(ctx, preview)
		result <- err
	}()
	select {
	case <-barrier.entered:
	case <-ctx.Done():
		t.Fatal("confirmed untrack did not commit before its lifecycle handoff")
	}
	require.Nil(t, f.store.GetNode(originalNode), "actual target SQL has committed")
	require.Same(t, oldMeta, f.mi.GetMetadata("notes"), "deduplication can still see the old registration")
	require.True(t, f.watcher.isAttached("notes"))

	_, err = f.lc.Register(ctx, target, TrackSourceMCP)
	require.ErrorIs(t, err, errRepositoryUntrackInProgress, "same-root deduplication cannot publish a checkout on the old owner's lane")
	_, found, err := f.catalog.GetDedicatedGraph(ctx, GraphIDFor("notes"))
	require.NoError(t, err)
	require.False(t, found)
	other, err := f.lc.Register(ctx, survivor, TrackSourceMCP)
	require.NoError(t, err)
	require.True(t, other.AlreadyTracked, "unrelated same-root registration continues")

	release()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("owned committed untrack did not finish")
	}
	require.Nil(t, f.mi.GetMetadata("notes"))
	require.False(t, f.watcher.isAttached("notes"))
	persisted, err := config.LoadGlobal(f.cfgPath)
	require.NoError(t, err)
	require.Nil(t, persisted.FindRepoByPath(target.Path))

	fresh, err := f.lc.Register(ctx, target, TrackSourceMCP)
	require.NoError(t, err)
	require.NoError(t, fresh.CatalogErr)
	require.False(t, fresh.AlreadyTracked)
	require.NotEmpty(t, fresh.CheckoutID)
	graph, found, err := f.catalog.GetDedicatedGraph(ctx, GraphIDFor("notes"))
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, fresh.CheckoutID, graph.OwnerCheckoutID)
	require.True(t, f.watcher.isAttached("notes"))
	require.NotNil(t, f.store.GetNode("notes/notes.go::A"))
}
