//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graphview"
)

const (
	inputsWaitLine   = "initial committed base copy waits for the contract inputs"
	inputsWaitedLine = "initial committed base copy waited for the contract inputs"
)

// Given a repository right after its first index, whose contract inputs are
// still pending, when its first base is built, then the copy waits while
// somebody renews them and nothing else refuses it. Otherwise, or when they stay
// pending, the commit is read again.
func TestClaimedBaseCopyWaitsForContractInputs(t *testing.T) {
	const copied, read = "copy_generation_zero", "reparse_git_tree"
	// inputs are the pending ones of one build and whether somebody renews them.
	type inputs struct {
		renewed atomic.Bool
		accept  func() error
	}
	for _, tc := range []struct {
		name          string
		renewed       bool
		limit         time.Duration
		change        bool                   // the main checkout has an uncommitted change
		asked         func(in *inputs) error // when the build asks for the first time
		waiting       func(in *inputs) error // once the copy waits
		waits         int
		route, reason string
	}{
		{name: "they are accepted while it waits", renewed: true, waiting: func(in *inputs) error { return in.accept() },
			waits: 1, route: copied, reason: "the working tree is clean at the reserved tree"},
		{name: "they are accepted while the copy is planned", asked: func(in *inputs) error { return in.accept() },
			route: copied, reason: "the working tree is clean at the reserved tree"},
		{name: "their rebuild fails", renewed: true, waiting: func(in *inputs) error { in.renewed.Store(false); return nil },
			waits: 1, route: read, reason: copyRefusedByPendingInputs},
		{name: "the wait reaches its limit", renewed: true, limit: time.Millisecond,
			waits: 1, route: read, reason: copyRefusedByPendingInputs},
		{name: "nobody renews them", limit: time.Millisecond,
			route: read, reason: copyRefusedByPendingInputs},
		{name: "the main checkout has a change", renewed: true, change: true, limit: time.Millisecond,
			route: read, reason: "the working tree has uncommitted changes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, req, claim := asyncClaimedCopyFixture(t)
			core, logs := observer.New(zap.InfoLevel)
			b.Logger, b.copyInputsWaitLimit = zap.New(core), tc.limit
			in := &inputs{accept: indexAsyncCopyPrimary(t, b, req, false)}
			in.renewed.Store(tc.renewed)
			if tc.change {
				writeFile(t, filepath.Join(req.RootPath, "base.go"), "package dedicated\n\nfunc Changed() {}\n")
			}
			built, waited := make(chan struct{}), make(chan error, 1)
			end := sync.OnceFunc(func() { close(built) })
			defer end()
			go func() {
				if tc.waiting != nil && awaitLogLine(logs, inputsWaitLine, built) {
					waited <- tc.waiting(in)
				}
				close(waited)
			}()
			var first sync.Once
			var asked error
			started := time.Now()
			id, _ := buildClaimedBaseWithReport(t, b, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID,
				InputsRenewed: func() bool {
					if tc.asked != nil {
						first.Do(func() { asked = tc.asked(in) })
					}
					return in.renewed.Load()
				}})
			end()
			require.NoError(t, <-waited)
			require.NoError(t, asked)
			require.Equal(t, claim.GenerationID, id)
			require.Less(t, time.Since(started), claimedBaseCopyInputsWaitLimit/2, "the wait went on although nobody renews the inputs")
			route, reason := claimedRoute(t, logs)
			require.Equal(t, tc.route, route)
			require.Equal(t, tc.reason, reason)
			require.Len(t, logs.FilterMessage(inputsWaitLine).All(), tc.waits)
			ends := logs.FilterMessage(inputsWaitedLine).All()
			require.Len(t, ends, tc.waits)
			for _, line := range ends {
				require.Equal(t, tc.route == copied, line.ContextMap()["accepted"])
			}
		})
	}
}

// Given contract inputs that somebody renews, when a caller waits for the base,
// or HEAD has moved on, then its copy does not wait for them.
func TestContractInputsNeverHoldSomebodyWhoWaits(t *testing.T) {
	mi := &MultiIndexer{}
	defer mi.beginContractBaseline("repo")()
	p := &InitialBasePublisher{lifecycle: &CheckoutLifecycle{mi: mi}, observed: map[string]uint64{"repo": 1}}
	req := basePublishRequest{prefix: "repo", observed: 1}
	require.True(t, p.inputsRenewed(req))
	require.False(t, p.inputsRenewed(basePublishRequest{prefix: "elsewhere"}))
	done := p.waiting()
	require.False(t, p.inputsRenewed(req))
	done()
	require.True(t, p.inputsRenewed(req))
	p.observed["repo"]++
	require.False(t, p.inputsRenewed(req))
}

// Given pending contract inputs, then they count as being renewed from the start
// of the stuck repair until its rebuild has failed or accepted them, and never
// without a repair or in a repository that is not tracked.
func TestPendingContractInputsAreRenewedUntilTheirRebuildEnds(t *testing.T) {
	job := newRouteConstantFixture(t)
	renewed := func() bool { return job.mi.contractInputsRenewed("fixture") }
	accepted := func() bool {
		state, found, err := job.store.ContractInputStateContext(t.Context(), "fixture", "")
		return err == nil && found && state.Accepted
	}
	job.saveHeld("consts.go", "package fixture\nconst RoutePath = \"/held\"\n")
	require.False(t, accepted())
	require.False(t, renewed(), "there is no repair")

	idle := &ContractStuckRepair{options: ContractStuckRepairOptions{MultiIndexer: job.mi}}
	require.True(t, idle.renews("fixture"), "the repair has not looked yet")
	require.False(t, idle.renews("elsewhere"), "the repair never looks at a repository that is not tracked")
	idle.closed = true
	require.False(t, idle.renews("fixture"), "the repair has ended")

	var failing atomic.Bool
	failing.Store(true)
	options := job.options
	options.Yield = func(ctx context.Context) error {
		if failing.Load() {
			return errors.New("injected rebuild failure")
		}
		return ctx.Err()
	}
	rebuilds, look := repairCount("pending_header"), make(chan struct{})
	r, err := newContractStuckRepair(ContractStuckRepairOptions{Store: job.store, MultiIndexer: job.mi, Baseline: options, Period: contractRepairTestPeriod}, func(r *ContractStuckRepair) {
		r.beforeLane = func(string) {
			select {
			case <-look:
			case <-r.ctx.Done():
			}
		}
	})
	require.NoError(t, err)
	t.Cleanup(r.Close)
	require.True(t, renewed(), "the first look has not ended yet")
	close(look)
	require.Eventually(t, func() bool { return !renewed() }, 20*time.Second, time.Millisecond, "a failed rebuild counts as renewing")
	require.Greater(t, repairCount("pending_header"), rebuilds, "the inputs did not count as being renewed until the first rebuild")
	require.False(t, accepted())

	failing.Store(false)
	require.Eventually(t, func() bool { return accepted() && !renewed() }, 20*time.Second, 10*time.Millisecond)
}

// Given a repository that was indexed for the first time a moment ago, and a
// worktree of it, when its base is asked for, then the base is copied from the
// main index once the stuck repair has accepted the contract inputs.
func TestBaseRightAfterTheFirstIndexIsCopied(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	f := newLifecycleFixture(t, logger)
	t.Cleanup(f.close)
	installStartupPublisherRuntime(t, f)
	hooks := ContractCoreRuntimeHooks{Published: func(context.Context, string, string) {}}
	require.NoError(t, f.lc.SetContractCoreRuntime(hooks))
	f.mi.SetContractCoreRuntime(hooks)
	registered, err := f.lc.Register(t.Context(), config.RepoEntry{Path: f.gitRepo("fresh"), Name: "fresh"}, TrackSourceCLI)
	require.NoError(t, err)
	state, found, err := f.store.ContractInputStateContext(t.Context(), registered.Prefix, "")
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, state.Accepted, "the first index accepts its own inputs now, so nothing has to wait")
	allocateDependentCheckout(t, f, registered.FamilyID, "fresh-dependent")

	repair, err := NewContractStuckRepair(ContractStuckRepairOptions{Store: f.store, MultiIndexer: f.mi, Logger: logger, Period: contractRepairTestPeriod,
		Baseline: ContractFollowupCaptureOptions{Context: t.Context(), Store: f.store, MultiIndexer: f.mi, Registry: f.mi.registry, Config: config.Default().Index, Logger: logger,
			Materializer: &graphview.Materializer{Store: f.store, Catalog: f.catalog, Leases: f.lc.ViewLeases()},
			Yield:        func(ctx context.Context) error { return ctx.Err() }}})
	require.NoError(t, err)
	publisher := startupPublisher(t, f)
	t.Cleanup(repair.Close)
	publisher.Schedule(registered.Prefix)
	publisher.BeginDraining()
	require.Eventually(t, func() bool { return len(publisher.Outcomes()) == 1 }, time.Minute, 10*time.Millisecond)
	outcome := publisher.Outcomes()[0]
	require.NoError(t, outcome.Err)
	require.Empty(t, outcome.Skipped)
	require.Equal(t, outcome.GenerationID, f.familyOf(registered.Prefix).ActiveGenerationID)
	requireClaimedRoutes(t, logs, "copy_generation_zero")
	ends := logs.FilterMessage(inputsWaitedLine).All()
	require.Len(t, ends, 1, "the base was asked for when its inputs had long been accepted")
	require.Equal(t, true, ends[0].ContextMap()["accepted"])
}
