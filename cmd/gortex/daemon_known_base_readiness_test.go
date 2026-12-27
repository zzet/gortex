package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

type startupBaseJoinFunc func(context.Context) ([]indexer.InitialBasePublication, error)

func (f startupBaseJoinFunc) JoinScheduled(ctx context.Context) ([]indexer.InitialBasePublication, error) {
	return f(ctx)
}

func TestKnownStartupBaseJoinKeepsCoreReadyAndLinkedGateHeld(t *testing.T) {
	controller := &realController{}
	controller.MarkReady(0)
	gate := indexer.NewViewBuildGate()
	entered, release := make(chan struct{}), make(chan struct{})
	joiner := startupBaseJoinFunc(func(ctx context.Context) ([]indexer.InitialBasePublication, error) {
		close(entered)
		select {
		case <-release:
			return []indexer.InitialBasePublication{{RepoPrefix: "known", GenerationID: 7}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	type result struct {
		report knownBasePreparation
		err    error
	}
	done := make(chan result, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { report, err := joinKnownStartupBases(ctx, joiner, gate); done <- result{report, err} }()
	<-entered
	require.True(t, controller.IsReady(), "primary core readiness precedes the optional committed-base join")
	require.False(t, controller.IsEnriched())
	require.False(t, gate.IsOpen(), "linked builds must not compete with a held known publication")
	close(release)
	got := <-done
	require.NoError(t, got.err)
	require.Equal(t, 1, got.report.published)
	require.Equal(t, "prepared", got.report.outcome(got.err))
	require.False(t, gate.IsOpen(), "successful join retains the original warmup-tail opening point")
	controller.MarkEnriched(0)
	gate.Open()
	require.True(t, gate.IsOpen())
}

func TestKnownStartupBaseJoinOpensGateOnFailureOrCancellation(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  indexer.InitialBasePublication
		err  error
	}{
		{name: "publication failure", out: indexer.InitialBasePublication{Err: errors.New("copy failed")}},
		{name: "canceled attempt", out: indexer.InitialBasePublication{Err: context.Canceled}},
		{name: "unprepared skip", out: indexer.InitialBasePublication{Skipped: "no ready dedicated graph"}},
		{name: "unknown uncommitted reason", out: indexer.InitialBasePublication{Skipped: "owner has no committed tree: unknown"}},
		{name: "missing positive generation", out: indexer.InitialBasePublication{}},
		{name: "shutdown", err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := indexer.NewViewBuildGate()
			report, err := joinKnownStartupBases(t.Context(), startupBaseJoinFunc(func(context.Context) ([]indexer.InitialBasePublication, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return []indexer.InitialBasePublication{tc.out}, nil
			}), gate)
			require.Error(t, err)
			require.Equal(t, "incomplete", report.outcome(err))
			require.Equal(t, tc.err != nil, report.interrupted, "an attempted publication cancellation is not daemon shutdown")
			require.True(t, gate.IsOpen(), "prewarm failure must not permanently block linked recovery")
		})
	}
}

func TestKnownStartupBaseJoinOwnerOnlyDoesNotScheduleAnotherCopy(t *testing.T) {
	calls := 0
	gate := indexer.NewViewBuildGate()
	report, err := joinKnownStartupBases(t.Context(), startupBaseJoinFunc(func(context.Context) ([]indexer.InitialBasePublication, error) {
		calls++
		return []indexer.InitialBasePublication{{RepoPrefix: "owner", Skipped: "no dependent checkout"}}, nil
	}), gate)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Zero(t, report.published)
	require.Equal(t, 1, report.ownerOnly)
	require.Equal(t, "skipped_owner_only", report.outcome(err))
	require.False(t, gate.IsOpen())
}

func TestKnownStartupBaseJoinUncommittedOwnerHasNoPreparedBase(t *testing.T) {
	gate := indexer.NewViewBuildGate()
	report, err := joinKnownStartupBases(t.Context(), startupBaseJoinFunc(func(context.Context) ([]indexer.InitialBasePublication, error) {
		return []indexer.InitialBasePublication{
			{RepoPrefix: "uncommitted", Skipped: "owner has no committed tree"},
			{RepoPrefix: "owner-only", Skipped: "no dependent checkout"},
		}, nil
	}), gate)
	require.NoError(t, err)
	require.Zero(t, report.published, "a normal skip gives no positive-base preparation credit")
	require.Zero(t, report.failed)
	require.Equal(t, 1, report.uncommitted)
	require.Equal(t, 1, report.ownerOnly)
	require.Equal(t, "skipped_uncommitted", report.outcome(err))
	require.False(t, gate.IsOpen(), "the unchanged warmup tail still opens the gate")
}

func TestKnownStartupBaseJoinCancellationReleasesHeldGate(t *testing.T) {
	gate := indexer.NewViewBuildGate()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := joinKnownStartupBases(ctx, startupBaseJoinFunc(func(ctx context.Context) ([]indexer.InitialBasePublication, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		}), gate)
		done <- err
	}()
	<-entered
	require.False(t, gate.IsOpen())
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.True(t, gate.IsOpen())
}

// TestAQuestionWakesAWorktreeOnceTheStartIsOver restarts a daemon that serves a
// linked worktree, without an upgrade. A question during the start leaves the
// worktree's coordinator stopped. The first one after the committed bases of
// that start are published or given up starts it.
func TestAQuestionWakesAWorktreeOnceTheStartIsOver(t *testing.T) {
	base := startupPublicationEnv(t)
	root := startupPublicationRepo(t, base, "tracked")
	startupPublicationConsumer(t, base, root, "tracked-dependent")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()

	// boot runs one daemon's start up to the join of its committed bases.
	boot := func(t *testing.T, prepare, atReady func(*daemonState)) (*daemonState, *indexer.ViewBuildGate, *warmupTimings) {
		t.Helper()
		state, err := buildDaemonState(zap.NewNop())
		require.NoError(t, err)
		t.Cleanup(func() {
			state.basePublisher.Close()
			_ = state.lifecycle.Close()
			require.NoError(t, state.shared.Close())
		})
		gate := indexer.NewViewBuildGate()
		state.lifecycle.SetBuildGate(gate)
		prepare(state)
		require.NoError(t, state.lifecycle.Seed(ctx))
		mw, warmup := warmupDaemonStateContext(ctx, state, zap.NewNop(), func() { atReady(state) }, nil)
		if mw != nil {
			t.Cleanup(func() { _ = mw.Stop() })
		}
		require.NoError(t, warmup.err)
		return state, gate, warmup
	}
	nothing := func(*daemonState) {}

	var worktree string
	if !t.Run("first start", func(t *testing.T) {
		var owner indexer.RegisterResult
		state, gate, _ := boot(t, func(state *daemonState) {
			var err error
			owner, err = state.lifecycle.Register(ctx, config.RepoEntry{Path: root}, indexer.TrackSourceCLI)
			require.NoError(t, err)
			require.NoError(t, owner.CatalogErr)
		}, nothing)
		_, err := joinKnownStartupBases(ctx, state.basePublisher, gate)
		require.NoError(t, err)
		gate.Open()
		catalog := state.graph.(*store_sqlite.Store).Catalog()
		checkouts, err := catalog.ListCheckouts(ctx, owner.FamilyID)
		require.NoError(t, err)
		for _, checkout := range checkouts {
			if checkout.CheckoutID != owner.CheckoutID {
				worktree = checkout.CheckoutID
			}
		}
		require.NotEmpty(t, worktree)
		require.True(t, state.lifecycle.ActivateCheckout(worktree, "test"))
		require.Eventually(t, func() bool {
			route, found, err := catalog.GetCheckoutRoute(ctx, worktree)
			return err == nil && found && graphview.RouteReady(route)
		}, time.Minute, 20*time.Millisecond, "the worktree was not routed")
	}) {
		return
	}

	for _, tc := range []struct {
		name string
		over func(*testing.T, *daemonState, *indexer.ViewBuildGate, *warmupTimings)
	}{
		{"base published", func(t *testing.T, state *daemonState, gate *indexer.ViewBuildGate, warmup *warmupTimings) {
			_, err := joinKnownStartupBases(ctx, state.basePublisher, gate)
			require.NoError(t, err)
			publishWarmupCompletion(ctx, state, &realController{graph: state.graph}, zap.NewNop(), gate, warmup, 0, 0)
		}},
		{"base given up", func(t *testing.T, state *daemonState, gate *indexer.ViewBuildGate, _ *warmupTimings) {
			_, err := joinKnownStartupBases(ctx, startupBaseJoinFunc(func(ctx context.Context) ([]indexer.InitialBasePublication, error) {
				outcomes, err := state.basePublisher.JoinScheduled(ctx)
				for i := range outcomes {
					outcomes[i].Err = errors.New("the copy was given up")
				}
				return outcomes, err
			}), gate)
			require.Error(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ask := func(state *daemonState) { state.lifecycle.NoteCheckoutUse(worktree, "test") }
			state, gate, warmup := boot(t, nothing, ask)
			ask(state)
			require.Never(t, func() bool { return state.lifecycle.LiveCoordinators("") > 0 },
				300*time.Millisecond, 10*time.Millisecond, "a question woke the worktree before the start was over")
			tc.over(t, state, gate, warmup)
			ask(state)
			require.Eventually(t, func() bool { return state.lifecycle.LiveCoordinators("") == 1 },
				30*time.Second, 10*time.Millisecond, "the first question after the start did not wake the worktree")
		})
	}
}
