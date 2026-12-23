package indexer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// advanceFixture is a tracked dedicated repository with a published committed
// base and a Git watcher over its working copy.
//
// It is assembled in the order a daemon assembles it: the publication runtime
// is installed BEFORE any owner is registered (SetDedicatedBaseCleanupRuntime
// refuses a late installation), the repository is tracked, the initial base is
// published, and only then is the watcher built over the same Indexer the
// MultiWatcher would hand it.
//
// The repository carries a linked worktree (gitRepoWithDependent) because a
// committed base is published only where something can read one: the owner's
// own route stays on generation 0, so an owner-only family is declined with
// "no dependent checkout". A fixture about ADVANCEMENT has to be a family that
// publishes at all — TestAHeadMoveWithoutAConsumerPublishesNothing is the
// deliberately owner-only case.
type advanceFixture struct {
	*lifecycleFixture
	root      string
	prefix    string
	graphID   string
	publisher *InitialBasePublisher
	trigger   *DedicatedBaseAdvanceTrigger
	watcher   *GitWatcher
	baseGen   int64
}

func newAdvanceFixture(t *testing.T, name string) *advanceFixture {
	t.Helper()
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	installStartupPublisherRuntime(t, f)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	root := f.gitRepoWithDependent(name)
	registered, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
	require.NoError(t, err)
	require.NotEmpty(t, registered.Prefix)

	publisher := startupPublisher(t, f)
	initial := publisher.PublishRepo(ctx, registered.Prefix)
	require.NoError(t, initial.Err)
	require.Empty(t, initial.Skipped)
	require.Positive(t, initial.GenerationID)

	out := &advanceFixture{
		lifecycleFixture: f,
		root:             root,
		prefix:           registered.Prefix,
		graphID:          GraphIDFor(registered.Prefix),
		publisher:        publisher,
		trigger:          publisher.AdvanceTrigger(),
		baseGen:          initial.GenerationID,
	}
	require.NotNil(t, out.trigger)
	out.watcher = out.newWatcher(t)
	return out
}

// newWatcher builds the Git watcher exactly as MultiWatcher does — over the
// checkout root and the registered Indexer — and seeds lastSHA with the commit
// the base was published at, which is what a watcher that came up on a warmed
// repository has.
func (f *advanceFixture) newWatcher(t *testing.T) *GitWatcher {
	t.Helper()
	idx := f.mi.GetIndexer(f.prefix)
	require.NotNil(t, idx, "the tracked repository has no registered indexer")
	gw, err := NewGitWatcher(f.root, idx, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Stop() })
	gw.mu.Lock()
	gw.lastSHA = gitHead(t, f.root)
	gw.mu.Unlock()
	return gw
}

// commit makes one commit and returns its SHA.
func (f *advanceFixture) commit(t *testing.T, file, body, message string) string {
	t.Helper()
	writeFile(t, filepath.Join(f.root, file), body)
	runGit(t, f.root, "add", ".")
	runGit(t, f.root, "commit", "-q", "-m", message)
	return gitHead(t, f.root)
}

// reconcileAndWait drives the production HEAD-change path and joins whatever
// publication it queued.
func (f *advanceFixture) reconcileAndWait(t *testing.T) {
	t.Helper()
	f.watcher.reconcile("test")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	require.NoError(t, f.publisher.Wait(ctx))
}

// dispatchAndWait drives ONE observed HEAD movement through the trigger's
// production entry point and joins the publication it queued, returning the
// advance the trigger recorded.
//
// It replaces the trigger's old exported AdvanceRepo, which published
// synchronously outside the shared queue and outside the memo pre-check. Going
// through HeadChanged means a test asserts on the path the Git watcher actually
// takes.
//
// The join is the FIFO barrier, not InitialBasePublisher.Wait alone. Wait is
// the publisher's own accounting — it returns when every queued publication has
// been ATTEMPTED — and the trigger records the advance in a completion callback
// the worker runs afterwards, so a test that read Advances() straight after
// Wait was racing the callback it was there to observe. The barrier is a
// request enqueued behind this one whose own callback cannot run until every
// earlier request's has returned; see settlePublisher.
func (f *advanceFixture) dispatchAndWait(t *testing.T, root, commitOID string) DedicatedBaseAdvance {
	t.Helper()
	before := len(f.trigger.Advances())
	f.trigger.HeadChanged(f.prefix, root, commitOID)
	f.settlePublisher(t)
	advances := f.trigger.Advances()
	require.Greater(t, len(advances), before,
		"the production dispatch recorded no advance for %s", shortCommit(commitOID))
	return advances[len(advances)-1]
}

// generations lists this fixture's committed generations, oldest first.
func (f *advanceFixture) generations(t *testing.T) []store_sqlite.ViewGeneration {
	t.Helper()
	return dedicatedGenerations(t, f.lifecycleFixture, f.graphID)
}

func (f *advanceFixture) activeGeneration(t *testing.T) int64 {
	t.Helper()
	return f.familyOf(f.prefix).ActiveGenerationID
}

// gitTree resolves a commit's tree the way the trigger does.
func gitTree(t *testing.T, root, commitOID string) string {
	t.Helper()
	tree, err := dedicatedBaseCommitTree(context.Background(), root, commitOID)
	require.NoError(t, err)
	return tree
}
