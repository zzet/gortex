//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/viewmetrics"
	"go.uber.org/zap"
)

func TestByteMutationHandoffDrainsAttemptAndPreservesExactTickets(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	f, c, l := newCheckoutMutationFixture(t)
	p := newMotionContextProvider(t, c)
	old := queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc FirstHelper() {}\n")
	done := semanticMotionCycle(t, c, t.Context(), p)
	semanticMotionReceive(t, p.started)
	require.Zero(t, f.route().DirtyGenerationID)
	path := filepath.Join(f.worktree, "byte.go")
	before := []byte("package fixture\nfunc ByteBefore() {}\n")
	require.NoError(t, os.WriteFile(path, before, 0600))
	type admission struct {
		m   *CheckoutMutation
		err error
	}
	got := make(chan admission, 1)
	incarnation := byteFixtureIncarnation(t, f)
	go func() {
		m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, incarnation)
		got <- admission{m, err}
	}()
	semanticMotionReceive(t, p.canceled)
	assertCheckoutRefreshPending(t, old)
	select {
	case <-got:
		t.Fatal("physical authority returned before canceled provider drained")
	default:
	}
	disk, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, disk)
	failedID := p.generation.Load()
	p.unblock()
	semanticMotionReceive(t, done)
	c.publication.mu.Lock()
	stalls := c.publication.consecutive
	c.publication.mu.Unlock()
	require.Zero(t, stalls, "owned preemption must not be accounted as a failed publication or motion")
	result := semanticMotionReceive(t, got)
	require.NoError(t, result.err)
	require.NotNil(t, result.m)
	m := result.m
	defer m.Close()
	assertCheckoutRefreshPending(t, old)
	require.NoError(t, m.Prepare(t.Context()))
	builderWriteFile(t, f.worktree, "byte.go", "package fixture\nfunc ByteAfter() {}\n")
	next, err := m.EnqueueRefresh(t.Context(), path)
	require.NoError(t, err)
	m.Close()
	// No cycle was allowed to start between drain and the end of the lease.
	require.EqualValues(t, 1, p.calls.Load())
	c.cycle(t.Context())
	latest := awaitCheckoutRefresh(t, next)
	require.NoError(t, latest.Err)
	require.True(t, latest.Reindexed)
	previous := awaitCheckoutRefresh(t, old)
	// The later mutation changed byte.go, while this ticket's helper.go bytes
	// survived into the same published sample. Both exact writes are proven.
	require.NoError(t, previous.Err)
	require.True(t, previous.Reindexed)
	require.Equal(t, latest.AppliedGeneration, previous.AppliedGeneration)
	require.NotErrorIs(t, previous.Err, context.Canceled)
	require.Equal(t, old.Ticket.Generation, previous.RequestedGeneration)
	failed, found := f.generation(failedID)
	require.True(t, found)
	require.Equal(t, store_sqlite.ViewGenerationFailed, failed.State)
	sample, err := c.sampler.Sample(t.Context())
	require.NoError(t, err)
	row, _ := f.generation(f.route().DirtyGenerationID)
	require.Equal(t, sample.Fingerprint, row.LowerViewFingerprint)
	disk, err = os.ReadFile(filepath.Join(f.worktree, "helper.go"))
	require.NoError(t, err)
	require.Contains(t, string(disk), "FirstHelper")
	c.byteMu.Lock()
	demand := c.byteDemand
	c.byteMu.Unlock()
	require.Zero(t, demand)
}

func TestCheckoutPhysicalMutationAdmitsActivePendingAbsentAndEpochZeroRoutes(t *testing.T) {
	for _, kind := range []string{"active_dirty", "pending_route", "absent_route", "route_epoch_zero"} {
		t.Run(kind, func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			before := f.route()
			wantReceipt := false
			switch kind {
			case "active_dirty":
				wantReceipt = true
			case "pending_route":
				require.NoError(t, c.clearDirtySlot(t.Context(), &before))
				require.Equal(t, store_sqlite.RoutePending, f.route().State)
			case "absent_route":
				require.NoError(t, f.catalog.DeleteCheckoutRoute(t.Context(), f.checkoutID))
				_, found, err := f.catalog.GetCheckoutRoute(t.Context(), f.checkoutID)
				require.NoError(t, err)
				require.False(t, found)
			case "route_epoch_zero":
				zeroEpoch := before
				zeroEpoch.RouteEpoch = 0
				require.NoError(t, f.catalog.UpsertCheckoutRoute(t.Context(), zeroEpoch))
				require.Zero(t, f.route().RouteEpoch)
				wantReceipt = true
			}

			m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, byteFixtureIncarnation(t, f))
			require.NoError(t, err)
			require.NotNil(t, m)
			defer m.Close()
			if wantReceipt {
				require.NotNil(t, m.Receipt())
			} else {
				require.Nil(t, m.Receipt())
			}

			path := filepath.Join(f.worktree, "physical.go")
			require.NoError(t, m.Prepare(t.Context()))
			if wantReceipt {
				afterPrepare := f.route()
				require.Equal(t, store_sqlite.RoutePending, afterPrepare.State)
				require.Zero(t, afterPrepare.DirtyGenerationID)
				if kind == "route_epoch_zero" {
					require.EqualValues(t, 1, afterPrepare.RouteEpoch)
				}
			}
			body := "package fixture\nfunc PhysicalRoute_" + kind + "() {}\n"
			builderWriteFile(t, f.worktree, "physical.go", body)
			ticket, err := m.EnqueueRefresh(t.Context(), path)
			require.NoError(t, err)
			m.Close()

			c.cycle(t.Context())
			result := awaitCheckoutRefresh(t, ticket)
			require.NoError(t, result.Err)
			require.True(t, result.Reindexed)
			disk, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, body, string(disk))
		})
	}
}

func TestCheckoutPhysicalMutationAdmitsAcrossHeadBaseAndUnrelatedMotion(t *testing.T) {
	for _, kind := range []string{"head_moved", "unrelated_file", "primary_base_advanced", "unavailable_head_evidence"} {
		t.Run(kind, func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			switch kind {
			case "head_moved":
				builderWriteFile(t, f.worktree, "other_commit.go", "package fixture\nfunc CommittedElsewhere() {}\n")
				builderGit(t, f.worktree, "add", "other_commit.go")
				builderGit(t, f.worktree, "commit", "-m", "external commit before physical mutation")
			case "unrelated_file":
				builderWriteFile(t, f.worktree, "external.go", "package fixture\nfunc ExternalSave() {}\n")
			case "primary_base_advanced":
				builderWriteFile(t, f.primary, "primary_advance.go", "package fixture\nfunc PrimaryAdvanced() {}\n")
				builderGit(t, f.primary, "add", "primary_advance.go")
				builderGit(t, f.primary, "commit", "-m", "advance primary base")
				primaryTree := builderGit(t, f.primary, "rev-parse", "HEAD^{tree}")
				baseGen, _, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{
					OwnerKind:      checkoutLayerOwnerKind,
					GraphID:        f.graphID,
					LayerID:        "physical-advanced-base",
					CheckoutID:     f.primaryID,
					GenerationKind: "dedicated",
					TreeOID:        primaryTree,
					CreatedAt:      time.Now().Unix(),
				})
				require.NoError(t, err)
				require.NoError(t, f.store.PublishPayloadGeneration(t.Context(), baseGen, time.Now().Unix()))
				dedicated, found, err := f.catalog.GetDedicatedGraph(t.Context(), f.graphID)
				require.NoError(t, err)
				require.True(t, found)
				dedicated.ActiveGenerationID = baseGen
				require.NoError(t, f.catalog.UpsertDedicatedGraph(t.Context(), dedicated))
			case "unavailable_head_evidence":
				forceSampledMutationAdmission(t, f, c)
				builderWriteFile(t, f.worktree, "external.go", "package fixture\nfunc ExternalWithoutHeadEvidence() {}\n")
			}

			m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, byteFixtureIncarnation(t, f))
			require.NoError(t, err)
			require.NotNil(t, m)
			defer m.Close()

			path := filepath.Join(f.worktree, "byte.go")
			require.NoError(t, m.Prepare(t.Context()))
			body := "package fixture\nfunc PhysicalAcross_" + kind + "() {}\n"
			builderWriteFile(t, f.worktree, "byte.go", body)
			ticket, err := m.EnqueueRefresh(t.Context(), path)
			require.NoError(t, err)
			m.Close()

			if kind == "head_moved" {
				// Even a second external commit between EnqueueRefresh and cycle
				// completion must not supersede a headUnbound physical ticket whose
				// committed file bytes remain intact.
				builderWriteFile(t, f.worktree, "post_commit.go", "package fixture\nfunc PostCommit() {}\n")
				builderGit(t, f.worktree, "add", "post_commit.go")
				builderGit(t, f.worktree, "commit", "-m", "external commit after enqueue")
			}

			c.cycle(t.Context())
			result := awaitCheckoutRefresh(t, ticket)
			require.NoError(t, result.Err)
			require.True(t, result.Reindexed)
			disk, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, body, string(disk))
		})
	}
}

func TestCheckoutPhysicalMutationOverlappingNoPrepareClosesResumeWork(t *testing.T) {
	f := newCoordinatorFixture(t)
	gate := NewViewBuildGate()
	gate.Open()
	c := f.coordinator(t, CheckoutCoordinatorConfig{Gate: gate, Debounce: 10 * time.Millisecond})
	out := c.reconcile(context.Background())
	require.NoError(t, out.Err)
	require.Positive(t, out.DirtyGenerationID)
	l := &CheckoutLifecycle{
		catalog:      f.catalog,
		store:        f.store,
		coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c},
	}
	incarnation := byteFixtureIncarnation(t, f)

	// Hold cycleMu as an in-flight cycle would, forcing two overlapping physical
	// admissions onto the busy byteDemand path while a background file change waits.
	c.cycleMu.Lock()
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			c.cycleMu.Unlock()
		}
	}
	defer unlock()

	beforeRoute := f.route()
	builderWriteFile(t, f.worktree, "deferred_work.go", "package fixture\nfunc DeferredWork() {}\n")
	// Trigger a background cycle while byteDemand will be held; it defers on byteDemand > 0.
	c.Signal("external change before overlapping failed leases")

	type outcome struct {
		m   *CheckoutMutation
		err error
	}
	firstCh := make(chan outcome, 1)
	secondCh := make(chan outcome, 1)
	go func() {
		m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, incarnation)
		firstCh <- outcome{m, err}
	}()
	require.Eventually(t, func() bool {
		c.byteMu.Lock()
		defer c.byteMu.Unlock()
		return c.byteDemand == 1
	}, 5*time.Second, time.Millisecond)

	go func() {
		m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, incarnation)
		secondCh <- outcome{m, err}
	}()
	require.Eventually(t, func() bool {
		c.byteMu.Lock()
		defer c.byteMu.Unlock()
		return c.byteDemand == 2
	}, 5*time.Second, time.Millisecond)

	unlock()
	var first, second *CheckoutMutation
	select {
	case res := <-firstCh:
		require.NoError(t, res.err)
		first = res.m
	case res := <-secondCh:
		require.NoError(t, res.err)
		first = res.m
	case <-time.After(10 * time.Second):
		t.Fatal("first overlapping physical lease did not acquire cycleMu")
	}
	// Close first lease without Prepare: byteDemand drops 2 -> 1 while second takes cycleMu.
	first.Close()

	select {
	case res := <-firstCh:
		require.NoError(t, res.err)
		second = res.m
	case res := <-secondCh:
		require.NoError(t, res.err)
		second = res.m
	case <-time.After(10 * time.Second):
		t.Fatal("second overlapping physical lease did not acquire cycleMu")
	}
	// Closing the final lease without Prepare drops byteDemand 1 -> 0 and must
	// wake the live coordinator loop so deferred work publishes automatically.
	second.Close()
	c.byteMu.Lock()
	demand := c.byteDemand
	c.byteMu.Unlock()
	require.Zero(t, demand)

	sample, err := c.sampler.Sample(t.Context())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		route := f.route()
		if route.DirtyGenerationID == 0 || route.DirtyGenerationID == beforeRoute.DirtyGenerationID {
			return false
		}
		row, found := f.generation(route.DirtyGenerationID)
		return found && row.LowerViewFingerprint == sample.Fingerprint
	}, 15*time.Second, 20*time.Millisecond, "closing the last overlapping no-Prepare lease did not resume coordinator work")
}

func TestCheckoutPhysicalMutationRefusesInvalidIdentityAndReplacedRoot(t *testing.T) {
	replaceRoot := func(t *testing.T, root string) func() {
		t.Helper()
		backup := root + "-original"
		require.NoError(t, os.Rename(root, backup))
		require.NoError(t, os.CopyFS(root, os.DirFS(backup)))
		var once sync.Once
		restore := func() {
			once.Do(func() {
				_ = os.RemoveAll(root)
				_ = os.Rename(backup, root)
			})
		}
		t.Cleanup(restore)
		return restore
	}

	t.Run("retired_route", func(t *testing.T) {
		f, _, l := newCheckoutMutationFixture(t)
		route := f.route()
		route.State = store_sqlite.RouteRetired
		require.NoError(t, f.catalog.UpsertCheckoutRoute(t.Context(), route))
		m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, byteFixtureIncarnation(t, f))
		require.Nil(t, m)
		require.ErrorIs(t, err, ErrCheckoutMutationRouteRetired)
	})

	t.Run("unavailable_and_retired_route", func(t *testing.T) {
		f, _, l := newCheckoutMutationFixture(t)
		ch, found, err := f.catalog.GetCheckout(t.Context(), f.checkoutID)
		require.NoError(t, err)
		require.True(t, found)
		ch.State = store_sqlite.CheckoutStateUnavailable
		ch.UnavailableSince = time.Now().Unix()
		require.NoError(t, f.catalog.UpsertCheckout(t.Context(), ch))
		route := f.route()
		route.State = store_sqlite.RouteRetired
		require.NoError(t, f.catalog.UpsertCheckoutRoute(t.Context(), route))
		m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, ch.Incarnation)
		require.Nil(t, m)
		require.ErrorIs(t, err, ErrCheckoutMutationStale)
		require.NotErrorIs(t, err, ErrCheckoutMutationRouteRetired)
	})

	t.Run("incarnation_mismatch", func(t *testing.T) {
		f, _, l := newCheckoutMutationFixture(t)
		m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, "wrong-incarnation")
		require.Nil(t, m)
		require.ErrorIs(t, err, ErrCheckoutMutationStale)
	})

	t.Run("unavailable_and_mode_transitioning", func(t *testing.T) {
		for _, mutate := range []struct {
			name string
			fn   func(*store_sqlite.Checkout)
		}{
			{"unavailable", func(ch *store_sqlite.Checkout) { ch.UnavailableSince = time.Now().Unix() }},
			{"mode_transitioning", func(ch *store_sqlite.Checkout) { ch.ActiveIntentTransitionID = "intent-1" }},
			{"desired_dedicated", func(ch *store_sqlite.Checkout) { ch.DesiredMode = store_sqlite.CheckoutModeDedicated }},
		} {
			t.Run(mutate.name, func(t *testing.T) {
				f, _, l := newCheckoutMutationFixture(t)
				ch, found, err := f.catalog.GetCheckout(t.Context(), f.checkoutID)
				require.NoError(t, err)
				require.True(t, found)
				mutate.fn(&ch)
				require.NoError(t, f.catalog.UpsertCheckout(t.Context(), ch))
				m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, ch.Incarnation)
				require.Nil(t, m)
				require.ErrorIs(t, err, ErrCheckoutMutationStale)
			})
		}
	})

	t.Run("replaced_root_before_admission", func(t *testing.T) {
		f, _, l := newCheckoutMutationFixture(t)
		ev := gitstate.SamplePathEvidence(f.worktree)
		require.True(t, ev.RootExists)
		require.NotEmpty(t, ev.RootIdentity)
		require.NoError(t, f.catalog.UpsertCheckoutPathEvidence(t.Context(), store_sqlite.CheckoutPathEvidence{
			CheckoutID:       f.checkoutID,
			RootPathIdentity: ev.RootIdentity,
			RootVolumeKind:   ev.VolumeKind,
			RootVolumeToken:  ev.VolumeToken,
			SampledAt:        time.Now().Unix(),
		}))
		before, err := os.ReadFile(filepath.Join(f.worktree, "helper.go"))
		require.NoError(t, err)
		replaceRoot(t, f.worktree)
		m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, byteFixtureIncarnation(t, f))
		require.Nil(t, m)
		require.ErrorIs(t, err, ErrCheckoutMutationStale)
		require.Contains(t, err.Error(), "replaced")
		after, err := os.ReadFile(filepath.Join(f.worktree, "helper.go"))
		require.NoError(t, err)
		require.Equal(t, before, after)
	})

	t.Run("replaced_root_during_admission_wait", func(t *testing.T) {
		f, c, l := newCheckoutMutationFixture(t)
		incarnation := byteFixtureIncarnation(t, f)
		before, err := os.ReadFile(filepath.Join(f.worktree, "helper.go"))
		require.NoError(t, err)
		c.cycleMu.Lock()
		type outcome struct {
			m   *CheckoutMutation
			err error
		}
		got := make(chan outcome, 1)
		go func() {
			m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, incarnation)
			got <- outcome{m, err}
		}()
		require.Eventually(t, func() bool {
			c.byteMu.Lock()
			defer c.byteMu.Unlock()
			return c.byteDemand == 1
		}, 5*time.Second, time.Millisecond)
		replaceRoot(t, f.worktree)
		c.cycleMu.Unlock()
		res := semanticMotionReceive(t, got)
		if res.m != nil {
			res.m.Close()
		}
		require.Nil(t, res.m)
		require.ErrorIs(t, res.err, ErrCheckoutMutationStale)
		require.Contains(t, res.err.Error(), "replaced")
		after, err := os.ReadFile(filepath.Join(f.worktree, "helper.go"))
		require.NoError(t, err)
		require.Equal(t, before, after)
	})

	t.Run("replaced_root_after_lease_before_prepare", func(t *testing.T) {
		f, _, l := newCheckoutMutationFixture(t)
		before, err := os.ReadFile(filepath.Join(f.worktree, "helper.go"))
		require.NoError(t, err)
		m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, byteFixtureIncarnation(t, f))
		require.NoError(t, err)
		defer m.Close()
		replaceRoot(t, f.worktree)
		err = m.Prepare(t.Context())
		require.ErrorIs(t, err, ErrCheckoutMutationStale)
		require.Contains(t, err.Error(), "replaced")
		after, err := os.ReadFile(filepath.Join(f.worktree, "helper.go"))
		require.NoError(t, err)
		require.Equal(t, before, after)
	})
}

func TestByteMutationAttemptCommitWinsAndErrorsStayIndependent(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(map[bool]string{false: "precommit", true: "commit_entire_attempt"}[committed], func(t *testing.T) {
			c := &CheckoutCoordinator{}
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx, finish, ok := c.beginByteMutationAttempt(parent)
			require.True(t, ok)
			a := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt)
			if committed {
				reachBuildCommitPoint(ctx)
				reachBuildCommitPoint(ctx)
			}
			idle, done := c.acquirePhysicalDemand()
			require.False(t, idle)
			defer func() {
				if c.decrementByteDemand() == 0 {
					c.wakeAfterPhysicalDemand(false)
				}
			}()
			if committed {
				require.NoError(t, ctx.Err())
			} else {
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				out := a.outcome(CheckoutCycle{Err: ctx.Err()})
				require.True(t, out.Rescheduled)
				require.NoError(t, out.Err)
			}
			sentinel := errors.New("independent storage failure")
			require.ErrorIs(t, a.outcome(CheckoutCycle{Err: sentinel}).Err, sentinel)
			cancel()
			require.ErrorIs(t, a.outcome(CheckoutCycle{Err: context.Canceled}).Err, context.Canceled)
			_, _, admitted := c.beginByteMutationAttempt(t.Context())
			require.False(t, admitted, "demand excludes restart")
			finish()
			semanticMotionReceive(t, done)
		})
	}
}

func TestByteMutationHoldResumesAfterTheEnrichmentAndEndsWithTheBuild(t *testing.T) {
	c := &CheckoutCoordinator{}
	ctx, finish, ok := c.beginByteMutationAttempt(t.Context())
	require.True(t, ok)
	defer finish()
	require.NoError(t, holdByteMutation(ctx, true))
	waiting, resume := openToByteMutation(ctx)
	require.False(t, waiting, "nothing waits: the enrichment runs")
	resume()
	idle, _ := c.acquirePhysicalDemand()
	require.False(t, idle)
	require.NoError(t, ctx.Err(), "the last steps of the build are held again")
	require.ErrorIs(t, holdByteMutation(ctx, false), context.Canceled)
	require.ErrorIs(t, context.Cause(ctx), errByteMutationHandoff)
}

// A save that meets the build of a commit layer stops it, but never two in a
// row: the next one is published, also when it is for a newer commit.
func TestByteMutationStopsNoTwoCommitBuildsInARow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		commits []bool
	}{
		{"one commit", []bool{true, false, true, false}},
		{"a commit after every save", []bool{true, true, true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			met := 0
			c.builder.commitStageReached = func(_ context.Context, stage commitBuildStage) {
				if stage == commitStagePassDone {
					met++
					_, _ = c.acquirePhysicalDemand()
					c.decrementByteDemand()
				}
			}
			for i, commit := range tc.commits {
				if commit {
					name := fmt.Sprintf("commit%d.go", i)
					builderWriteFile(t, f.worktree, name, fmt.Sprintf("package fixture\n\nfunc Commit%d() {}\n", i))
					builderGit(t, f.worktree, "add", name)
					builderGit(t, f.worktree, "commit", "-m", name)
				}
				_, err := l.RequestBoundCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
				require.NoError(t, err)
				before := f.route().CommitGenerationID
				met = 0
				c.cycle(t.Context())
				require.Positive(t, met, "a save meets build %d", i+1)
				require.Equal(t, i%2 == 1, f.route().CommitGenerationID != before, "build %d is published", i+1)
			}
		})
	}
}

// A commit build that mutations may not stop can take minutes. After a while
// they are refused until it ends, with native edits allowed. What is edited
// natively meanwhile is in the working tree built after it.
func TestByteMutationIsRefusedDuringALongCommitBuild(t *testing.T) {
	wait := commitBuildWait
	commitBuildWait = 50 * time.Millisecond
	t.Cleanup(func() { commitBuildWait = wait })
	for _, tc := range []struct {
		name               string
		withdrawn, publish bool
	}{
		{"withdrawn view, published build", true, true},
		{"served view, failed build", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			builderWriteFile(t, f.worktree, "commit.go", "package fixture\n\nfunc Commit() {}\n")
			builderGit(t, f.worktree, "add", "commit.go")
			builderGit(t, f.worktree, "commit", "-m", "commit")
			_, err := l.RequestBoundCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
			require.NoError(t, err)

			entered, gate, builds := make(chan struct{}), make(chan struct{}), 0
			release := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(release)
			c.builder.commitStageReached = func(_ context.Context, stage commitBuildStage) {
				if stage != commitStagePassDone {
					return
				}
				switch builds++; builds {
				case 1: // a save stops the first build
					_, _ = c.acquirePhysicalDemand()
					c.decrementByteDemand()
				case 2:
					close(entered)
					<-gate
				}
			}
			c.cycle(t.Context())
			before := f.route()
			if tc.withdrawn {
				require.NoError(t, c.clearDirtySlot(t.Context(), &before))
			}
			cycleCtx, fail := context.WithCancel(t.Context())
			defer fail()
			done := make(chan struct{})
			go func() { defer close(done); c.cycle(cycleCtx) }()
			semanticMotionReceive(t, entered)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			incarnation := byteFixtureIncarnation(t, f)
			for range 2 {
				_, err := l.BeginCheckoutPhysicalMutation(ctx, f.checkoutID, f.worktree, incarnation)
				require.ErrorIs(t, err, ErrCheckoutMutationStale, "the save is refused before its request ends")
				require.True(t, l.RecordCheckoutMutationRefusal(ctx, err), "native edits are allowed")
			}
			state, _ := l.CheckoutMutationState(ctx, f.checkoutID, f.worktree)
			require.Equal(t, "read_only", state)
			builderWriteFile(t, f.worktree, "native.go", "package fixture\n\nfunc Native() {}\n")

			if !tc.publish {
				fail()
			}
			release()
			semanticMotionReceive(t, done)
			route := f.route()
			require.Equal(t, tc.publish, route.CommitGenerationID != before.CommitGenerationID, "the build is published")
			if tc.publish {
				view := coordinatorComposedReader(t, f, route.CommitGenerationID, route.DirtyGenerationID)
				require.NotNil(t, view.GetNode(builderRepoPrefix+"/native.go::Native"), "the native edit is indexed")
			}
			m, err := l.BeginCheckoutPhysicalMutation(ctx, f.checkoutID, f.worktree, incarnation)
			require.NoError(t, err, "the next save goes through")
			m.Close()
			state, _ = l.CheckoutMutationState(ctx, f.checkoutID, f.worktree)
			require.NotEqual(t, "read_only", state)
		})
	}
}

func TestByteMutationPreemptsOwnGateQueueWithoutTakingOtherCheckoutLane(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	old := queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc QueuedHelper(){}\n")
	release, err := c.gate.Acquire(t.Context(), ViewBuildInteractive)
	require.NoError(t, err)
	defer release()
	done := make(chan struct{})
	go func() { defer close(done); c.cycle(t.Context()) }()
	require.Eventually(t, func() bool { return c.gate.Stats().InteractiveQueued > 0 }, 10*time.Second, time.Millisecond)
	m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, byteFixtureIncarnation(t, f))
	require.NoError(t, err)
	defer m.Close()
	semanticMotionReceive(t, done)
	require.True(t, c.gate.Stats().Active, "the unrelated checkout still owns the lane")
	assertCheckoutRefreshPending(t, old)
	m.Close()
	release()
	c.cycle(t.Context())
	require.NoError(t, awaitCheckoutRefresh(t, old).Err, "no-Prepare close must resume old exact work")
}

func TestByteMutationNoPrepareCloseResumesDrainedOldWork(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	f, c, l := newCheckoutMutationFixture(t)
	p := newMotionContextProvider(t, c)
	c.followup.manual.Store(true)
	old := queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc PreservedHelper(){}\n")
	done := semanticMotionCycle(t, c, t.Context(), p)
	semanticMotionReceive(t, p.started)
	incarnation := byteFixtureIncarnation(t, f)
	admitted := make(chan *CheckoutMutation, 1)
	fail := make(chan error, 1)
	go func() {
		m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, incarnation)
		if err != nil {
			fail <- err
			return
		}
		admitted <- m
	}()
	semanticMotionReceive(t, p.canceled)
	p.unblock()
	semanticMotionReceive(t, done)
	var m *CheckoutMutation
	select {
	case m = <-admitted:
	case err := <-fail:
		t.Fatal(err)
	case <-time.After(10 * time.Second):
		t.Fatal("no physical admission")
	}
	assertCheckoutRefreshPending(t, old)
	// A wrong target SHA/occurrence/parse rejection has not called Prepare.
	m.Close()
	c.cycle(t.Context())
	result := awaitCheckoutRefresh(t, old)
	require.NoError(t, result.Err)
	require.True(t, result.Reindexed)
	require.Equal(t, old.Ticket.Generation, result.RequestedGeneration)
	require.EqualValues(t, 1, p.calls.Load(), "the build after a stopped enrichment publishes without one")
}

// passGate holds a build inside its pass: the first Go file parsed once it is
// armed waits for release.
type passGate struct {
	parser.Extractor
	armed            atomic.Bool
	entered, release chan struct{}
}

func (g *passGate) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	if g.armed.CompareAndSwap(true, false) {
		close(g.entered)
		<-g.release
	}
	return g.Extractor.Extract(path, src)
}

// A save that arrives inside a pass waits for it, and the build it waited for
// is published. The save waits neither for the enrichment, which the follow-up
// owes, nor for a torn build to start over.
func TestByteMutationInsideAPassWaitsForItsPublication(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	for _, torn := range []bool{false, true} {
		t.Run(map[bool]string{false: "published", true: "torn"}[torn], func(t *testing.T) {
			if torn {
				t.Setenv(prepublishFullResampleEnv, "1")
			}
			gate := &passGate{entered: make(chan struct{}), release: make(chan struct{})}
			f, c, l := newCheckoutMutationFixtureWith(t, func(b *SparseGenerationBuilder) {
				b.Registry = builderRegistry()
				extractor, ok := b.Registry.GetByLanguage("go")
				require.True(t, ok)
				gate.Extractor = extractor
				b.Registry.Register(gate)
			})
			p := newMotionContextProvider(t, c)
			c.followup.manual.Store(true)
			old := queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc FirstHelper() {}\n")
			incarnation := byteFixtureIncarnation(t, f)
			gate.armed.Store(true)
			done := semanticMotionCycle(t, c, t.Context(), p)
			release := sync.OnceFunc(func() { close(gate.release) })
			t.Cleanup(release)
			semanticMotionReceive(t, gate.entered)

			type admission struct {
				m   *CheckoutMutation
				err error
			}
			got := make(chan admission, 1)
			go func() {
				m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, incarnation)
				got <- admission{m, err}
			}()
			require.Eventually(t, func() bool {
				c.byteMu.Lock()
				defer c.byteMu.Unlock()
				return c.byteDemand == 1
			}, 10*time.Second, time.Millisecond)
			if torn {
				builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc MovedHelper() {}\n")
			}
			release()
			semanticMotionReceive(t, done)
			result := semanticMotionReceive(t, got)
			require.NoError(t, result.err)
			defer result.m.Close()
			require.Zero(t, p.calls.Load(), "the save must not wait for the enrichment too")
			if torn {
				require.Zero(t, f.route().DirtyGenerationID, "a torn build must not start over while a save waits")
				return
			}
			require.NoError(t, awaitCheckoutRefresh(t, old).Err, "the build the save waited for must be published")
			owed, err := c.SemanticPending(t.Context())
			require.NoError(t, err)
			require.NotEmpty(t, owed.Paths, "the skipped enrichment is owed to the follow-up")
		})
	}
}

// A build that ends stopped leaves the next one what it had taken: its parent,
// or the order to build direct.
func TestStoppedBuildReturnsItsDirtyParent(t *testing.T) {
	for _, direct := range []bool{false, true} {
		t.Run(map[bool]string{false: "parent", true: "ordered direct"}[direct], func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			first := queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc FirstHelper() {}\n")
			c.cycle(t.Context())
			require.NoError(t, awaitCheckoutRefresh(t, first).Err)
			want := f.route().DirtyGenerationID
			require.Positive(t, want)

			second := queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc SecondHelper() {}\n")
			if direct {
				want = f.route().CommitGenerationID
				c.compaction.forceDirect.Store(true)
			}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			c.dirtyBarrier = stop
			c.reconcile(ctx)
			require.Zero(t, f.route().DirtyGenerationID, "the stopped build published nothing")

			c.dirtyBarrier = nil
			c.cycle(t.Context())
			require.NoError(t, awaitCheckoutRefresh(t, second).Err)
			row, found := f.generation(f.route().DirtyGenerationID)
			require.True(t, found)
			require.Equal(t, want, row.BaseGenerationID)
		})
	}
}

// Immutable commit enrichment runs in its own checkout. Hold only the later
// working-copy semantic phase, after the production builder published commit.
type byteDirtyPhaseProvider struct {
	*motionContextProvider
	root string
}

func (p *byteDirtyPhaseProvider) EnrichRepoContext(ctx context.Context, g graph.Store, lang, root string, policy semantic.EnrichDeadlinePolicy) (*semantic.EnrichResult, error) {
	if !sameMutationRoot(root, p.root) {
		return p.Enrich(g, root)
	}
	return p.motionContextProvider.EnrichRepoContext(ctx, g, lang, root, policy)
}

func TestByteMutationFirstCommitPublicationProtectsLaterDirtyWork(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	f, c, l := newCheckoutMutationFixture(t)
	prior := f.route()
	p := &motionContextProvider{checkoutEnrichSpy: &checkoutEnrichSpy{}, started: make(chan context.Context, 1), canceled: make(chan struct{}), release: make(chan struct{})}
	mgr := semantic.NewManager(semantic.Config{Enabled: true, CheckoutLSPMaxWorkspaces: 4, Providers: []semantic.ProviderConfig{{Name: "checkout-spy", Languages: []string{"go"}, Priority: 1, Enabled: true}}}, zap.NewNop())
	mgr.RegisterProvider(&byteDirtyPhaseProvider{motionContextProvider: p, root: f.worktree})
	c.builder.Semantic = mgr
	t.Cleanup(func() { p.unblock(); _ = mgr.Close() })
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc CommittedHelper(){}\n")
	builderGit(t, f.worktree, "add", "helper.go")
	builderGit(t, f.worktree, "commit", "-m", "new checkout commit")
	builderWriteFile(t, f.worktree, "dirty.go", "package fixture\nfunc DirtyAfterCommit(){}\n")
	ticket, err := l.RequestBoundCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
	require.NoError(t, err)
	done := semanticMotionCycle(t, c, t.Context(), p)
	providerCtx := semanticMotionReceive(t, p.started)
	routed := f.route()
	require.NotEqual(t, prior.CommitGenerationID, routed.CommitGenerationID, "first commit payload must really be published before the barrier")
	row, found := f.generation(routed.CommitGenerationID)
	require.True(t, found)
	require.True(t, servableGeneration(row.State))
	idle, attemptDone := c.acquirePhysicalDemand()
	require.False(t, idle)
	defer func() {
		if c.decrementByteDemand() == 0 {
			c.wakeAfterPhysicalDemand(false)
		}
	}()
	require.NoError(t, providerCtx.Err(), "first publication commits the ENTIRE attempt")
	select {
	case <-p.canceled:
		t.Fatal("later dirty work rearmed byte preemption")
	default:
	}
	select {
	case <-attemptDone:
		t.Fatal("commit-winning cycle must finish normally before admission")
	default:
	}
	p.unblock()
	semanticMotionReceive(t, done)
	semanticMotionReceive(t, attemptDone)
	result := awaitCheckoutRefresh(t, ticket)
	require.NoError(t, result.Err)
	require.True(t, result.Reindexed)
}

func TestCheckoutPhysicalMutationLiveLoopBurstCountersAndRecovery(t *testing.T) {
	f := newCoordinatorFixture(t)
	gate := NewViewBuildGate()
	gate.Open()

	cycles := make(chan CheckoutCycle, 32)
	c := f.coordinator(t, CheckoutCoordinatorConfig{
		Gate:     gate,
		Debounce: 10 * time.Millisecond,
		cycleDone: func(out CheckoutCycle) {
			select {
			case cycles <- out:
			default:
			}
		},
	})
	// Establish an initial active dirty route before starting the burst.
	out := c.reconcile(context.Background())
	require.NoError(t, out.Err)
	require.Positive(t, out.DirtyGenerationID)

	l := &CheckoutLifecycle{
		catalog:      f.catalog,
		store:        f.store,
		coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c},
	}
	incarnation := byteFixtureIncarnation(t, f)

	const interruptedKey = "views_checkout_byte_handoff_total{event=interrupted}"
	const deferredKey = "views_checkout_byte_handoff_total{event=demand_deferred}"
	beforeMetrics := viewmetrics.Read()

	// Step 1: Hold the shared build gate and queue a real refresh ticket so the
	// live coordinator loop starts an interactive attempt and queues on the gate.
	releaseGate, err := gate.AcquireForFamily(t.Context(), ViewBuildInteractive, c.familyID)
	require.NoError(t, err)
	gateReleased := false
	unlockGate := func() {
		if !gateReleased {
			gateReleased = true
			releaseGate()
		}
	}
	defer unlockGate()

	builderWriteFile(t, f.worktree, "burst_seed.go", "package fixture\nfunc BurstSeed() {}\n")
	seedTicket, err := l.RequestBoundCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		c.byteMu.Lock()
		hasAttempt := c.byteAttempt != nil
		c.byteMu.Unlock()
		return hasAttempt && gate.Stats().InteractiveQueued >= 1
	}, 10*time.Second, time.Millisecond, "live coordinator never queued its interactive attempt on the gate")

	// Step 2: Physical admission interrupts the queued interactive attempt.
	lease1, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, incarnation)
	require.NoError(t, err)
	defer lease1.Close()

	waitForCycle := func(match func(CheckoutCycle) bool, desc string) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case got := <-cycles:
				if match(got) {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", desc)
			}
		}
	}
	waitForCycle(func(got CheckoutCycle) bool {
		return got.Rescheduled && got.YieldedTo == "byte_mutation"
	}, "interrupted byte_mutation cycle")
	afterInterrupt := viewmetrics.Read()
	require.GreaterOrEqual(t, afterInterrupt.Counters[interruptedKey]-beforeMetrics.Counters[interruptedKey], int64(1),
		"interrupted cycle must increment views_checkout_byte_handoff_total{event=interrupted}")

	// Step 3: Establish an overlapping physical reservation while lease1 holds
	// cycleMu, and trigger a demand wake to force an observed demand_deferred.
	type leaseResult struct {
		m   *CheckoutMutation
		err error
	}
	lease2Ch := make(chan leaseResult, 1)
	go func() {
		m, leaseErr := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, incarnation)
		lease2Ch <- leaseResult{m, leaseErr}
	}()
	require.Eventually(t, func() bool {
		c.byteMu.Lock()
		defer c.byteMu.Unlock()
		return c.byteDemand == 2
	}, 5*time.Second, time.Millisecond)

	c.SignalDemand("live burst demand deferral check")
	waitForCycle(func(got CheckoutCycle) bool {
		return got.Deferred && got.YieldedTo == "byte_demand"
	}, "demand_deferred cycle")
	afterDefer := viewmetrics.Read()
	require.GreaterOrEqual(t, afterDefer.Counters[deferredKey]-beforeMetrics.Counters[deferredKey], int64(1),
		"byteDemand deferral must increment views_checkout_byte_handoff_total{event=demand_deferred}")

	// Step 4: Commit distinct-path edits across overlapping leases while demand
	// stays nonzero. Neither ticket should complete prematurely or fail.
	path1 := filepath.Join(f.worktree, "burst_one.go")
	require.NoError(t, lease1.Prepare(t.Context()))
	builderWriteFile(t, f.worktree, "burst_one.go", "package fixture\nfunc BurstOne() {}\n")
	ticket1, err := lease1.EnqueueRefresh(t.Context(), path1)
	require.NoError(t, err)
	lease1.Close() // byteDemand drops 2 -> 1; lease2 takes cycleMu

	var lease2 *CheckoutMutation
	select {
	case res := <-lease2Ch:
		require.NoError(t, res.err)
		lease2 = res.m
	case <-time.After(10 * time.Second):
		t.Fatal("overlapping physical lease2 did not acquire cycleMu")
	}
	defer lease2.Close()

	path2 := filepath.Join(f.worktree, "burst_two.go")
	require.NoError(t, lease2.Prepare(t.Context()))
	builderWriteFile(t, f.worktree, "burst_two.go", "package fixture\nfunc BurstTwo() {}\n")
	ticket2, err := lease2.EnqueueRefresh(t.Context(), path2)
	require.NoError(t, err)

	// Step 5: Tickets stay pending while gate and final reservation remain held.
	for name, tk := range map[string]*CheckoutRefreshTicket{"seed": seedTicket, "one": ticket1, "two": ticket2} {
		select {
		case res := <-tk.Ticket.Done:
			t.Fatalf("ticket %s settled prematurely during burst: %+v", name, res)
		default:
		}
	}

	// Step 6: Release the build gate and final reservation without manually
	// invoking c.cycle(). The live loop must publish automatically and settle
	// every ticket with the exact final fingerprint and zero residual demand.
	unlockGate()
	lease2.Close()

	c.byteMu.Lock()
	residualDemand := c.byteDemand
	c.byteMu.Unlock()
	require.Zero(t, residualDemand)

	finalSample, err := c.sampler.Sample(t.Context())
	require.NoError(t, err)
	for name, tk := range map[string]*CheckoutRefreshTicket{"seed": seedTicket, "one": ticket1, "two": ticket2} {
		res := awaitCheckoutRefresh(t, tk)
		require.NoError(t, res.Err, "ticket %s failed after burst drained", name)
		require.True(t, res.Reindexed, "ticket %s must report reindexed", name)
		require.Positive(t, res.AppliedGeneration, "ticket %s must name published generation", name)
	}
	route := f.route()
	require.Equal(t, store_sqlite.RouteActive, route.State)
	require.Positive(t, route.DirtyGenerationID)
	row, found := f.generation(route.DirtyGenerationID)
	require.True(t, found)
	require.Equal(t, finalSample.Fingerprint, row.LowerViewFingerprint)
}
