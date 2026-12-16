package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reach"
)

type withdrawnUntrackStore struct {
	*store_sqlite.Store
	refuse             func(context.Context) error
	stopAfterNodeChunk bool
}

func (s *withdrawnUntrackStore) PurgeUncatalogedRepoWithRestubsContext(
	ctx context.Context, prefix string, witness store_sqlite.PayloadInputRevision, restubs [][]graph.EdgeReindex,
) (bool, error) {
	if err := s.refuse(ctx); err != nil {
		return false, err
	}
	return s.Store.PurgeUncatalogedRepoWithRestubsContext(ctx, prefix, witness, restubs)
}

func (s *withdrawnUntrackStore) DrainUnreferencedBaseRepoRowsGatedContext(
	ctx context.Context, prefix string, gate store_sqlite.BaseDrainChunkGate, progress store_sqlite.BaseDrainProgress,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return s.Store.DrainUnreferencedBaseRepoRowsGatedContext(ctx, prefix, gate, func(phase string, count int) {
		progress(phase, count)
		if s.stopAfterNodeChunk && phase == "unreferenced_nodes" {
			cancel()
		}
	})
}

func registerDrainableUntrackRepo(t *testing.T, f *lifecycleFixture) (config.RepoEntry, UntrackPreview) {
	t.Helper()
	const prefix = "withdrawn"
	root := filepath.Join(f.dir, prefix)
	require.NoError(t, os.Mkdir(root, 0o700))
	var source strings.Builder
	source.WriteString("package notes\n")
	for n := range 1100 {
		fmt.Fprintf(&source, "func Node%04d() {}\n", n)
	}
	writeFile(t, filepath.Join(root, "notes.go"), source.String())
	entry := config.RepoEntry{Path: root, Name: prefix}
	tracked, err := f.lc.Register(t.Context(), entry, TrackSourceMCP)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	require.Empty(t, tracked.CheckoutID)
	drainable, err := f.store.BaseRepoRowsDrainableContext(t.Context(), prefix)
	require.NoError(t, err)
	require.True(t, drainable)
	preview, err := f.lc.PreviewUntrack(t.Context(), root)
	require.NoError(t, err)
	require.Equal(t, UntrackPlanEvict, preview.Plan)
	return entry, preview
}

func TestConfirmedUntrackKeepsExactFenceAfterDrainAndCommitRefusal(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)

	entered, resume := make(chan struct{}), make(chan struct{})
	fallbackEntered, fallbackResume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	unblockFallback := sync.OnceFunc(func() { close(fallbackResume) })
	var commitCtx context.Context
	var calls int
	barrier := &withdrawnUntrackStore{Store: f.store, refuse: func(ctx context.Context) error {
		calls++
		if calls == 1 {
			commitCtx = ctx
			close(entered)
			<-resume
		}
		if calls == 2 {
			close(fallbackEntered)
			<-fallbackResume
		}
		if calls <= 2 {
			return errInjectedRepositoryPurge
		}
		return nil
	}}
	f.mi.graph = barrier
	entry, preview := registerDrainableUntrackRepo(t, f)
	const survivor = "survivor"
	survivorRoot := filepath.Join(f.dir, survivor)
	require.NoError(t, os.Mkdir(survivorRoot, 0o700))
	writeFile(t, filepath.Join(survivorRoot, "notes.go"), "package survivor\nfunc Kept() {}\n")
	_, err := f.lc.Register(ctx, config.RepoEntry{Path: survivorRoot, Name: survivor}, TrackSourceMCP)
	require.NoError(t, err)
	survivorMeta := f.mi.GetMetadata(survivor)
	require.NotNil(t, survivorMeta)
	idx := f.mi.GetIndexer(preview.Prefix)
	lane := idx.repositoryMutations()
	var result UntrackResult
	var applyErr error
	joined := make(chan struct{})
	t.Cleanup(func() {
		unblock()
		unblockFallback()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("confirmed untrack did not join")
		}
	})
	go func() {
		defer close(joined)
		result, applyErr = f.lc.ApplyConfirmedUntrack(ctx, preview)
	}()

	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("confirmed untrack did not reach its final cut")
	}
	snapshot, err := config.LoadGlobal(f.cfgPath)
	require.NoError(t, err)
	require.Nil(t, snapshot.FindRepoByPath(entry.Path))
	require.Nil(t, f.store.GetNode("withdrawn/notes.go::Node0000"))
	load, ok := f.mi.RepoLoadFor(entry.Path)
	require.True(t, ok)
	phase, remaining, ok := load.UntrackProgress()
	require.True(t, ok)
	require.Equal(t, "finalizing", phase)
	require.Positive(t, remaining)
	require.Less(t, remaining, preview.uncatalogedOwner.meta.NodeCount+preview.uncatalogedOwner.meta.EdgeCount)

	_, err = f.lc.Register(ctx, entry, TrackSourceMCP)
	require.ErrorIs(t, err, errRepositoryUntrackInProgress)
	require.ErrorIs(t, idx.IndexFile(filepath.Join(entry.Path, "notes.go")), errRepositoryUntrackInProgress)

	// The fallback must reach its write while still holding the admission
	// that owned the spent preview. It also refuses that write, leaving the
	// captured continuation available for a repeated public untrack.
	unblock()
	select {
	case <-fallbackEntered:
	case <-ctx.Done():
		t.Fatal("confirmed untrack did not enter its owned fallback")
	}
	lane.mu.Lock()
	held, closed := lane.untrackAdmission, lane.closed
	lane.mu.Unlock()
	require.True(t, closed)
	require.NotNil(t, held)
	require.Same(t, preview.uncatalogedOwner.meta, held.expected.meta)
	_, err = f.lc.Register(ctx, entry, TrackSourceMCP)
	require.Error(t, err)
	require.ErrorIs(t, lane.runExclusiveLaneOnlyFor(ctx, OutputEntryIndexFile, func() error {
		t.Error("partially drained repository accepted a mutation")
		return nil
	}), errRepositoryMutationCoordinatorClosed)
	unblockFallback()
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal("confirmed untrack did not return after the refusal")
	}
	require.NoError(t, applyErr)
	require.True(t, result.Pending)
	require.ErrorIs(t, commitCtx.Err(), context.Canceled)
	require.Nil(t, f.mi.GetMetadata(preview.Prefix))
	f.mi.mu.RLock()
	state := f.mi.pendingRepositoryUntracks[preview.Prefix]
	f.mi.mu.RUnlock()
	require.NotNil(t, state)
	require.Same(t, lane, state.coordinator)
	require.Same(t, preview.uncatalogedOwner.meta, state.metadata)
	_, err = f.lc.Register(ctx, entry, TrackSourceMCP)
	require.Error(t, err)
	load, ok = f.mi.RepoLoadFor(entry.Path)
	require.True(t, ok)
	phase, remaining, ok = load.UntrackProgress()
	require.True(t, ok)
	require.Equal(t, "pending", phase)
	require.Positive(t, remaining)

	// A catalog checkout can appear without handing it the incumbent's
	// closed lane. Observing it must refuse generic continuation before work.
	const familyID, checkoutID = "retry-competitor-family", "retry-competitor-checkout"
	gitDir := filepath.Join(entry.Path, ".git")
	require.NoError(t, f.catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
		FamilyID: familyID, CommonDirIdentity: gitDir, State: "family_ready",
	}))
	require.NoError(t, f.catalog.UpsertCheckout(ctx, store_sqlite.Checkout{
		CheckoutID: checkoutID, Incarnation: "retry-competitor-incarnation", FamilyID: familyID,
		RootPath: entry.Path, GitDir: gitDir, AdminName: "main", State: store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeAutomatic, EffectiveMode: store_sqlite.CheckoutModeAutomatic,
	}))
	competitor, found, err := f.catalog.GetCheckout(ctx, checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	refused, err := f.lc.PreviewUntrack(ctx, entry.Path)
	require.ErrorIs(t, err, errPrefixOwnerChanged)
	require.Nil(t, refused.withdrawn)
	require.Equal(t, 2, calls)
	require.Same(t, state, f.mi.withdrawnUntrackFor(entry.Path))
	require.Nil(t, f.cm.Global().FindRepoByPath(entry.Path))
	stillPending, ok := f.mi.RepoLoadFor(entry.Path)
	require.True(t, ok)
	stillPhase, stillRemaining, ok := stillPending.UntrackProgress()
	require.True(t, ok)
	require.Equal(t, phase, stillPhase)
	require.Equal(t, remaining, stillRemaining)
	lane.mu.Lock()
	stillHeld, stillClosed := lane.untrackAdmission, lane.closed
	lane.mu.Unlock()
	require.Same(t, held, stillHeld)
	require.True(t, stillClosed)
	current, found, err := f.catalog.GetCheckout(ctx, checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, competitor, current)

	// Remove only the injected catalog row, then follow the generic MCP
	// confirmation path with a fresh preview of the same durable incumbent.
	require.NoError(t, f.catalog.DeleteCheckout(ctx, checkoutID))
	retry, err := f.lc.PreviewUntrack(ctx, entry.Path)
	require.NoError(t, err)
	require.Equal(t, preview.Prefix, retry.Prefix)
	require.Equal(t, UntrackPlanEvict, retry.Plan)
	require.Empty(t, retry.CheckoutID)
	require.Same(t, state, retry.withdrawn)
	_, err = f.lc.RetryPendingUntrack(ctx, filepath.Join(entry.Path, "notes.go"))
	require.ErrorIs(t, err, ErrCheckoutNotTracked)
	result, err = f.lc.ApplyConfirmedUntrack(ctx, retry)
	require.NoError(t, err)
	require.False(t, result.Pending)
	require.Equal(t, preview.Prefix, result.Prefix)
	require.Equal(t, 3, calls)
	_, ok = f.mi.RepoLoadFor(entry.Path)
	require.False(t, ok)
	require.Empty(t, f.store.OrphanRepoPrefixes([]string{survivor}))
	require.Same(t, survivorMeta, f.mi.GetMetadata(survivor))
	require.NotNil(t, f.cm.Global().FindRepoByPath(survivorRoot))
	require.NotNil(t, f.store.GetNode("survivor/notes.go::Kept"))

	fresh, err := f.lc.Register(ctx, entry, TrackSourceMCP)
	require.NoError(t, err)
	require.False(t, fresh.AlreadyTracked)
	_, err = f.lc.ApplyConfirmedUntrack(ctx, retry)
	require.ErrorIs(t, err, errPrefixOwnerChanged)
	require.NotNil(t, f.store.GetNode("withdrawn/notes.go::Node0000"))
}

func TestConfirmedUntrackReopenAfterDurablePartialDrain(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	barrier := &withdrawnUntrackStore{Store: f.store, stopAfterNodeChunk: true, refuse: func(context.Context) error {
		return errInjectedRepositoryPurge
	}}
	f.mi.graph = barrier
	entry, preview := registerDrainableUntrackRepo(t, f)
	// Interrupt after a committed chunk while some provider rows still
	// remain. A held final-cut refusal models stopping before completion.
	var chunks int
	restore := store_sqlite.SetBaseDrainChunkHookForTest(func(prefix, phase string, _ int) {
		if prefix == preview.Prefix && phase == "unreferenced_nodes" {
			chunks++
		}
	})
	t.Cleanup(restore)
	out, err := f.lc.ApplyConfirmedUntrack(t.Context(), preview)
	require.NoError(t, err)
	require.True(t, out.Pending)
	require.Equal(t, 1, chunks)

	f.restart()
	require.Nil(t, f.cm.Global().FindRepoByPath(entry.Path))
	require.Nil(t, f.mi.GetMetadata(preview.Prefix))
	require.Nil(t, f.store.GetNode("withdrawn/notes.go::Node0000"))
	require.NotNil(t, f.store.GetNode("withdrawn/notes.go::Node1099"), "the final cut still has real payload to remove")
	require.Equal(t, []string{preview.Prefix}, f.store.OrphanRepoPrefixes(nil))
	// Warmup discovers the prefix from the store against the config roots
	// and uses this same orphan purge before registering its known roots.
	require.NoError(t, f.store.PurgeRepoContext(t.Context(), preview.Prefix))
	require.Empty(t, f.store.OrphanRepoPrefixes(nil))
}

func TestConfirmedUntrackConfigWriteFailurePreservesWholeRepository(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	entry, preview := registerDrainableUntrackRepo(t, f)
	gc := f.cm.Global()
	dataFile := filepath.Join(f.dir, "not-a-directory")
	require.NoError(t, os.WriteFile(dataFile, []byte("blocking config directory"), 0o600))
	gc.SetConfigPath(filepath.Join(dataFile, "config.yaml"))
	t.Cleanup(func() { gc.SetConfigPath(f.cfgPath) })

	out, err := f.lc.ApplyConfirmedUntrack(t.Context(), preview)
	require.Error(t, err)
	require.False(t, out.Pending)
	persisted, err := config.LoadGlobal(f.cfgPath)
	require.NoError(t, err)
	require.NotNil(t, persisted.FindRepoByPath(entry.Path))
	require.NotNil(t, gc.FindRepoByPath(entry.Path))
	require.Same(t, preview.uncatalogedOwner.meta, f.mi.GetMetadata(preview.Prefix))
	require.NotNil(t, f.store.GetNode("withdrawn/notes.go::Node0000"))
	load, ok := f.mi.RepoLoadFor(entry.Path)
	require.True(t, ok)
	require.True(t, load.State.Ready())

	gc.SetConfigPath(f.cfgPath)
	tracked, err := f.lc.Register(t.Context(), entry, TrackSourceMCP)
	require.NoError(t, err)
	require.True(t, tracked.AlreadyTracked)
}

func TestWithdrawnUntrackShutdownDoesNotWaitForTopologyAdmission(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	var wholePurgeCalled bool
	f.mi.graph = &withdrawnUntrackStore{Store: f.store, refuse: func(context.Context) error {
		wholePurgeCalled = true
		return errInjectedRepositoryPurge
	}}
	entry, preview := registerDrainableUntrackRepo(t, f)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)

	held := make(chan func(), 1)
	resume := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	atChunk := sync.OnceFunc(func() {
		finish := reach.BeginTopologyMutation(f.store)
		held <- sync.OnceFunc(func() { finish(false) })
		<-resume
	})
	restore := store_sqlite.SetBaseDrainChunkHookForTest(func(prefix, phase string, _ int) {
		if prefix == preview.Prefix && phase == "unreferenced_nodes" {
			atChunk()
		}
	})
	t.Cleanup(restore)

	var releaseTopology func()
	var out UntrackResult
	var applyErr error
	joined := make(chan struct{})
	t.Cleanup(func() {
		unblock()
		if releaseTopology != nil {
			releaseTopology()
		} else {
			select {
			case release := <-held:
				release()
			default:
			}
		}
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("withdrawn untrack did not join")
		}
	})
	go func() {
		defer close(joined)
		out, applyErr = f.lc.ApplyConfirmedUntrack(ctx, preview)
	}()

	select {
	case releaseTopology = <-held:
	case <-ctx.Done():
		t.Fatal("withdrawn untrack never committed a drain chunk")
	}
	f.lc.Cancel()
	unblock()
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal("withdrawn untrack waited for unrelated topology admission after shutdown")
	}
	require.NoError(t, applyErr)
	require.True(t, out.Pending)
	require.False(t, wholePurgeCalled, "shutdown cancellation must not start a whole-payload fallback")
	persisted, err := config.LoadGlobal(f.cfgPath)
	require.NoError(t, err)
	require.Nil(t, persisted.FindRepoByPath(entry.Path), "pending cleanup must retain durable withdrawal")
	require.Nil(t, f.mi.GetMetadata(preview.Prefix))
	load, ok := f.mi.RepoLoadFor(entry.Path)
	require.True(t, ok)
	phase, remaining, ok := load.UntrackProgress()
	require.True(t, ok)
	require.Equal(t, "pending", phase)
	require.Positive(t, remaining)
	state := f.mi.withdrawnUntrackFor(entry.Path)
	require.NotNil(t, state)
	require.Same(t, preview.uncatalogedOwner.meta, state.metadata)
	require.Nil(t, f.store.GetNode("withdrawn/notes.go::Node0000"))
	require.NotNil(t, f.store.GetNode("withdrawn/notes.go::Node1099"))
}

func TestConfirmedUntrackLetsSiblingEditPublishBetweenChunks(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	_, preview := registerDrainableUntrackRepo(t, f)
	root := filepath.Join(f.dir, "survivor")
	require.NoError(t, os.Mkdir(root, 0o700))
	path := filepath.Join(root, "notes.go")
	writeFile(t, path, "package survivor\nfunc BeforeEdit() {}\n")
	_, err := f.lc.Register(t.Context(), config.RepoEntry{Path: root, Name: "survivor"}, TrackSourceMCP)
	require.NoError(t, err)
	survivor := f.mi.GetIndexer("survivor")
	require.NotNil(t, survivor)

	entered, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	atChunk := sync.OnceFunc(func() {
		close(entered)
		<-resume
	})
	restore := store_sqlite.SetBaseDrainChunkHookForTest(func(prefix, phase string, _ int) {
		if prefix == preview.Prefix && phase == "unreferenced_nodes" {
			atChunk()
		}
	})
	t.Cleanup(restore)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	untrack := make(chan error, 1)
	edit := make(chan error, 1)
	untrackJoined := make(chan struct{})
	var editJoined chan struct{}
	t.Cleanup(func() {
		unblock()
		for _, joined := range []chan struct{}{untrackJoined, editJoined} {
			if joined == nil {
				continue
			}
			select {
			case <-joined:
			case <-time.After(5 * time.Second):
				t.Error("untrack fixture worker did not join")
			}
		}
	})
	go func() {
		defer close(untrackJoined)
		_, err := f.lc.ApplyConfirmedUntrack(ctx, preview)
		untrack <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("untrack never committed a drain chunk")
	}
	require.Nil(t, f.store.GetNode("withdrawn/notes.go::Node0000"))
	require.NotNil(t, f.store.GetNode("withdrawn/notes.go::Node1099"))
	writeFile(t, path, "package survivor\nfunc AfterEdit() {}\n")
	editJoined = make(chan struct{})
	go func() {
		defer close(editJoined)
		edit <- survivor.IndexFile(path)
	}()
	select {
	case err := <-edit:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("sibling edit waited for the paused untrack")
	}
	require.NotNil(t, f.store.GetNode("survivor/notes.go::AfterEdit"))
	unblock()
	select {
	case err := <-untrack:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("untrack did not finish")
	}
	require.NotNil(t, f.store.GetNode("survivor/notes.go::AfterEdit"))
}
