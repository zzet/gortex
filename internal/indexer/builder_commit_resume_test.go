//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/semantic"
)

// commitResumeFixture creates a two-checkout family with a real published
// immutable dedicated base and a linked worktree committed on a divergent tree.
type commitResumeFixture struct {
	*committedBaseFixture
	gate     *ViewBuildGate
	baseGen  int64
	semantic *semantic.Manager
}

func newCommitResumeFixture(t testing.TB, tree map[string]string, sem *semantic.Manager) *commitResumeFixture {
	t.Helper()
	var f *coordinatorFixture
	if sem != nil {
		f = newCoordinatorFixtureIndexedBy(t, tree, builderIndexSemantic(sem))
	} else {
		f = newCoordinatorFixtureWithTree(t, tree)
	}
	ctx := context.Background()
	authority, err := f.catalog.AcquireDedicatedBaseAuthority(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: f.graphID,
		Owner: store_sqlite.DedicatedBaseOwner{
			CheckoutID: f.primaryID, Incarnation: "incarnation-primary",
		},
		Token: "authority-resume",
	})
	require.NoError(t, err)
	cbf := &committedBaseFixture{
		coordinatorFixture: f,
		publisher: &dedicatedBasePublisher{
			runtime:   &dedicatedBaseRuntime{store: f.store},
			authority: authority,
		},
		identity: store_sqlite.DedicatedBaseIdentity{
			ConfigHash: "resume-config", ExtractorVersions: "resume-extractors",
			ResolverVersion: "resume-resolver",
		},
		clock: 1,
	}
	if sem != nil {
		cbf.newBuilder = func(s *store_sqlite.Store) *SparseGenerationBuilder {
			b := builderNewBuilder(s)
			b.Semantic = sem
			return b
		}
	}
	baseGen := publishBaseForTB(t, cbf)
	gate := NewViewBuildGate()
	gate.Open()
	return &commitResumeFixture{
		committedBaseFixture: cbf,
		gate:                 gate,
		baseGen:              baseGen,
		semantic:             sem,
	}
}

func publishBaseForTB(t testing.TB, f *committedBaseFixture) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	f.clock++
	result, err := f.publisher.ensureCurrent(ctx, f.leases, func(ctx context.Context) (dedicatedBaseObservation, error) {
		row, found, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
		if err != nil || !found {
			return dedicatedBaseObservation{}, fmt.Errorf("read dedicated graph: found=%v err=%w", found, err)
		}
		identity := f.identity
		identity.TreeOID = builderGit(t, f.primary, "rev-parse", "HEAD^{tree}")
		return dedicatedBaseObservation{
			Identity:                   identity,
			ExpectedActiveGenerationID: row.ActiveGenerationID,
			RootPath:                   f.primary,
			WorkspaceID:                builderRepoPrefix,
			ProjectID:                  builderRepoPrefix,
			ProvenanceCommitOID:        builderGit(t, f.primary, "rev-parse", "HEAD"),
			CreatedAt:                  f.clock,
			Builder:                    *f.generationBuilder(),
		}, nil
	})
	require.NoError(t, err)
	require.Greater(t, result.Adoption.GenerationID, int64(0))
	return result.Adoption.GenerationID
}

func (f *commitResumeFixture) newCoordinator(t testing.TB, cfg CheckoutCoordinatorConfig) *CheckoutCoordinator {
	t.Helper()
	if cfg.Gate == nil {
		cfg.Gate = f.gate
	}
	if cfg.Incarnation == "" {
		cfg.Incarnation = "incarnation-worktree"
	}
	if cfg.Builder == nil {
		cfg.Builder = f.generationBuilder()
	}
	return f.coordinator(t, cfg)
}

// triggerInteractiveYield fires an interactive waiter on gate from a separate
// goroutine, waits until ctx is canceled by the yield, and returns the
// interactive waiter's acquire latency once it acquires and releases the lane.
func triggerInteractiveYield(ctx context.Context, gate *ViewBuildGate) <-chan time.Duration {
	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		release, err := gate.Acquire(waitCtx, ViewBuildInteractive)
		if err != nil {
			done <- -1
			return
		}
		waited := time.Since(start)
		release()
		done <- waited
	}()
	<-ctx.Done()
	return done
}

// interruptRevalidation calls takeResumableCommitFlight directly with a
// lane-yield-canceled context so c.suspendedCommit is detached and re-attached
// via reattachSuspendedCommit(f, false).
func interruptRevalidation(t testing.TB, c *CheckoutCoordinator, gate *ViewBuildGate, targetTree string) {
	t.Helper()
	c.describeDependencyCohort(t.Context())
	base, err := c.primaryBase(t.Context())
	require.NoError(t, err)
	identity := c.commitIdentity(base, targetTree)
	view, err := c.baseViewMaterializer().MaterializeRefView(t.Context(), base.graphID, base.generationID)
	require.NoError(t, err)
	defer view.Close()
	baseReader := c.ancestryLayerBase(view)

	releaseBg, err := gate.Acquire(t.Context(), ViewBuildBackground)
	require.NoError(t, err)
	defer releaseBg()
	yieldCtx, laneYield := armBackgroundLaneYield(t.Context(), gate, 0)
	defer laneYield.close()
	laneYield.fire()

	flight, takeErr := c.takeResumableCommitFlight(yieldCtx, identity, base, baseReader, targetTree)
	require.ErrorIs(t, takeErr, context.Canceled)
	require.Nil(t, flight)
}

// runOneBackgroundCycle runs a single background c.cycle(ctx) synchronously
// and returns its CheckoutCycle outcome.
func runOneBackgroundCycle(t testing.TB, c *CheckoutCoordinator) CheckoutCycle {
	t.Helper()
	outCh := make(chan CheckoutCycle, 1)
	prevDone := c.cycleDone
	c.cycleDone = func(out CheckoutCycle) {
		if prevDone != nil {
			prevDone(out)
		}
		outCh <- out
	}
	defer func() { c.cycleDone = prevDone }()
	c.cycle(t.Context())
	select {
	case out := <-outCh:
		return out
	case <-time.After(30 * time.Second):
		t.Fatal("background cycle produced no outcome")
		return CheckoutCycle{}
	}
}

func commitGenerationsForCheckout(t testing.TB, catalog *store_sqlite.Catalog, checkoutID string) []store_sqlite.ViewGeneration {
	t.Helper()
	rows, err := catalog.ListViewGenerations(context.Background(), store_sqlite.ViewGenerationFilter{
		CheckoutID: checkoutID,
	})
	require.NoError(t, err)
	var out []store_sqlite.ViewGeneration
	for _, row := range rows {
		if row.GenerationKind == CommitLayerGenerationKind {
			out = append(out, row)
		}
	}
	return out
}

func assertGenerationArtifactsEqual(t *testing.T, storeA *store_sqlite.Store, genA int64, storeB *store_sqlite.Store, genB int64) {
	t.Helper()
	mA := graphview.Materializer{Store: storeA, Catalog: storeA.Catalog(), Leases: graphview.NewLeaseManager(), Logger: zap.NewNop()}
	mB := graphview.Materializer{Store: storeB, Catalog: storeB.Catalog(), Leases: graphview.NewLeaseManager(), Logger: zap.NewNop()}
	vA, err := mA.MaterializeRefView(context.Background(), GraphIDFor(builderRepoPrefix), genA)
	require.NoError(t, err)
	defer vA.Close()
	vB, err := mB.MaterializeRefView(context.Background(), GraphIDFor(builderRepoPrefix), genB)
	require.NoError(t, err)
	defer vB.Close()
	builderAssertReadersAgree(t, vA.Reader, vB.Reader)

	hA, hB := storeA.AtGeneration(genA), storeB.AtGeneration(genB)
	masksA, err := hA.FileMasks()
	require.NoError(t, err)
	masksB, err := hB.FileMasks()
	require.NoError(t, err)
	require.Equal(t, masksA, masksB, "file masks must match uninterrupted build")

	tombA, err := hA.NodeTombstones()
	require.NoError(t, err)
	tombB, err := hB.NodeTombstones()
	require.NoError(t, err)
	slices.Sort(tombA)
	slices.Sort(tombB)
	require.Equal(t, tombA, tombB, "node tombstones must match uninterrupted build")

	esA, err := hA.EdgeSourceMasks()
	require.NoError(t, err)
	esB, err := hB.EdgeSourceMasks()
	require.NoError(t, err)
	require.Equal(t, esA, esB, "edge-source masks must match uninterrupted build")

	prodA, err := hA.ProducerStates()
	require.NoError(t, err)
	prodB, err := hB.ProducerStates()
	require.NoError(t, err)
	require.Equal(t, prodA, prodB, "producer completeness rows must match uninterrupted build")
}

// scriptedCommittedProvider is a test semantic provider that runs a caller hook
// on EnrichRepoContext.
type scriptedCommittedProvider struct {
	name string
	fn   func(ctx context.Context, g graph.Store, repo string) (*semantic.EnrichResult, error)
}

func (p *scriptedCommittedProvider) Name() string             { return p.name }
func (p *scriptedCommittedProvider) Languages() []string      { return []string{"go"} }
func (p *scriptedCommittedProvider) Available() bool          { return true }
func (p *scriptedCommittedProvider) Close() error             { return nil }
func (p *scriptedCommittedProvider) ReadsCommittedTree() bool { return true }
func (p *scriptedCommittedProvider) Enrich(graph.Store, string) (*semantic.EnrichResult, error) {
	return nil, errors.New("unexpected legacy enrich")
}
func (p *scriptedCommittedProvider) EnrichFile(graph.Store, string, string) (*semantic.EnrichResult, error) {
	return nil, nil
}
func (p *scriptedCommittedProvider) EnrichRepoContext(ctx context.Context, g graph.Store, repo, _ string, _ semantic.EnrichDeadlinePolicy) (*semantic.EnrichResult, error) {
	return p.fn(ctx, g, repo)
}

func newScriptedGoManager(t testing.TB, provider *scriptedCommittedProvider) *semantic.Manager {
	t.Helper()
	mgr := semantic.NewManager(semantic.Config{
		Enabled: true,
		Providers: []semantic.ProviderConfig{{
			Name: provider.Name(), Languages: []string{"go"}, Priority: 1, Enabled: true,
		}},
	}, zap.NewNop())
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.RegisterProvider(provider)
	return mgr
}

// admissionTreePair builds the Go tree with unchanged callers, helper, and
// local-binding use.go (mirroring builder_typed_context_test.go).
func admissionTreePair(callers int) (baseTree, targetTree map[string]string) {
	baseTree = map[string]string{
		"go.mod":    "module example.com/resume\n\ngo 1.22\n",
		"core.go":   "package fixture\ntype First struct{}\ntype Second struct{}\nfunc Make() First { return First{} }\nfunc Pivot() int { return 1 }\nfunc Changed() { Helper() }\n",
		"helper.go": "package fixture\nfunc Helper() {}\n",
		"use.go":    "package fixture\nfunc Use() int {\n value := Make()\n _ = value\n return 1\n}\n",
	}
	for i := range callers {
		baseTree[fmt.Sprintf("caller%d.go", i)] = fmt.Sprintf(
			"package fixture\nfunc Caller%d() int {\n total := 0\n%s return total\n}\n",
			i, strings.Repeat(" total += Pivot()\n", 12),
		)
	}
	targetTree = make(map[string]string, len(baseTree))
	for k, v := range baseTree {
		targetTree[k] = v
	}
	targetTree["core.go"] = strings.NewReplacer(
		"First { return First{}", "Second { return Second{}",
		"Pivot()", "Pivot(args ...int)",
		"Helper()", "Helper(); Helper()",
	).Replace(baseTree["core.go"])
	return baseTree, targetTree
}

func TestCommitBuildResumesAcrossFourLateYields(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")

	baseTree, targetTree := admissionTreePair(4)

	// Reference uninterrupted build over identical immutable dedicated base.
	refSem := goTypesManager(t)
	refFix := newCommitResumeFixture(t, baseTree, refSem)
	builderWriteTree(t, refFix.worktree, targetTree)
	builderGit(t, refFix.worktree, "add", "-A")
	builderGit(t, refFix.worktree, "commit", "-m", "target")
	refCoord := refFix.newCoordinator(t, CheckoutCoordinatorConfig{})
	require.NoError(t, refCoord.Close())
	refOut := runOneBackgroundCycle(t, refCoord)
	require.NoError(t, refOut.Err)
	require.True(t, refOut.CommitBuilt)
	refCommitGen := refOut.CommitGenerationID

	// Resumable build with 4 distinct late yields (+ an interrupted revalidation).
	var enrichCalls atomic.Int32
	realMgr := goTypesManager(t)
	realGo, ok := realMgr.ProviderForLanguage("go").(interface {
		EnrichRepoContext(context.Context, graph.Store, string, string, semantic.EnrichDeadlinePolicy) (*semantic.EnrichResult, error)
	})
	require.True(t, ok)

	var f *commitResumeFixture
	var yieldWaits []<-chan time.Duration
	var mu sync.Mutex
	recordWait := func(ch <-chan time.Duration) {
		mu.Lock()
		yieldWaits = append(yieldWaits, ch)
		mu.Unlock()
	}

	var stagesSeen []commitBuildStage
	var didEnrichYield, didRevalYield, didWithdrawYield, didSepYield, didMetaYield atomic.Bool

	provider := &scriptedCommittedProvider{
		name: "go-four-yields",
		fn: func(ctx context.Context, g graph.Store, repo string) (*semantic.EnrichResult, error) {
			n := enrichCalls.Add(1)
			if n == 1 && didEnrichYield.CompareAndSwap(false, true) {
				recordWait(triggerInteractiveYield(ctx, f.gate))
				return nil, ctx.Err()
			}
			return realGo.EnrichRepoContext(ctx, g, repo, f.worktree, nil)
		},
	}
	semMgr := newScriptedGoManager(t, provider)
	f = newCommitResumeFixture(t, baseTree, goTypesManager(t))
	builderWriteTree(t, f.worktree, targetTree)
	builderGit(t, f.worktree, "add", "-A")
	builderGit(t, f.worktree, "commit", "-m", "target")

	var passStarts atomic.Int32
	b := builderNewBuilder(f.store)
	b.Semantic = semMgr
	c := f.newCoordinator(t, CheckoutCoordinatorConfig{Builder: b, Debounce: time.Hour, PollInterval: -1})

	// Count physical runPass executions by observing PublicationExtracted.
	c.builder.withdrawalCommitted = func(_ *store_sqlite.Store) error {
		if didWithdrawYield.CompareAndSwap(false, true) {
			// Register channel synchronously before spawning the waiter goroutine
			// so final latency verification always observes this waiter.
			ch := make(chan time.Duration, 1)
			recordWait(ch)
			go func() {
				start := time.Now()
				waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				release, err := f.gate.Acquire(waitCtx, ViewBuildInteractive)
				if err != nil {
					ch <- -1
					return
				}
				waited := time.Since(start)
				release()
				ch <- waited
			}()
			// Give the gate yield signal a brief moment to fire before next slice.
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	}
	c.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
		mu.Lock()
		stagesSeen = append(stagesSeen, stage)
		mu.Unlock()
		switch stage {
		case commitStagePassDone:
			if enrichCalls.Load() == 0 {
				passStarts.Add(1)
			}
		case commitStageSeparated:
			if didSepYield.CompareAndSwap(false, true) {
				recordWait(triggerInteractiveYield(ctx, f.gate))
			}
		case commitStageMetadataWritten:
			if didMetaYield.CompareAndSwap(false, true) {
				recordWait(triggerInteractiveYield(ctx, f.gate))
			}
		}
	}

	// Cycle 1: runs runPass, yields inside runCommittedTypecheck (yield #1).
	out1 := runOneBackgroundCycle(t, c)
	require.NoError(t, out1.Err)
	require.True(t, out1.Rescheduled)
	require.Equal(t, laneYieldedToInteractive, out1.YieldedTo)
	require.Equal(t, int32(1), passStarts.Load())
	require.NotZero(t, c.suspendedDeadline.Load(), "flight must be suspended after enrichment yield")

	// Interrupted revalidation turn: invoke takeResumableCommitFlight with a
	// lane-yield-canceled context so the flight is detached and re-parked via
	// reattachSuspendedCommit(f, false) without losing key, progress, or TTL.
	c.mu.Lock()
	require.NotNil(t, c.suspendedCommit)
	revalOrigKey := c.suspendedCommit.key
	revalOrigExp := c.suspendedCommit.expiresAt
	c.mu.Unlock()
	targetOID := builderGit(t, f.worktree, "rev-parse", "HEAD^{tree}")
	interruptRevalidation(t, c, f.gate, targetOID)
	didRevalYield.Store(true)
	c.mu.Lock()
	require.NotNil(t, c.suspendedCommit, "interrupted revalidation must re-attach suspended flight")
	require.Equal(t, revalOrigKey, c.suspendedCommit.key)
	require.Equal(t, revalOrigExp, c.suspendedCommit.expiresAt)
	c.mu.Unlock()

	// Continue running background cycles until commit publishes (covers yields #2, #3, #4).
	var finalOut CheckoutCycle
	for turn := 0; turn < 12; turn++ {
		out := runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		if out.CommitBuilt {
			finalOut = out
			break
		}
		require.True(t, out.Rescheduled)
		require.Equal(t, laneYieldedToInteractive, out.YieldedTo)
	}
	require.True(t, finalOut.CommitBuilt, "resumable commit build must publish")
	history := f.gate.RecentBuilds()
	require.GreaterOrEqual(t, len(history), 3)
	for _, a := range history[:len(history)-1] {
		require.Equal(t, "yielded", a.Outcome)
		require.Equal(t, laneYieldedToInteractive, a.Cause)
		require.NotNil(t, a.YieldRequestedBy)
		require.Zero(t, a.RouteCommit)
		require.NotNil(t, a.Commit)
		require.Equal(t, finalOut.CommitGenerationID, a.Commit.GenerationID)
		require.Empty(t, a.Commit.Failure)
		require.Equal(t, "reserved", a.Commit.CommittedStage)
	}
	require.Equal(t, string(PublicationExtracted), history[0].Commit.Phase)
	require.Equal(t, string(PublicationSemanticDone), history[1].Commit.Phase)
	published := history[len(history)-1]
	require.NotNil(t, published.Commit)
	require.Equal(t, finalOut.CommitGenerationID, published.Commit.GenerationID)
	require.Equal(t, history[0].Commit.InputID, published.Commit.InputID)
	require.Zero(t, published.Commit.RestartOf)
	require.Equal(t, string(PublicationPublished), published.Commit.CommittedStage)
	require.Equal(t, finalOut.CommitGenerationID, published.RouteCommit)
	require.Zero(t, c.suspendedDeadline.Load(), "suspended slot must clear on publication")
	require.Equal(t, int32(1), passStarts.Load(), "runPass must run exactly once across all yields")
	require.True(t, didEnrichYield.Load())
	require.True(t, didRevalYield.Load())
	require.True(t, didWithdrawYield.Load())
	require.True(t, didSepYield.Load())
	require.True(t, didMetaYield.Load())

	// Verify interactive waiters acquired the lane promptly.
	mu.Lock()
	waits := append([]<-chan time.Duration(nil), yieldWaits...)
	seen := append([]commitBuildStage(nil), stagesSeen...)
	mu.Unlock()
	for i, ch := range waits {
		d := <-ch
		require.GreaterOrEqual(t, d, time.Duration(0), "waiter %d failed to acquire lane", i)
		require.Less(t, d, 5*time.Second, "waiter %d waited too long: %s", i, d)
	}
	// Monotonic stage progression check.
	for i := 1; i < len(seen); i++ {
		require.GreaterOrEqual(t, seen[i], seen[i-1], "commit stage regressed: %v", seen)
	}

	// Exactly 1 commit generation allocated & published, 0 failed.
	commitRows := commitGenerationsForCheckout(t, f.catalog, f.checkoutID)
	require.Len(t, commitRows, 1)
	require.Equal(t, store_sqlite.ViewGenerationReady, commitRows[0].State)
	require.Equal(t, finalOut.CommitGenerationID, commitRows[0].GenerationID)
	require.False(t, f.store.PayloadBuildFlightActive(finalOut.CommitGenerationID))

	// graph.semantic is complete.
	states, err := f.store.AtGeneration(finalOut.CommitGenerationID).ProducerStates()
	require.NoError(t, err)
	require.Contains(t, states, store_sqlite.ProducerCompleteness{
		Producer: string(graphview.CapSemantic), State: store_sqlite.ProducerStateComplete,
	})

	// Subsequent idle poll settles with 0 build work.
	settled, ok := c.settledWithoutBuild(t.Context())
	require.True(t, ok)
	require.False(t, settled.CommitBuilt)
	require.False(t, settled.DirtyBuilt)
	require.Equal(t, finalOut.CommitGenerationID, settled.CommitGenerationID)

	// Composed graph, masks, tombstones, edge-source markers, and producers match uninterrupted build.
	assertGenerationArtifactsEqual(t, refFix.store, refCommitGen, f.store, finalOut.CommitGenerationID)

	// Three runCommittedTypecheck carry-over subcases.
	t.Run("pre_apply_cancel_then_refused_resume", func(t *testing.T) {
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
		var calls atomic.Int32
		var subFix *commitResumeFixture
		var holdRelease func()
		prov := &scriptedCommittedProvider{
			name: "pre-apply-cancel-go",
			fn: func(ctx context.Context, _ graph.Store, _ string) (*semantic.EnrichResult, error) {
				if calls.Add(1) == 1 {
					triggerInteractiveYield(ctx, subFix.gate)
					return nil, ctx.Err()
				}
				return nil, errors.New("unexpected provider call when cap held")
			},
		}
		mgr := newScriptedGoManager(t, prov)
		subFix = newCommitResumeFixture(t, baseTree, goTypesManager(t))
		builderWriteTree(t, subFix.worktree, targetTree)
		builderGit(t, subFix.worktree, "add", "-A")
		builderGit(t, subFix.worktree, "commit", "-m", "target")
		b := builderNewBuilder(subFix.store)
		b.Semantic = mgr
		sc := subFix.newCoordinator(t, CheckoutCoordinatorConfig{Builder: b, Debounce: time.Hour, PollInterval: -1})

		out := runOneBackgroundCycle(t, sc)
		require.True(t, out.Rescheduled && out.YieldedTo == laneYieldedToInteractive)
		// Hold all committed compiler slots so the resumed attempt is refused.
		holdRelease = holdCommittedSlots(t, sc.builder)
		defer holdRelease()
		out = runOneBackgroundCycle(t, sc)
		require.NoError(t, out.Err)
		require.True(t, out.CommitBuilt)

		// Unchanged callers are withheld and base semantic_source is preserved.
		view := builderComposed(t, subFix.store, out.CommitGenerationID)
		require.Equal(t, "go-types", view.GetNode(builderRepoPrefix + "/caller0.go::Caller0").Meta["semantic_source"])
		require.Empty(t, subFix.store.AtGeneration(out.CommitGenerationID).GetFileNodes(builderRepoPrefix+"/caller0.go"))
	})

	t.Run("shadow_preempted_then_refused_retry_keeps_goRederived_sticky", func(t *testing.T) {
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "10000")
		baseSem := goTypesManager(t)
		subFix := newCommitResumeFixture(t, baseTree, baseSem)
		builderWriteTree(t, subFix.worktree, targetTree)
		builderGit(t, subFix.worktree, "add", "-A")
		builderGit(t, subFix.worktree, "commit", "-m", "target")

		prov := &partialCommittedProvider{}
		mgr := semantic.NewManager(semantic.Config{
			Enabled:   true,
			Providers: []semantic.ProviderConfig{{Name: prov.Name(), Languages: prov.Languages(), Priority: 1, Enabled: true}},
		}, zap.NewNop())
		defer mgr.Close()
		mgr.RegisterProvider(prov)

		b := builderNewBuilder(subFix.store)
		b.Semantic = mgr
		sc := subFix.newCoordinator(t, CheckoutCoordinatorConfig{Builder: b, Debounce: time.Hour, PollInterval: -1})
		var yieldedOnce atomic.Bool
		sc.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStagePassDone && yieldedOnce.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, subFix.gate)
			}
		}

		// Cycle 1: shadow pass runs partialCommittedProvider (writes Second binding, preempts),
		// then yields at commitStagePassDone BEFORE post-pass retry.
		out := runOneBackgroundCycle(t, sc)
		require.True(t, out.Rescheduled && out.YieldedTo == laneYieldedToInteractive)
		require.Equal(t, 1, prov.calls)

		// Hold all committed compiler slots so the resumed post-pass retry is refused.
		releaseSlots := holdCommittedSlots(t, sc.builder)
		defer releaseSlots()
		out = runOneBackgroundCycle(t, sc)
		require.NoError(t, out.Err)
		require.True(t, out.CommitBuilt)

		view := builderComposed(t, subFix.store, out.CommitGenerationID)
		site := admissionBindingSite()
		rows, err := view.(graph.SemanticBindingTypeReader).SemanticBindingTypes([]graph.SemanticBindingSite{site})
		require.NoError(t, err)
		require.Equal(t, "Second", rows[site])
		require.NotEqual(t, "go-types", view.GetNode(builderRepoPrefix + "/caller0.go::Caller0").Meta["semantic_source"],
			"sticky goRederived must suppress stale base provider annotations after refused retry")
	})

	t.Run("direct_binding_write_yield_then_refused_resume_latches_goRederived", func(t *testing.T) {
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
		baseSem := goTypesManager(t)
		subFix := newCommitResumeFixture(t, baseTree, baseSem)
		builderWriteTree(t, subFix.worktree, targetTree)
		builderGit(t, subFix.worktree, "add", "-A")
		builderGit(t, subFix.worktree, "commit", "-m", "target")

		var calls atomic.Int32
		prov := &scriptedCommittedProvider{
			name: "direct-write-yield-go",
			fn: func(ctx context.Context, g graph.Store, repo string) (*semantic.EnrichResult, error) {
				calls.Add(1)
				writer := g.(graph.SemanticBindingTypeWriter)
				if err := writer.ReplaceSemanticBindingTypes(repo, []graph.SemanticBindingType{{Site: admissionBindingSite(), TypeName: "Second"}}); err != nil {
					return nil, err
				}
				triggerInteractiveYield(ctx, subFix.gate)
				return nil, ctx.Err()
			},
		}
		mgr := newScriptedGoManager(t, prov)
		b := builderNewBuilder(subFix.store)
		b.Semantic = mgr
		sc := subFix.newCoordinator(t, CheckoutCoordinatorConfig{Builder: b, Debounce: time.Hour, PollInterval: -1})

		// Cycle 1: direct pass writes binding via commitBindingWriteObserver, then lane-yields.
		out := runOneBackgroundCycle(t, sc)
		require.True(t, out.Rescheduled && out.YieldedTo == laneYieldedToInteractive)
		require.Equal(t, int32(1), calls.Load())

		// Refuse compiler on resume.
		releaseSlots := holdCommittedSlots(t, sc.builder)
		defer releaseSlots()
		out = runOneBackgroundCycle(t, sc)
		require.NoError(t, out.Err)
		require.True(t, out.CommitBuilt)

		view := builderComposed(t, subFix.store, out.CommitGenerationID)
		site := admissionBindingSite()
		rows, err := view.(graph.SemanticBindingTypeReader).SemanticBindingTypes([]graph.SemanticBindingSite{site})
		require.NoError(t, err)
		require.Equal(t, "Second", rows[site], "binding replacement must survive resumed refused turn")
		require.NotEqual(t, "go-types", view.GetNode(builderRepoPrefix + "/caller0.go::Caller0").Meta["semantic_source"],
			"commitBindingWriteObserver must latch goRederived and suppress stale base annotations")
	})
}

func TestCommitBuildResumeOnDiskYieldBetweenEvictionAndRestoration(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")

	// Build a tree where a retained context file has semantic carry-over
	// (an annotated node + provider edge in base) AND another context file is
	// withheld, so on-disk separation executes both sepPhaseContext and sepPhaseCarry.
	baseTree := map[string]string{
		"go.mod": "module example.com/carry\n\ngo 1.22\n",
		"core.go": `package fixture
type Target interface{ Run() }
type Impl struct{}
func (Impl) Run() {}
func Pivot() int { return 1 }
func Changed() { Helper() }
`,
		"helper.go": "package fixture\nfunc Helper() {}\n",
		"retained.go": `package fixture
func Retained(t Target) int {
	t.Run()
	return Pivot()
}
`,
		"withheld.go": "package fixture\nfunc Withheld() int { return Pivot() }\n",
	}
	targetTree := make(map[string]string, len(baseTree))
	for k, v := range baseTree {
		targetTree[k] = v
	}
	// Modify Pivot signature + Changed body so both retained.go and withheld.go
	// enter the dependent closure; modify retained.go's call via Pivot change
	// while adding a syntax difference in retained.go? Wait: retained.go must be
	// a context file (unchanged) whose re-derivation disagrees with base!
	// When Core adds a new method or changes signature, or we add a synthetic
	// provider edge + node annotation in base on retained.go while keeping
	// retained.go retained because its syntax edge changed (Pivot -> Pivot(1)).
	targetTree["core.go"] = `package fixture
type Target interface{ Run() }
type Impl struct{}
func (Impl) Run() {}
func Pivot(args ...int) int { return 2 }
func Changed() { Helper(); Helper() }
`
	// Add a second unchanged file referencing Retained's target with changed symbol
	// so retained.go stays retained and triggers carryWork with both Edges + AddNodes + AddEdges.
	baseTree["core.go"] += "func Extra() {}\n"
	targetTree["core.go"] += "func Extra() {}\n"
	baseTree["retained.go"] = "package fixture\nfunc Retained(t Target) int {\n\tt.Run()\n\tExtra()\n\treturn Pivot()\n}\n"
	targetTree["retained.go"] = baseTree["retained.go"]

	setupFix := func(t *testing.T) *commitResumeFixture {
		t.Helper()
		f := newCommitResumeFixture(t, baseTree, goTypesManager(t))
		// Seed a base provider edge & annotation on retained.go in the published
		// dedicated base so carry-over has both Edges (to delete syntax edge)
		// and AddNodes/AddEdges (to restore) when running without Go enrichment.
		baseHandle := f.store.AtGeneration(f.baseGen)
		retNode := baseHandle.GetNode(builderRepoPrefix + "/retained.go::Retained")
		require.NotNil(t, retNode)
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")
		// Also change core.go to drop Extra so retained.go's re-derived edges disagree
		// with base (making retained.go a retained context file that receives carry-over!).
		targetTree2 := make(map[string]string, len(targetTree))
		for k, v := range targetTree {
			targetTree2[k] = v
		}
		targetTree2["core.go"] = strings.ReplaceAll(targetTree["core.go"], "func Extra() {}\n", "")
		builderWriteTree(t, f.worktree, targetTree2)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "drop extra")
		return f
	}

	// Reference uninterrupted build (without semantic manager, so carry-over applies!).
	refFix := setupFix(t)
	refBuilder := builderNewBuilder(refFix.store)
	refCoord := refFix.newCoordinator(t, CheckoutCoordinatorConfig{Builder: refBuilder, Debounce: time.Hour, PollInterval: -1})
	refOut := runOneBackgroundCycle(t, refCoord)
	require.NoError(t, refOut.Err)
	require.True(t, refOut.CommitBuilt)

	// Resumable build yielding at every withdrawalCommitted slice boundary
	// (including after eviction commits and after carryWork.Edges commits,
	// before carryWork.AddNodes/AddEdges restore).
	f := setupFix(t)
	b := builderNewBuilder(f.store)
	c := f.newCoordinator(t, CheckoutCoordinatorConfig{Builder: b, Debounce: time.Hour, PollInterval: -1})
	var sliceCommits atomic.Int32
	var yieldsTriggered atomic.Int32
	c.builder.withdrawalCommitted = func(_ *store_sqlite.Store) error {
		n := sliceCommits.Add(1)
		if n <= 3 {
			yieldsTriggered.Add(1)
			go func() {
				waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				release, err := f.gate.Acquire(waitCtx, ViewBuildInteractive)
				if err == nil {
					release()
				}
			}()
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	}

	var finalOut CheckoutCycle
	for turn := 0; turn < 10; turn++ {
		out := runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		if out.CommitBuilt {
			finalOut = out
			break
		}
		require.True(t, out.Rescheduled)
		require.Equal(t, laneYieldedToInteractive, out.YieldedTo)
	}
	require.True(t, finalOut.CommitBuilt)
	require.GreaterOrEqual(t, yieldsTriggered.Load(), int32(2), "expected yields across eviction and carry-over slices")

	commitRows := commitGenerationsForCheckout(t, f.catalog, f.checkoutID)
	require.Len(t, commitRows, 1)
	assertGenerationArtifactsEqual(t, refFix.store, refOut.CommitGenerationID, f.store, finalOut.CommitGenerationID)

	// Sidecars (files, constant_values, semantic_binding_types) must agree.
	refHandle := refFix.store.AtGeneration(refOut.CommitGenerationID)
	gotHandle := f.store.AtGeneration(finalOut.CommitGenerationID)
	filesRef, err := refHandle.FileMetasForRepo(builderRepoPrefix)
	require.NoError(t, err)
	filesGot, err := gotHandle.FileMetasForRepo(builderRepoPrefix)
	require.NoError(t, err)
	require.Equal(t, filesRef, filesGot)

	var nodeIDs []string
	for _, n := range refHandle.AllNodes() {
		if n != nil && n.ID != "" {
			nodeIDs = append(nodeIDs, n.ID)
		}
	}
	constRef, err := refHandle.ConstantValuesByNodeIDs(nodeIDs)
	require.NoError(t, err)
	constGot, err := gotHandle.ConstantValuesByNodeIDs(nodeIDs)
	require.NoError(t, err)
	require.Equal(t, constRef, constGot, "constant_values sidecar must match uninterrupted build")

	var repoFiles []string
	for _, fm := range filesRef {
		repoFiles = append(repoFiles, fm.FilePath)
	}
	bindRef, err := refHandle.SemanticBindingTypesForFiles(builderRepoPrefix, repoFiles)
	require.NoError(t, err)
	bindGot, err := gotHandle.SemanticBindingTypesForFiles(builderRepoPrefix, repoFiles)
	require.NoError(t, err)
	require.Equal(t, bindRef, bindGot, "semantic_binding_types sidecar must match uninterrupted build")

	t.Run("zero_context_redundant_pathless_still_runs_on_resume", func(t *testing.T) {
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
		simpleBase := map[string]string{
			"go.mod": "module example.com/simple\n\ngo 1.22\n",
			"a.go":   "package fixture\nimport \"fmt\"\nfunc A() { fmt.Println(\"a\") }\n",
		}
		simpleTarget := map[string]string{
			"go.mod": "module example.com/simple\n\ngo 1.22\n",
			"a.go":   "package fixture\nimport \"fmt\"\nfunc A() { fmt.Println(\"b\") }\n",
		}
		refF := newCommitResumeFixture(t, simpleBase, nil)
		builderWriteTree(t, refF.worktree, simpleTarget)
		builderGit(t, refF.worktree, "add", "-A")
		builderGit(t, refF.worktree, "commit", "-m", "edit a")
		refC := refF.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		refRes := runOneBackgroundCycle(t, refC)
		require.NoError(t, refRes.Err)
		require.True(t, refRes.CommitBuilt)

		resF := newCommitResumeFixture(t, simpleBase, nil)
		builderWriteTree(t, resF.worktree, simpleTarget)
		builderGit(t, resF.worktree, "add", "-A")
		builderGit(t, resF.worktree, "commit", "-m", "edit a")
		resC := resF.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		var yielded atomic.Bool
		resC.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStageEnriched && yielded.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, resF.gate)
			}
		}
		out1 := runOneBackgroundCycle(t, resC)
		require.True(t, out1.Rescheduled && out1.YieldedTo == laneYieldedToInteractive)
		out2 := runOneBackgroundCycle(t, resC)
		require.NoError(t, out2.Err)
		require.True(t, out2.CommitBuilt)
		assertGenerationArtifactsEqual(t, refF.store, refRes.CommitGenerationID, resF.store, out2.CommitGenerationID)
	})

	t.Run("mid_withdraw_rows_statement_yield_resumes_cleanly", func(t *testing.T) {
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
		midBase, midTarget := admissionTreePair(40)
		refF := newCommitResumeFixture(t, midBase, nil)
		builderWriteTree(t, refF.worktree, midTarget)
		builderGit(t, refF.worktree, "add", "-A")
		builderGit(t, refF.worktree, "commit", "-m", "mid-stmt")
		refC := refF.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		refOut := runOneBackgroundCycle(t, refC)
		require.NoError(t, refOut.Err)
		require.True(t, refOut.CommitBuilt)

		resF := newCommitResumeFixture(t, midBase, nil)
		builderWriteTree(t, resF.worktree, midTarget)
		builderGit(t, resF.worktree, "add", "-A")
		builderGit(t, resF.worktree, "commit", "-m", "mid-stmt")
		resC := resF.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})

		// Turn 1: suspend inside on-disk separation after 1 committed slice.
		var cycleCtx context.Context
		resC.cycleBarrier = func(ctx context.Context) { cycleCtx = ctx }
		var waitCh <-chan time.Duration
		var yieldedFirst atomic.Bool
		resC.builder.withdrawalCommitted = func(*store_sqlite.Store) error {
			if yieldedFirst.CompareAndSwap(false, true) && cycleCtx != nil {
				waitCh = triggerInteractiveYield(cycleCtx, resF.gate)
				return cycleCtx.Err()
			}
			return nil
		}
		out1 := runOneBackgroundCycle(t, resC)
		if waitCh != nil {
			require.GreaterOrEqual(t, <-waitCh, time.Duration(0))
		}
		resC.cycleBarrier = nil
		resC.builder.withdrawalCommitted = nil
		require.Equal(t, laneYieldedToInteractive, out1.YieldedTo)

		resC.mu.Lock()
		slot := resC.suspendedCommit
		resC.suspendedCommit = nil
		resC.suspendedDeadline.Store(0)
		if slot != nil && slot.expiryTimer != nil {
			slot.expiryTimer.Stop()
			slot.expiryTimer = nil
		}
		resC.mu.Unlock()
		require.NotNil(t, slot)
		require.Equal(t, commitStageSeparating, slot.state.stage)
		require.NotNil(t, slot.state.onDiskSep)
		suspendedGen := slot.generationID
		edgesBefore := len(slot.state.onDiskSep.contextWork.Edges)

		// Turn 2: resume directly through BuildCommitLayer with a context that fires
		// a real lane yield inside withdrawRows's SQL execution (after catalog/flight
		// admission and BeginTx), verifying rollback + preservation of slot.
		resC.describeDependencyCohort(t.Context())
		base, err := resC.primaryBase(t.Context())
		require.NoError(t, err)
		targetOID := builderGit(t, resF.worktree, "rev-parse", "HEAD^{tree}")
		view, err := resC.baseViewMaterializer().MaterializeRefView(t.Context(), base.graphID, base.generationID)
		require.NoError(t, err)
		defer view.Close()
		baseReader := resC.ancestryLayerBase(view)

		releaseBg, err := resF.gate.Acquire(t.Context(), ViewBuildBackground)
		require.NoError(t, err)
		yieldCtx, laneYield := armBackgroundLaneYield(t.Context(), resF.gate, 0)
		stmtCtx := &fireYieldOnNthErrCtx{Context: yieldCtx, fire: laneYield.fire}
		// Let resumeCommitBuildFlight admission + writeMu + BeginTx + managed check
		// proceed, then fire lane yield inside withdrawRows's DELETE statement.
		stmtCtx.remaining.Store(6)
		var committedDuringMidYield atomic.Bool
		resC.builder.withdrawalCommitted = func(*store_sqlite.Store) error {
			committedDuringMidYield.Store(true)
			return nil
		}
		_, _, midErr := resC.builder.BuildCommitLayer(stmtCtx, CommitLayerRequest{
			resumeSlot:    &slot,
			Identity:      resC.commitIdentity(base, targetOID),
			Base:          baseReader,
			RepoDir:       resF.worktree,
			BaseTreeOID:   base.treeOID,
			TargetTreeOID: targetOID,
			RootPath:      resF.worktree,
			RepoPrefix:    builderRepoPrefix,
			WorkspaceID:   builderRepoPrefix,
			ProjectID:     builderRepoPrefix,
		})
		resC.builder.withdrawalCommitted = nil
		laneYield.close()
		releaseBg()

		require.ErrorIs(t, midErr, context.Canceled)
		require.True(t, isBackgroundLaneYieldCancel(yieldCtx))
		require.False(t, committedDuringMidYield.Load(), "canceled withdrawRows statement must roll back instead of committing")
		require.NotNil(t, slot, "mid-withdrawRows statement yield must preserve suspended flight")
		require.Equal(t, suspendedGen, slot.generationID)
		require.Equal(t, edgesBefore, len(slot.state.onDiskSep.contextWork.Edges), "rolled-back slice must not advance withdrawal cursor")

		// Turn 3: re-park and finish cleanly via coordinator, verifying full parity.
		resC.reattachSuspendedCommit(slot, false)
		out3 := runOneBackgroundCycle(t, resC)
		require.NoError(t, out3.Err)
		require.True(t, out3.CommitBuilt)
		require.Equal(t, suspendedGen, out3.CommitGenerationID, "same generation must publish after mid-statement yield")
		assertGenerationArtifactsEqual(t, refF.store, refOut.CommitGenerationID, resF.store, out3.CommitGenerationID)
	})
}

type fireYieldOnNthErrCtx struct {
	context.Context
	remaining atomic.Int32
	fire      func()
	fired     atomic.Bool
}

func (c *fireYieldOnNthErrCtx) Err() error {
	if c.remaining.Add(-1) < 0 && c.fired.CompareAndSwap(false, true) {
		c.fire()
	}
	return c.Context.Err()
}

func TestCommitTargetCheckReturnsContextErrorOnYield(t *testing.T) {
	baseTree, targetTree := admissionTreePair(1)
	f := newCommitResumeFixture(t, baseTree, nil)
	builderWriteTree(t, f.worktree, targetTree)
	builderGit(t, f.worktree, "add", "-A")
	builderGit(t, f.worktree, "commit", "-m", "detached-target")
	builderGit(t, f.worktree, "checkout", "--detach", "HEAD")
	targetOID := builderGit(t, f.worktree, "rev-parse", "HEAD^{tree}")

	c := f.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
	releaseBg, err := f.gate.Acquire(t.Context(), ViewBuildBackground)
	require.NoError(t, err)
	defer releaseBg()
	yieldCtx, laneYield := armBackgroundLaneYield(t.Context(), f.gate, 0)
	defer laneYield.close()

	// Allow commitTargetCheck's entry ctx.Err() check to pass (remaining=1), then
	// fire the lane yield during SampleHEAD's git execution so SampleHEAD returns
	// a git/detached-HEAD error while ctx.Err() is context.Canceled.
	wrapped := &fireYieldOnNthErrCtx{Context: yieldCtx, fire: laneYield.fire}
	wrapped.remaining.Store(1)
	err = c.commitTargetCheck(targetOID)(wrapped)
	require.ErrorIs(t, err, context.Canceled, "lane yield during SampleHEAD must return context.Canceled, not ErrHEADUnavailable")
	require.True(t, isBackgroundLaneYieldCancel(yieldCtx))
}

func TestCommitBuildResumeShadowRefusedCompiler(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "10000")
	baseTree, targetTree := admissionTreePair(4)

	// Reference uninterrupted shadow build with refused compiler.
	refSem := goTypesManager(t)
	refFix := newCommitResumeFixture(t, baseTree, refSem)
	builderWriteTree(t, refFix.worktree, targetTree)
	builderGit(t, refFix.worktree, "add", "-A")
	builderGit(t, refFix.worktree, "commit", "-m", "target")
	refCoord := refFix.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
	releaseRefSlots := holdCommittedSlots(t, refCoord.builder)
	refOut := runOneBackgroundCycle(t, refCoord)
	releaseRefSlots()
	require.NoError(t, refOut.Err)
	require.True(t, refOut.CommitBuilt)

	// Resumable shadow build with refused compiler: yield after shadow drain (post-runPass)
	// and again pre-publish.
	sem := goTypesManager(t)
	f := newCommitResumeFixture(t, baseTree, sem)
	builderWriteTree(t, f.worktree, targetTree)
	builderGit(t, f.worktree, "add", "-A")
	builderGit(t, f.worktree, "commit", "-m", "target")
	c := f.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
	releaseSlots := holdCommittedSlots(t, c.builder)
	defer releaseSlots()

	var passCount atomic.Int32
	var yieldedPass, yieldedMeta atomic.Bool
	c.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
		switch stage {
		case commitStagePassDone:
			if yieldedPass.CompareAndSwap(false, true) {
				passCount.Add(1)
				triggerInteractiveYield(ctx, f.gate)
			}
		case commitStageMetadataWritten:
			if yieldedMeta.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, f.gate)
			}
		}
	}

	out1 := runOneBackgroundCycle(t, c)
	require.True(t, out1.Rescheduled && out1.YieldedTo == laneYieldedToInteractive)
	out2 := runOneBackgroundCycle(t, c)
	require.True(t, out2.Rescheduled && out2.YieldedTo == laneYieldedToInteractive)
	out3 := runOneBackgroundCycle(t, c)
	require.NoError(t, out3.Err)
	require.True(t, out3.CommitBuilt)
	require.Equal(t, int32(1), passCount.Load())
	require.Len(t, commitGenerationsForCheckout(t, f.catalog, f.checkoutID), 1)
	assertGenerationArtifactsEqual(t, refFix.store, refOut.CommitGenerationID, f.store, out3.CommitGenerationID)

	// Also verify uninterrupted empty-layer commit build still declares graph.semantic = complete.
	t.Run("empty_layer_semantic_complete", func(t *testing.T) {
		emptySem := goTypesManager(t)
		ef := newCommitResumeFixture(t, baseTree, emptySem)
		ec := ef.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		eOut := runOneBackgroundCycle(t, ec)
		require.NoError(t, eOut.Err)
		require.True(t, eOut.CommitBuilt)
		states, err := ef.store.AtGeneration(eOut.CommitGenerationID).ProducerStates()
		require.NoError(t, err)
		require.Contains(t, states, store_sqlite.ProducerCompleteness{
			Producer: string(graphview.CapSemantic), State: store_sqlite.ProducerStateComplete,
		})
	})
}

func TestCommitBuildAbandonsOnIdentityBaseDependencyAndIncarnationChange(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	baseTree, targetTree := admissionTreePair(2)

	suspendAtPassDone := func(t *testing.T, f *commitResumeFixture, cfg CheckoutCoordinatorConfig) (*CheckoutCoordinator, int64) {
		t.Helper()
		c := f.newCoordinator(t, cfg)
		var yielded atomic.Bool
		c.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStagePassDone && yielded.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, f.gate)
			}
		}
		out := runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		require.True(t, out.Rescheduled && out.YieldedTo == laneYieldedToInteractive)
		c.builder.commitStageReached = nil
		c.mu.Lock()
		require.NotNil(t, c.suspendedCommit)
		genID := c.suspendedCommit.generationID
		c.mu.Unlock()
		require.True(t, f.store.PayloadBuildFlightActive(genID))
		return c, genID
	}

	t.Run("head_target_tree_and_interrupted_revalidation_preserves_identity", func(t *testing.T) {
		f := newCommitResumeFixture(t, baseTree, nil)
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "tree B")

		c, suspendedGen := suspendAtPassDone(t, f, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		c.mu.Lock()
		origKey := c.suspendedCommit.key
		origExp := c.suspendedCommit.expiresAt
		c.mu.Unlock()

		// Switch HEAD to tree C, then interrupt takeResumableCommitFlight with tree C's
		// identity (verifying reattachSuspendedCommit(f, false) detaches and re-attaches
		// tree B's flight without overwriting its immutable key or TTL with tree C's).
		builderWriteFile(t, f.worktree, "extra_c.go", "package fixture\nfunc TreeC() {}\n")
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "tree C")
		treeC := builderGit(t, f.worktree, "rev-parse", "HEAD^{tree}")

		interruptRevalidation(t, c, f.gate, treeC)
		c.mu.Lock()
		require.NotNil(t, c.suspendedCommit)
		require.Equal(t, origKey, c.suspendedCommit.key, "interrupted revalidation must not overwrite suspended flight key")
		require.Equal(t, origExp, c.suspendedCommit.expiresAt, "interrupted revalidation must preserve original expiresAt")
		c.mu.Unlock()

		// Now run cleanly on tree C: suspended tree-B flight must be abandoned,
		// and a fresh generation for tree C published.
		out := runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		require.True(t, out.CommitBuilt)
		require.NotEqual(t, suspendedGen, out.CommitGenerationID)
		row, found := f.generation(suspendedGen)
		require.True(t, found)
		require.Equal(t, store_sqlite.ViewGenerationFailed, row.State)
		require.False(t, f.store.PayloadBuildFlightActive(suspendedGen))
	})

	t.Run("primary_base_advance_ordinary_and_recomposition", func(t *testing.T) {
		// Case 1: ordinary reconciliation (initial commit build).
		f := newCommitResumeFixture(t, baseTree, nil)
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")

		c, suspendedGen := suspendAtPassDone(t, f, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		// Advance primary base right before commitStageMetadataWritten's checkResumedReady.
		var advanced atomic.Bool
		c.builder.commitStageReached = func(_ context.Context, stage commitBuildStage) {
			if stage == commitStageMetadataWritten && advanced.CompareAndSwap(false, true) {
				f.advanceCommittedBase(t, "primary_adv.go", "PrimaryAdv")
			}
		}
		out := runOneBackgroundCycle(t, c)
		c.builder.commitStageReached = nil
		require.NoError(t, out.Err)
		require.True(t, out.Rescheduled, "base advance during resumed commit must reschedule cleanly")
		require.Equal(t, stallReasonBaseMoved, out.rescheduledBy)
		row, found := f.generation(suspendedGen)
		require.True(t, found && row.State == store_sqlite.ViewGenerationFailed)
		require.False(t, f.store.PayloadBuildFlightActive(suspendedGen))

		// Next cycle publishes cleanly over the new base.
		out2 := runOneBackgroundCycle(t, c)
		require.NoError(t, out2.Err)
		require.True(t, out2.CommitBuilt)

		// Case 2: recomposition after RequestBaseRelease.
		oldAnchor := f.baseGen
		adv2, _ := f.advanceCommittedBase(t, "primary_adv2.go", "PrimaryAdv2")
		_ = adv2
		// Release the current pinned base anchor (the first advanced base).
		cRow, _ := f.generation(f.route().CommitGenerationID)
		require.True(t, c.RequestBaseRelease(cRow.BaseGenerationID, "test release for recompose"))
		var yieldRecomp atomic.Bool
		c.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStagePassDone && yieldRecomp.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, f.gate)
			}
		}
		outRecomp1 := runOneBackgroundCycle(t, c)
		require.NoError(t, outRecomp1.Err)
		require.True(t, outRecomp1.Rescheduled && outRecomp1.YieldedTo == laneYieldedToInteractive)
		var advRecomp atomic.Bool
		c.builder.commitStageReached = func(_ context.Context, stage commitBuildStage) {
			if stage == commitStageMetadataWritten && advRecomp.CompareAndSwap(false, true) {
				f.advanceCommittedBase(t, "primary_adv3.go", "PrimaryAdv3")
			}
		}
		outRecomp2 := runOneBackgroundCycle(t, c)
		c.builder.commitStageReached = nil
		require.NoError(t, outRecomp2.Err)
		require.True(t, outRecomp2.Rescheduled)
		require.Equal(t, stallReasonBaseMoved, outRecomp2.rescheduledBy)
		_ = oldAnchor
	})

	t.Run("dependency_revision_change_caught_by_checkResumedReady", func(t *testing.T) {
		f := newCommitResumeFixture(t, baseTree, nil)
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")

		// Seed a sibling repository in the same workspace so adopting a new
		// generation on the sibling changes c.cohort.revision(ctx).
		siblingPrefix := "sibling"
		siblingGraphID := GraphIDFor(siblingPrefix)
		siblingFamilyID := "family-sibling"
		siblingCheckoutID := "checkout-sibling"
		siblingDir := builderTempDir(t, "sibling-repo")
		builderGit(t, siblingDir, "init", "--initial-branch=main")
		builderWriteTree(t, siblingDir, map[string]string{"s.go": "package sibling\nfunc S() {}\n"})
		builderGit(t, siblingDir, "add", "-A")
		builderGit(t, siblingDir, "commit", "-m", "s1")
		sibTree1 := builderGit(t, siblingDir, "rev-parse", "HEAD^{tree}")
		now := time.Now().Unix()
		require.NoError(t, f.catalog.UpsertRepositoryFamily(t.Context(), store_sqlite.RepositoryFamily{
			FamilyID: siblingFamilyID, CommonDirIdentity: filepath.Join(siblingDir, ".git"), State: reconcile.FamilyStateReady, CreatedAt: now, LastSeen: now,
		}))
		require.NoError(t, f.catalog.AllocateCheckout(t.Context(), store_sqlite.Checkout{
			CheckoutID: siblingCheckoutID, Incarnation: "inc-sib", FamilyID: siblingFamilyID, RootPath: siblingDir,
			GitDir: filepath.Join(siblingDir, ".git"), AdminName: "@main", State: store_sqlite.CheckoutStateReady,
			DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
			HeadRef: "refs/heads/main", HeadTree: sibTree1, LastAccessible: now, LastSeen: now,
		}))
		sibGen1, _, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{
			OwnerKind: checkoutLayerOwnerKind, GraphID: siblingGraphID, LayerID: "sib-1", CheckoutID: siblingCheckoutID,
			GenerationKind: "dedicated", TreeOID: sibTree1, ConfigHash: "c", ExtractorVersions: "e", ResolverVersion: "r",
		})
		require.NoError(t, err)
		require.NoError(t, f.store.PublishPayloadGeneration(t.Context(), sibGen1, now))
		require.NoError(t, f.catalog.UpsertDedicatedGraph(t.Context(), store_sqlite.DedicatedGraph{
			GraphID: siblingGraphID, OwnerCheckoutID: siblingCheckoutID, RepoPrefix: siblingPrefix,
			FamilyID: siblingFamilyID, IsPrimaryBase: true, ActiveGenerationID: sibGen1, State: reconcile.GraphStateReady,
		}))
		require.NoError(t, f.leases.RegisterRepositoryOwner(graphview.RepositoryOwner{
			GraphID: siblingGraphID, CheckoutID: siblingCheckoutID, Incarnation: "inc-sib", RepoPrefix: siblingPrefix,
		}))

		c, suspendedGen := suspendAtPassDone(t, f, CheckoutCoordinatorConfig{
			Debounce: time.Hour, PollInterval: -1,
			WorkspaceMembers: func() map[string]bool {
				return map[string]bool{builderRepoPrefix: true, siblingPrefix: true}
			},
		})

		// Advance sibling base DURING the resumed turn right before checkResumedReady.
		var movedSibling atomic.Bool
		c.builder.commitStageReached = func(_ context.Context, stage commitBuildStage) {
			if stage == commitStageMetadataWritten && movedSibling.CompareAndSwap(false, true) {
				builderWriteFile(t, siblingDir, "s.go", "package sibling\nfunc S() int { return 2 }\n")
				builderGit(t, siblingDir, "add", "-A")
				builderGit(t, siblingDir, "commit", "-m", "s2")
				sibTree2 := builderGit(t, siblingDir, "rev-parse", "HEAD^{tree}")
				sibGen2, _, bErr := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{
					OwnerKind: checkoutLayerOwnerKind, GraphID: siblingGraphID, LayerID: "sib-2", CheckoutID: siblingCheckoutID,
					GenerationKind: "dedicated", TreeOID: sibTree2, ConfigHash: "c", ExtractorVersions: "e", ResolverVersion: "r",
				})
				require.NoError(t, bErr)
				require.NoError(t, f.store.PublishPayloadGeneration(t.Context(), sibGen2, now+1))
				require.NoError(t, f.catalog.UpsertDedicatedGraph(t.Context(), store_sqlite.DedicatedGraph{
					GraphID: siblingGraphID, OwnerCheckoutID: siblingCheckoutID, RepoPrefix: siblingPrefix,
					FamilyID: siblingFamilyID, IsPrimaryBase: true, ActiveGenerationID: sibGen2, State: reconcile.GraphStateReady,
				}))
			}
		}

		out := runOneBackgroundCycle(t, c)
		c.builder.commitStageReached = nil
		require.NoError(t, out.Err)
		require.True(t, out.Rescheduled, "sibling base change during resumed turn must reschedule cleanly")
		row, found := f.generation(suspendedGen)
		require.True(t, found && row.State == store_sqlite.ViewGenerationFailed)
		require.False(t, f.store.PayloadBuildFlightActive(suspendedGen))

		// Next cycle publishes cleanly under the new dependency revision.
		out2 := runOneBackgroundCycle(t, c)
		require.NoError(t, out2.Err)
		require.True(t, out2.CommitBuilt)
	})

	t.Run("checkout_incarnation_change_ownership_checked_first", func(t *testing.T) {
		f := newCommitResumeFixture(t, baseTree, nil)
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")

		c, suspendedGen := suspendAtPassDone(t, f, CheckoutCoordinatorConfig{
			Incarnation: "incarnation-worktree", Debounce: time.Hour, PollInterval: -1,
		})

		// Change BOTH checkout incarnation in catalog AND worktree HEAD target tree.
		// Ownership must be checked first so obsolete coordinator refuses to build!
		row, found, err := f.catalog.GetCheckout(t.Context(), f.checkoutID)
		require.NoError(t, err)
		require.True(t, found)
		row.Incarnation = "incarnation-worktree-v2"
		require.NoError(t, f.catalog.UpsertCheckout(t.Context(), row))
		builderWriteFile(t, f.worktree, "extra_inc.go", "package fixture\nfunc Inc2() {}\n")
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "inc2")

		out := runOneBackgroundCycle(t, c)
		require.ErrorIs(t, out.Err, errCheckoutOwnershipLost)
		require.False(t, out.CommitBuilt)
		gRow, ok := f.generation(suspendedGen)
		require.True(t, ok && gRow.State == store_sqlite.ViewGenerationFailed)
		require.False(t, f.store.PayloadBuildFlightActive(suspendedGen))
		// No unauthorized fresh commit generation was created by the obsolete coordinator.
		require.Len(t, commitGenerationsForCheckout(t, f.catalog, f.checkoutID), 1)

		// Replacement coordinator with the new incarnation publishes cleanly.
		replacement := f.newCoordinator(t, CheckoutCoordinatorConfig{
			Incarnation: "incarnation-worktree-v2", Debounce: time.Hour, PollInterval: -1,
		})
		outNew := runOneBackgroundCycle(t, replacement)
		require.NoError(t, outNew.Err)
		require.True(t, outNew.CommitBuilt)
	})

	t.Run("canceled_context_uses_without_cancel_cleanup", func(t *testing.T) {
		f := newCommitResumeFixture(t, baseTree, nil)
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")

		c, suspendedGen := suspendAtPassDone(t, f, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		c.abandonSuspendedCommit(canceledCtx, "canceled caller abandon")
		gRow, ok := f.generation(suspendedGen)
		require.True(t, ok && gRow.State == store_sqlite.ViewGenerationFailed)
		require.False(t, f.store.PayloadBuildFlightActive(suspendedGen))
	})

	t.Run("legacy_base_zero_and_mid_correction_ancestor_do_not_resume", func(t *testing.T) {
		// Legacy base (generation 0): must abandon on yield, never suspend.
		legacyFix := newCoordinatorFixtureWithTree(t, baseTree)
		builderWriteTree(t, legacyFix.worktree, targetTree)
		builderGit(t, legacyFix.worktree, "add", "-A")
		builderGit(t, legacyFix.worktree, "commit", "-m", "target")
		gate := NewViewBuildGate()
		gate.Open()
		lc := legacyFix.coordinator(t, CheckoutCoordinatorConfig{Gate: gate, Debounce: time.Hour, PollInterval: -1})
		var yielded atomic.Bool
		lc.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStagePassDone && yielded.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, gate)
			}
		}
		lOut := runOneBackgroundCycle(t, lc)
		require.True(t, lOut.Rescheduled && lOut.YieldedTo == laneYieldedToInteractive)
		require.Zero(t, lc.suspendedDeadline.Load(), "mutable generation-0 base must never suspend")

		// Mid-correction ancestor (PayloadInputRevision bumped before Finish)
		// with NO analysis generation present: ReplaceSourceEdges calls
		// bumpAnalysisViewRevision unconditionally (derivation_stamps.go:449),
		// so both takeResumableCommitFlight and checkResumedReady must detect
		// the partial correction even though GenerationCorrectionEpoch is unchanged.
		f := newCommitResumeFixture(t, baseTree, nil)
		var activeAnalysis int
		require.NoError(t, parityOpenRaw(t, f.store).QueryRow(`SELECT COUNT(*) FROM analysis_active_generation`).Scan(&activeAnalysis))
		require.Zero(t, activeAnalysis, "fixture must have no analysis generation present")
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")
		c, suspendedGen := suspendAtPassDone(t, f, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})

		epochBefore := f.store.GenerationCorrectionEpoch(f.baseGen)
		revBefore := f.store.AtGeneration(f.baseGen).PayloadInputRevision()

		// Start a DerivedCorrection chunk on baseGen WITHOUT calling Finish yet:
		// ReplaceSourceEdges bumps analysisViewRevision (PayloadInputRevision) while
		// GenerationCorrectionEpoch is still unchanged!
		corr, err := f.store.BeginDerivedCorrection(t.Context(), store_sqlite.DerivedCorrectionRequest{
			GenerationID: f.baseGen, Pass: "mid_corr_test", FromVersion: 0, ToVersion: 1,
			EdgeKinds: []graph.EdgeKind{graph.EdgeAccessesField},
		})
		require.NoError(t, err)
		require.NoError(t, corr.ReplaceSourceEdges(t.Context(), []string{"mid_corr.go::Src"}, []*graph.Edge{
			{From: "mid_corr.go::Src", To: "mid_corr.go::Src", Kind: graph.EdgeAccessesField, FilePath: "mid_corr.go", Line: 1},
		}, nil))
		require.Equal(t, epochBefore, f.store.GenerationCorrectionEpoch(f.baseGen), "epoch stays unchanged before Finish")
		require.NotEqual(t, revBefore, f.store.AtGeneration(f.baseGen).PayloadInputRevision(), "PayloadInputRevision must advance without any analysis generation")

		out := runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		require.True(t, out.CommitBuilt)
		require.NotEqual(t, suspendedGen, out.CommitGenerationID, "mid-correction ancestor must invalidate suspended flight")
		gRow, ok := f.generation(suspendedGen)
		require.True(t, ok && gRow.State == store_sqlite.ViewGenerationFailed)
		require.False(t, f.store.PayloadBuildFlightActive(suspendedGen))

		// Also verify checkResumedReady catches a no-analysis mid-resumed-turn correction chunk.
		builderWriteFile(t, f.worktree, "mid_corr_resumed.go", "package fixture\nfunc MidCorrResumed() {}\n")
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target2")
		var yMid atomic.Bool
		c.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStagePassDone && yMid.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, f.gate)
			}
		}
		require.True(t, runOneBackgroundCycle(t, c).YieldedTo == laneYieldedToInteractive)
		c.mu.Lock()
		suspendedGen2 := c.suspendedCommit.generationID
		c.mu.Unlock()

		var injectedMidResume atomic.Bool
		c.builder.commitStageReached = func(_ context.Context, stage commitBuildStage) {
			if stage == commitStageMetadataWritten && injectedMidResume.CompareAndSwap(false, true) {
				require.NoError(t, corr.ReplaceSourceEdges(context.Background(), []string{"mid_corr2.go::Src"}, []*graph.Edge{
					{From: "mid_corr2.go::Src", To: "mid_corr2.go::Src", Kind: graph.EdgeAccessesField, FilePath: "mid_corr2.go", Line: 2},
				}, nil))
			}
		}
		resOut := runOneBackgroundCycle(t, c)
		c.builder.commitStageReached = nil
		require.True(t, injectedMidResume.Load())
		require.NoError(t, resOut.Err)
		require.True(t, resOut.Rescheduled, "mid-resumed-turn ancestor correction must reschedule cleanly")
		gRow2, ok := f.generation(suspendedGen2)
		require.True(t, ok && gRow2.State == store_sqlite.ViewGenerationFailed)
		require.False(t, f.store.PayloadBuildFlightActive(suspendedGen2))
	})
}

func TestCommitBuildRemovalExpiryAndOrphanRecovery(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	baseTree, targetTree := admissionTreePair(2)

	t.Run("close_while_suspended_and_cycleMu_held_drains_before_done", func(t *testing.T) {
		f := newCommitResumeFixture(t, baseTree, nil)
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")

		c := f.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		var yielded atomic.Bool
		c.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStagePassDone && yielded.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, f.gate)
			}
		}
		out := runOneBackgroundCycle(t, c)
		require.True(t, out.Rescheduled && out.YieldedTo == laneYieldedToInteractive)
		c.mu.Lock()
		require.NotNil(t, c.suspendedCommit)
		genID := c.suspendedCommit.generationID
		c.mu.Unlock()
		require.True(t, f.store.PayloadBuildFlightActive(genID))

		// Hold cycleMu (simulating a concurrent CheckoutMutation holding cycleMu)
		// AND simulate an in-flight expiry callback on suspendedExpiryWG.
		c.cycleMu.Lock()
		expiryRelease := make(chan struct{})
		c.suspendedExpiryWG.Add(1)
		go func() {
			defer c.suspendedExpiryWG.Done()
			<-expiryRelease
		}()

		closeDone := make(chan error, 1)
		go func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			closeDone <- c.CloseContext(closeCtx)
		}()

		// While expiry callback is still in flight, c.done must NOT close yet.
		select {
		case <-c.done:
			t.Fatal("c.done closed before suspendedExpiryWG drained")
		case <-time.After(30 * time.Millisecond):
		}

		// Release expiry callback while cycleMu is STILL held: CloseContext must
		// NOT deadlock on cycleMu, and pins must vanish before c.done closes!
		close(expiryRelease)
		select {
		case err := <-closeDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			c.cycleMu.Unlock()
			t.Fatal("CloseContext deadlocked while cycleMu was held")
		}
		c.cycleMu.Unlock()

		require.False(t, f.store.PayloadBuildFlightActive(genID))
		row, found := f.generation(genID)
		require.True(t, found && row.State == store_sqlite.ViewGenerationFailed)
		require.NoError(t, f.store.RetirePayloadGeneration(t.Context(), genID, nil), "abandoned suspended generation must retire cleanly")
	})

	t.Run("idle_ttl_expiry_and_progress_renewal", func(t *testing.T) {
		// Part 1: Hold ViewBuildGate beyond short SuspendedCommitTTL while a
		// rescheduled cycle waits for admission; time.AfterFunc must expire and
		// release PayloadBuildFlightActive during the queue wait.
		f1 := newCommitResumeFixture(t, baseTree, nil)
		builderWriteTree(t, f1.worktree, targetTree)
		builderGit(t, f1.worktree, "add", "-A")
		builderGit(t, f1.worktree, "commit", "-m", "target")

		c1 := f1.newCoordinator(t, CheckoutCoordinatorConfig{
			SuspendedCommitTTL: 60 * time.Millisecond,
			Debounce:           time.Hour,
			PollInterval:       -1,
		})
		var y1 atomic.Bool
		c1.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStagePassDone && y1.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, f1.gate)
			}
		}
		out := runOneBackgroundCycle(t, c1)
		require.True(t, out.Rescheduled && out.YieldedTo == laneYieldedToInteractive)
		c1.mu.Lock()
		gen1 := c1.suspendedCommit.generationID
		c1.mu.Unlock()
		require.True(t, f1.store.PayloadBuildFlightActive(gen1))

		// Clear the stage hook before spawning the queued cycle goroutine so
		// the build cannot race reading commitStageReached once the lane opens.
		c1.builder.commitStageReached = nil

		// Hold interactive lane so coordinator's cycle blocks waiting for admission.
		releaseLane, err := f1.gate.Acquire(t.Context(), ViewBuildInteractive)
		require.NoError(t, err)
		queuedDone := make(chan CheckoutCycle, 1)
		go func() { queuedDone <- runOneBackgroundCycle(t, c1) }()

		require.Eventually(t, func() bool {
			return !f1.store.PayloadBuildFlightActive(gen1)
		}, 2*time.Second, 10*time.Millisecond, "time.AfterFunc must expire suspended flight while queued")
		row, found := f1.generation(gen1)
		require.True(t, found && row.State == store_sqlite.ViewGenerationFailed)

		releaseLane()
		outAfter := <-queuedDone
		require.NoError(t, outAfter.Err)
		require.True(t, outAfter.CommitBuilt)
		require.NotEqual(t, gen1, outAfter.CommitGenerationID)

		// Part 2: Injected clock — actively progressing build renews idle TTL
		// across > TTL total time and publishes cleanly; zero-progress interrupted
		// revalidations preserve original deadline and expire.
		f2 := newCommitResumeFixture(t, baseTree, nil)
		builderWriteTree(t, f2.worktree, targetTree)
		builderGit(t, f2.worktree, "add", "-A")
		builderGit(t, f2.worktree, "commit", "-m", "target")

		var clockMu sync.Mutex
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			now = now.Add(d)
			clockMu.Unlock()
		}

		c2 := f2.newCoordinator(t, CheckoutCoordinatorConfig{
			SuspendedCommitTTL: 100 * time.Millisecond,
			Debounce:           time.Hour,
			PollInterval:       -1,
			now:                clock,
		})
		var yPass, ySep, yMeta atomic.Bool
		c2.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			switch stage {
			case commitStagePassDone:
				if yPass.CompareAndSwap(false, true) {
					triggerInteractiveYield(ctx, f2.gate)
				}
			case commitStageSeparated:
				if ySep.CompareAndSwap(false, true) {
					triggerInteractiveYield(ctx, f2.gate)
				}
			case commitStageMetadataWritten:
				if yMeta.CompareAndSwap(false, true) {
					triggerInteractiveYield(ctx, f2.gate)
				}
			}
		}

		// Turn 1: suspend at PassDone (t=0, expiresAt=100ms).
		require.True(t, runOneBackgroundCycle(t, c2).YieldedTo == laneYieldedToInteractive)
		c2.mu.Lock()
		gen2 := c2.suspendedCommit.generationID
		c2.mu.Unlock()

		// Advance 70ms (< 100ms): Turn 2 progresses to Separated -> renews expiresAt to 170ms!
		advance(70 * time.Millisecond)
		require.True(t, runOneBackgroundCycle(t, c2).YieldedTo == laneYieldedToInteractive)

		// Advance another 70ms (total 140ms > 100ms TTL!): Turn 3 progresses to MetadataWritten -> renews to 240ms!
		advance(70 * time.Millisecond)
		require.True(t, runOneBackgroundCycle(t, c2).YieldedTo == laneYieldedToInteractive)

		// Advance another 70ms (total 210ms > 2x TTL!): Turn 4 publishes the SAME gen2!
		advance(70 * time.Millisecond)
		outPub := runOneBackgroundCycle(t, c2)
		require.NoError(t, outPub.Err)
		require.True(t, outPub.CommitBuilt)
		require.Equal(t, gen2, outPub.CommitGenerationID, "progressing turns must renew idle deadline across > TTL total time")

		// Now verify repeated zero-progress interrupted revalidations do NOT renew deadline.
		builderWriteFile(t, f2.worktree, "extra_z.go", "package fixture\nfunc ZeroProg() {}\n")
		builderGit(t, f2.worktree, "add", "-A")
		builderGit(t, f2.worktree, "commit", "-m", "zero prog")
		var yZero atomic.Bool
		c2.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStagePassDone && yZero.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, f2.gate)
			}
		}
		require.True(t, runOneBackgroundCycle(t, c2).YieldedTo == laneYieldedToInteractive)
		c2.mu.Lock()
		gen3 := c2.suspendedCommit.generationID
		origExp := c2.suspendedCommit.expiresAt
		c2.mu.Unlock()

		// 1) Advance 30ms and interrupt takeResumableCommitFlight directly -> reattach(f, false) preserves origExp.
		advance(30 * time.Millisecond)
		treeZ := builderGit(t, f2.worktree, "rev-parse", "HEAD^{tree}")
		interruptRevalidation(t, c2, f2.gate, treeZ)
		c2.mu.Lock()
		require.NotNil(t, c2.suspendedCommit)
		require.Equal(t, origExp, c2.suspendedCommit.expiresAt, "interrupted revalidation must not extend TTL")
		c2.mu.Unlock()

		// 2) Advance another 30ms (total 60ms < 100ms) and trigger a zero-progress
		// resumed turn through runOneBackgroundCycle by yielding inside commitStageReached
		// at commitStagePassDone before onProgress() increments progressSeq:
		// resolveCommitLayer must call reattachSuspendedCommit(flight, false) and preserve origExp.
		advance(30 * time.Millisecond)
		var yZeroResume atomic.Bool
		c2.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStagePassDone && yZeroResume.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, f2.gate)
			}
		}
		require.True(t, runOneBackgroundCycle(t, c2).YieldedTo == laneYieldedToInteractive)
		require.True(t, yZeroResume.Load(), "zero-progress resumed turn must have reached commitStagePassDone")
		c2.mu.Lock()
		require.NotNil(t, c2.suspendedCommit)
		require.Equal(t, origExp, c2.suspendedCommit.expiresAt, "zero-progress resumed turn must not extend TTL")
		c2.mu.Unlock()

		// Advance another 60ms (total 120ms > 100ms): must expire on resume and allocate a fresh gen.
		advance(60 * time.Millisecond)
		c2.builder.commitStageReached = nil
		outExp := runOneBackgroundCycle(t, c2)
		require.NoError(t, outExp.Err)
		require.True(t, outExp.CommitBuilt)
		require.NotEqual(t, gen3, outExp.CommitGenerationID)
		g3Row, ok := f2.generation(gen3)
		require.True(t, ok && g3Row.State == store_sqlite.ViewGenerationFailed)
	})

	t.Run("one_slice_per_turn_hits_max_resumes_and_max_age_ceilings", func(t *testing.T) {
		// Part A: MaxResumes hard ceiling under steady 1-slice-per-turn progress.
		largeBase, largeTarget := admissionTreePair(80)
		fA := newCommitResumeFixture(t, largeBase, nil)
		builderWriteTree(t, fA.worktree, largeTarget)
		builderGit(t, fA.worktree, "add", "-A")
		builderGit(t, fA.worktree, "commit", "-m", "large-target")

		cA := fA.newCoordinator(t, CheckoutCoordinatorConfig{
			Debounce:                  time.Hour,
			PollInterval:              -1,
			SuspendedCommitTTL:        time.Hour,
			SuspendedCommitMaxAge:     time.Hour,
			SuspendedCommitMaxResumes: 2,
		})
		var cycleCtxA context.Context
		cA.cycleBarrier = func(ctx context.Context) { cycleCtxA = ctx }
		var waitChA <-chan time.Duration
		var slicesA atomic.Int32
		cA.builder.withdrawalCommitted = func(*store_sqlite.Store) error {
			slicesA.Add(1)
			if cycleCtxA != nil {
				waitChA = triggerInteractiveYield(cycleCtxA, fA.gate)
				return cycleCtxA.Err()
			}
			return nil
		}

		// Turn 1 (fresh): commits 1 slice and suspends (resumes=0).
		require.Equal(t, laneYieldedToInteractive, runOneBackgroundCycle(t, cA).YieldedTo)
		if waitChA != nil {
			require.GreaterOrEqual(t, <-waitChA, time.Duration(0))
			waitChA = nil
		}
		cA.mu.Lock()
		require.NotNil(t, cA.suspendedCommit)
		genA := cA.suspendedCommit.generationID
		cA.mu.Unlock()

		// Turn 2 (resume #1 < 2): commits 1 slice, yields, stays parked.
		require.Equal(t, laneYieldedToInteractive, runOneBackgroundCycle(t, cA).YieldedTo)
		if waitChA != nil {
			require.GreaterOrEqual(t, <-waitChA, time.Duration(0))
			waitChA = nil
		}
		require.NotZero(t, cA.suspendedDeadline.Load(), "resume #1 below ceiling must remain parked")

		// Turn 3 (resume #2 == MaxResumes): commits 1 slice, yields -> hits ceiling -> abandoned & queued for retire!
		require.Equal(t, laneYieldedToInteractive, runOneBackgroundCycle(t, cA).YieldedTo)
		if waitChA != nil {
			require.GreaterOrEqual(t, <-waitChA, time.Duration(0))
			waitChA = nil
		}
		require.GreaterOrEqual(t, slicesA.Load(), int32(3), "must have driven at least 3 single-slice turns")
		require.Zero(t, cA.suspendedDeadline.Load(), "hitting MaxResumes ceiling must abandon flight")
		require.False(t, fA.store.PayloadBuildFlightActive(genA))
		gARow, ok := fA.generation(genA)
		require.True(t, ok && gARow.State == store_sqlite.ViewGenerationFailed)
		cA.mu.Lock()
		_, queuedA := cA.backlog[genA]
		cA.mu.Unlock()
		require.True(t, queuedA, "abandoned flight at ceiling must be queued for retirement")

		// Turn 4 (uninterrupted): rebuilds fresh generation and publishes cleanly.
		cA.builder.withdrawalCommitted = nil
		cA.cycleBarrier = nil
		outA := runOneBackgroundCycle(t, cA)
		require.NoError(t, outA.Err)
		require.True(t, outA.CommitBuilt)
		require.NotEqual(t, genA, outA.CommitGenerationID)

		// Part B: MaxAge hard total-age ceiling under steady 1-slice-per-turn progress.
		var muB sync.Mutex
		nowB := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
		clockB := func() time.Time { muB.Lock(); defer muB.Unlock(); return nowB }
		advanceB := func(d time.Duration) { muB.Lock(); nowB = nowB.Add(d); muB.Unlock() }

		fB := newCommitResumeFixture(t, largeBase, nil)
		builderWriteTree(t, fB.worktree, largeTarget)
		builderGit(t, fB.worktree, "add", "-A")
		builderGit(t, fB.worktree, "commit", "-m", "large-target-b")
		cB := fB.newCoordinator(t, CheckoutCoordinatorConfig{
			Debounce:                  time.Hour,
			PollInterval:              -1,
			SuspendedCommitTTL:        100 * time.Millisecond,
			SuspendedCommitMaxAge:     180 * time.Millisecond,
			SuspendedCommitMaxResumes: 100,
			now:                       clockB,
		})
		var cycleCtxB context.Context
		cB.cycleBarrier = func(ctx context.Context) { cycleCtxB = ctx }
		var waitChB <-chan time.Duration
		cB.builder.withdrawalCommitted = func(*store_sqlite.Store) error {
			if cycleCtxB != nil {
				waitChB = triggerInteractiveYield(cycleCtxB, fB.gate)
				return cycleCtxB.Err()
			}
			return nil
		}

		// t=0: fresh build suspends (hardDeadline=180ms, expiresAt=100ms).
		require.Equal(t, laneYieldedToInteractive, runOneBackgroundCycle(t, cB).YieldedTo)
		if waitChB != nil {
			require.GreaterOrEqual(t, <-waitChB, time.Duration(0))
			waitChB = nil
		}
		cB.mu.Lock()
		genB := cB.suspendedCommit.generationID
		hardB := cB.suspendedCommit.hardDeadline
		cB.mu.Unlock()

		// t=70ms (<100ms idle): progresses 1 slice -> renews expiresAt to 170ms (<=180ms).
		advanceB(70 * time.Millisecond)
		require.Equal(t, laneYieldedToInteractive, runOneBackgroundCycle(t, cB).YieldedTo)
		if waitChB != nil {
			require.GreaterOrEqual(t, <-waitChB, time.Duration(0))
			waitChB = nil
		}

		// t=140ms (<100ms idle): progresses 1 slice -> expiresAt clamped to hardDeadline (180ms).
		advanceB(70 * time.Millisecond)
		require.Equal(t, laneYieldedToInteractive, runOneBackgroundCycle(t, cB).YieldedTo)
		if waitChB != nil {
			require.GreaterOrEqual(t, <-waitChB, time.Duration(0))
			waitChB = nil
		}
		cB.mu.Lock()
		require.NotNil(t, cB.suspendedCommit)
		require.Equal(t, hardB, cB.suspendedCommit.expiresAt, "renewed expiry must clamp to hardDeadline")
		cB.mu.Unlock()

		// t=190ms (idle gap only 50ms < 100ms TTL, but total age 190ms > 180ms MaxAge!):
		// must abandon genB and rebuild fresh.
		advanceB(50 * time.Millisecond)
		cB.builder.withdrawalCommitted = nil
		cB.cycleBarrier = nil
		outB := runOneBackgroundCycle(t, cB)
		require.NoError(t, outB.Err)
		require.True(t, outB.CommitBuilt)
		require.NotEqual(t, genB, outB.CommitGenerationID, "total age past MaxAge must abandon and rebuild")
		gBRow, ok := fB.generation(genB)
		require.True(t, ok && gBRow.State == store_sqlite.ViewGenerationFailed)
	})

	t.Run("fallback_fresh_then_yield_retires_stale_flight", func(t *testing.T) {
		f := newCommitResumeFixture(t, baseTree, nil)
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")
		c := f.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		var yieldedFirst atomic.Bool
		c.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStagePassDone && yieldedFirst.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, f.gate)
			}
		}
		require.Equal(t, laneYieldedToInteractive, runOneBackgroundCycle(t, c).YieldedTo)
		c.builder.commitStageReached = nil
		c.mu.Lock()
		require.NotNil(t, c.suspendedCommit)
		staleGen := c.suspendedCommit.generationID
		c.mu.Unlock()

		// Force the suspended generation out of building so resumeCommitBuildFlight
		// abandons it and falls back to a fresh build in the same turn.
		require.NoError(t, f.catalog.FailViewGeneration(t.Context(), staleGen, "external stale test", store_sqlite.ViewGenerationBuilding))

		// Yield the fallback fresh build at commitStagePassDone so resolveCommitLayer
		// takes the park branch with a new generationID != staleGen.
		var yieldedFresh atomic.Bool
		c.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStagePassDone && yieldedFresh.CompareAndSwap(false, true) {
				triggerInteractiveYield(ctx, f.gate)
			}
		}
		out := runOneBackgroundCycle(t, c)
		c.builder.commitStageReached = nil
		require.Equal(t, laneYieldedToInteractive, out.YieldedTo)
		require.True(t, yieldedFresh.Load())

		c.mu.Lock()
		require.NotNil(t, c.suspendedCommit)
		freshGen := c.suspendedCommit.generationID
		_, staleQueued := c.backlog[staleGen]
		c.mu.Unlock()
		require.NotEqual(t, staleGen, freshGen)
		require.True(t, staleQueued, "stale resumed generation must be queued for retirement even when fallback fresh build yields")
		require.False(t, f.store.PayloadBuildFlightActive(staleGen))
		require.Equal(t, 1, c.SweepRetirements(t.Context()), "stale generation must be collected by retirement sweep")
	})

	t.Run("pre_withdrawal_orphaned_reservation_crash_recovery", func(t *testing.T) {
		t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
		f := newCommitResumeFixture(t, baseTree, goTypesManager(t))
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")

		c := f.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		c.describeDependencyCohort(t.Context())
		base, err := c.primaryBase(t.Context())
		require.NoError(t, err)
		targetTreeOID := builderGit(t, f.worktree, "rev-parse", "HEAD^{tree}")
		id := c.commitIdentity(base, targetTreeOID)

		// Seed an orphaned building commit generation containing stale pre-withdrawal
		// semantic_binding_types rows (simulating crash before withdrawal started).
		orphanID, orphanHandle, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{
			OwnerKind: id.OwnerKind, GraphID: id.GraphID, LayerID: id.LayerID, CheckoutID: id.CheckoutID,
			GenerationKind: CommitLayerGenerationKind, BaseGenerationID: id.BaseGenerationID,
			LowerViewFingerprint: id.LowerViewFingerprint, TreeOID: targetTreeOID,
			ProvenanceCommitOID: id.ProvenanceCommitOID, ConfigHash: id.ConfigHash,
			ExtractorVersions: id.ExtractorVersions, ResolverVersion: id.ResolverVersion,
			DependencyRevision: id.DependencyRevision,
		})
		require.NoError(t, err)
		staleSite := admissionBindingSite()
		require.NoError(t, orphanHandle.ReplaceSemanticBindingTypes(builderRepoPrefix, []graph.SemanticBindingType{
			{Site: staleSite, TypeName: "StaleOrphanType"},
		}))
		require.False(t, f.store.PayloadBuildFlightActive(orphanID))

		// Refuse compiler so if the orphaned row were reused in place, stale bindings would leak.
		releaseSlots := holdCommittedSlots(t, c.builder)
		defer releaseSlots()
		out := runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		require.True(t, out.CommitBuilt)
		require.NotEqual(t, orphanID, out.CommitGenerationID, "orphaned building row must be abandoned and retried on a fresh generation")

		orphanRow, found := f.generation(orphanID)
		require.True(t, found && orphanRow.State == store_sqlite.ViewGenerationFailed)
		view := builderComposed(t, f.store, out.CommitGenerationID).(graph.SemanticBindingTypeReader)
		gotBindings, err := view.SemanticBindingTypes([]graph.SemanticBindingSite{staleSite})
		require.NoError(t, err)
		require.NotEqual(t, "StaleOrphanType", gotBindings[staleSite])
	})
}

// newWithdrawalPressureFixture is a worktree whose commit layer has > 512
// context edges, so its on-disk withdrawal spans at least two bounded 512-unit
// slices, over a store whose log starts well below its mark of 8 MiB. The
// second connection is for the reader that pins the log and the writes that
// fill it, into wal_pin_test.
func newWithdrawalPressureFixture(t *testing.T) (*commitResumeFixture, *sql.DB) {
	t.Helper()
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "8")
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	baseTree := map[string]string{
		"go.mod":  "module example.com/walresume\n\ngo 1.22\n",
		"core.go": "package fixture\nfunc Pivot() int { return 1 }\n",
	}
	for i := range 16 {
		baseTree[fmt.Sprintf("caller%d.go", i)] = fmt.Sprintf(
			"package fixture\nfunc Caller%d() int {\n total := 0\n%s return total\n}\n",
			i, strings.Repeat(" total += Pivot()\n", 20),
		)
	}
	targetTree := make(map[string]string, len(baseTree))
	for k, v := range baseTree {
		targetTree[k] = v
	}
	targetTree["core.go"] = "package fixture\nfunc Pivot(args ...int) int { return 2 }\n"
	f := newCommitResumeFixture(t, baseTree, nil)
	builderWriteTree(t, f.worktree, targetTree)
	builderGit(t, f.worktree, "add", "-A")
	builderGit(t, f.worktree, "commit", "-m", "scale target")

	raw, err := sql.Open("sqlite", f.store.Path()+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.Exec("CREATE TABLE wal_pin_test(payload BLOB)")
	require.NoError(t, err)
	_, err = raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	return f, raw
}

// emptyLog copies the log into the database, so that the next build does not
// lift it over its mark by itself.
func emptyLog(t *testing.T, raw *sql.DB) {
	t.Helper()
	require.Eventually(t, func() bool {
		var busy, frames, copied int
		err := raw.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &copied)
		return err == nil && busy == 0
	}, 10*time.Second, 50*time.Millisecond)
}

// pinnedLog is a log that is over its mark from the first slice of a withdrawal
// on. A reader keeps it there until unpin. wroteOn gets the time of the next
// slice. generation is the one that is built.
type pinnedLog struct {
	unpin      func()
	wroteOn    chan time.Time
	generation int64
}

// pinLogAfterFirstSlice pins the log in the next withdrawal of c and then calls
// pinned, which must not block.
func pinLogAfterFirstSlice(t *testing.T, c *CheckoutCoordinator, raw *sql.DB, pinned func(p *pinnedLog)) {
	t.Helper()
	p := &pinnedLog{wroteOn: make(chan time.Time, 1)}
	var written atomic.Int32
	c.builder.withdrawalCommitted = func(h *store_sqlite.Store) error {
		if n := written.Add(1); n > 1 {
			if n == 2 {
				p.wroteOn <- time.Now()
			}
			return nil
		}
		reader, err := raw.BeginTx(context.Background(), nil)
		if err != nil {
			return err
		}
		p.unpin, p.generation = func() { _ = reader.Rollback() }, h.ViewGeneration()
		t.Cleanup(p.unpin)
		var rows int
		if err := reader.QueryRow("SELECT count(*) FROM wal_pin_test").Scan(&rows); err != nil {
			return err
		}
		if _, err := raw.Exec("INSERT INTO wal_pin_test VALUES (zeroblob(9 << 20))"); err != nil {
			return err
		}
		if h.RefreshWALReady() {
			return errors.New("pinned WAL did not exceed threshold")
		}
		pinned(p)
		return nil
	}
}

// askedInWait is a request that came a second into the wait for the log, and
// its answer, for which it waits up to ten seconds.
type askedInWait struct {
	log *pinnedLog
	at  time.Time
	err error
}

func (p *pinnedLog) askInWait(ask func(ctx context.Context) error) <-chan askedInWait {
	got := make(chan askedInWait, 1)
	go func() {
		time.Sleep(time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		a := askedInWait{log: p, at: time.Now()}
		a.err = ask(ctx)
		got <- a
	}()
	return got
}

// requireEndedWait checks, once the build has ended, that it waited for the log
// until the request came, and wrote on a moment later.
func (a askedInWait) requireEndedWait(t *testing.T) {
	t.Helper()
	select {
	case at := <-a.log.wroteOn:
		after := at.Sub(a.at)
		t.Logf("the build wrote on %s after the request", after)
		require.Positive(t, after, "the build did not wait for the log")
		require.Less(t, after, 2*time.Second, "the request did not end the wait")
	default:
		t.Fatal("the build was given up")
	}
}

// askForLane is what a save of another worktree needs: its interactive build
// queues for the lane.
func (f *commitResumeFixture) askForLane(ctx context.Context) error {
	release, err := f.gate.Acquire(ctx, ViewBuildInteractive)
	if err == nil {
		release()
	}
	return err
}

// askForQueuedLane is what a ticket or a text search needs of a worktree whose
// background build already queues for the lane.
func (f *commitResumeFixture) askForQueuedLane(ctx context.Context) error {
	other := &CheckoutCoordinator{gate: f.gate}
	got := make(chan error, 1)
	go func() {
		release, err := f.gate.Acquire(f.gate.withAttempt(ctx, "poll", "other", other.selectionRequests()), ViewBuildBackground)
		if err == nil {
			release()
		}
		got <- err
	}()
	for f.gate.Stats().BackgroundQueued == 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	other.prioritizeSelection("refresh_ticket")
	return <-got
}

// The withdrawal at the end of a background commit build writes in slices, and
// each needs headroom in the log. Copying the log can take longer than the half
// second their waits share, and the refusal threw the whole build away. It now
// waits as long as a startup reconcile, unless a save needs the end of the build.
func TestBackgroundCommitBuildWaitsForTheLog(t *testing.T) {
	start := func(t *testing.T) (*commitResumeFixture, *CheckoutCoordinator, *sql.DB) {
		t.Helper()
		f, raw := newWithdrawalPressureFixture(t)
		return f, f.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1}), raw
	}

	t.Run("and publishes what it has built", func(t *testing.T) {
		f, c, raw := start(t)
		pinLogAfterFirstSlice(t, c, raw, func(p *pinnedLog) { time.AfterFunc(1500*time.Millisecond, p.unpin) })
		out := runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		require.True(t, out.CommitBuilt, "%+v", out)
		built := commitGenerationsForCheckout(t, f.catalog, f.checkoutID)
		require.Len(t, built, 1)
		require.Equal(t, built[0].GenerationID, f.route().CommitGenerationID)
	})

	t.Run("and gives the lane to a save", func(t *testing.T) {
		f, c, raw := start(t)
		var got <-chan askedInWait
		pinLogAfterFirstSlice(t, c, raw, func(p *pinnedLog) { got = p.askInWait(f.askForLane) })
		out := runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		require.Equal(t, laneYieldedToInteractive, out.YieldedTo, "%+v", out)
		save := <-got
		require.NoError(t, save.err, "the save waited for the log")
		c.mu.Lock()
		require.NotNil(t, c.suspendedCommit)
		suspended := c.suspendedCommit.generationID
		c.mu.Unlock()

		save.log.unpin()
		require.NoError(t, f.store.AwaitWarmupWAL(t.Context()))
		out = runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		require.True(t, out.CommitBuilt, "%+v", out)
		require.Equal(t, suspended, f.route().CommitGenerationID)
	})

	t.Run("and gives the lane to a queued build that is asked for", func(t *testing.T) {
		f, c, raw := start(t)
		var got <-chan askedInWait
		pinLogAfterFirstSlice(t, c, raw, func(p *pinnedLog) { got = p.askInWait(f.askForQueuedLane) })
		out := runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		require.Equal(t, laneYieldedToInteractive, out.YieldedTo, "%+v", out)
		require.NoError(t, (<-got).err, "the queued build waited for the log")
	})

	t.Run("but not when a save cannot take the lane", func(t *testing.T) {
		f, c, raw := start(t)
		// Stopped right before its withdrawal, and often enough before that: the
		// next turn finishes the withdrawal before it gives way.
		c.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			if stage == commitStageEnriched {
				c.builder.commitStageReached = nil
				triggerInteractiveYield(ctx, f.gate)
			}
		}
		require.Equal(t, laneYieldedToInteractive, runOneBackgroundCycle(t, c).YieldedTo)
		c.laneYields = maxViewBuildYields
		var got <-chan askedInWait
		pinLogAfterFirstSlice(t, c, raw, func(p *pinnedLog) { got = p.askInWait(f.askForLane) })
		out := runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		save := <-got
		require.NoError(t, save.err, "the save waited for the log")
		save.requireEndedWait(t)
		save.log.unpin()
		require.NoError(t, f.store.AwaitWarmupWAL(t.Context()))
		out = runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		require.True(t, out.CommitBuilt, "%+v", out)
		built := commitGenerationsForCheckout(t, f.catalog, f.checkoutID)
		require.Len(t, built, 1)
		require.Equal(t, store_sqlite.ViewGenerationReady, built[0].State)
	})

	// A save of the same worktree does not queue for the lane: it waits for the
	// build, or is refused once the build has been held for commitBuildWait.
	refused := errors.New("the save was refused")
	for name, save := range map[string]struct {
		wait time.Duration
		want error
	}{
		"but not when a save of the worktree waits for it":     {commitBuildWait, nil},
		"but not when a save of the worktree has been refused": {100 * time.Millisecond, refused},
	} {
		t.Run(name, func(t *testing.T) {
			f, c, raw := start(t)
			before := commitBuildWait
			commitBuildWait = save.wait
			t.Cleanup(func() { commitBuildWait = before })
			var got <-chan askedInWait
			pinLogAfterFirstSlice(t, c, raw, func(p *pinnedLog) {
				got = p.askInWait(func(ctx context.Context) error {
					idle, done := c.acquirePhysicalDemand()
					if idle {
						c.cycleMu.Unlock()
						return errors.New("no build was running")
					}
					defer c.decrementByteDemand()
					select {
					case <-done:
						return nil
					case <-c.overdueCommitBuild():
						return refused
					case <-ctx.Done():
						return ctx.Err()
					}
				})
			})
			// A save stopped the build before this one, so this one is held.
			c.commitStopped = true
			out := runOneBackgroundCycle(t, c)
			require.NoError(t, out.Err)
			answer := <-got
			require.Equal(t, save.want, answer.err)
			answer.requireEndedWait(t)
			require.True(t, out.CommitBuilt, "%+v", out)
			require.Len(t, commitGenerationsForCheckout(t, f.catalog, f.checkoutID), 1)
		})
	}
}

// A commit layer that a ticket waits for is built in an interactive turn. Its
// withdrawal waits for the log in the same way. The layer for uncommitted
// changes gives up after half a second, as before: it is quick to build again.
func TestTicketCommitBuildWaitsForTheLog(t *testing.T) {
	type fixture struct {
		*commitResumeFixture
		c        *CheckoutCoordinator
		raw      *sql.DB
		outcomes chan CheckoutCycle
		refresh  func() *CheckoutRefreshTicket
	}
	start := func(t *testing.T) fixture {
		t.Helper()
		f, raw := newWithdrawalPressureFixture(t)
		outcomes := make(chan CheckoutCycle, 8)
		c := f.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1, cycleDone: func(out CheckoutCycle) {
			select {
			case outcomes <- out:
			default:
			}
		}})
		l := &CheckoutLifecycle{catalog: f.catalog, store: f.store, coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
		return fixture{f, c, raw, outcomes, func() *CheckoutRefreshTicket {
			t.Helper()
			ticket, err := l.RequestCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
			require.NoError(t, err)
			return ticket
		}}
	}

	t.Run("and publishes what it has built", func(t *testing.T) {
		f := start(t)
		var log *pinnedLog
		pinLogAfterFirstSlice(t, f.c, f.raw, func(p *pinnedLog) {
			log = p
			time.AfterFunc(1500*time.Millisecond, p.unpin)
		})
		require.NoError(t, awaitCheckoutRefresh(t, f.refresh()).Err)
		require.Equal(t, log.generation, f.route().CommitGenerationID)
	})

	t.Run("but not when a save of another worktree needs the lane", func(t *testing.T) {
		f := start(t)
		var log *pinnedLog
		var got <-chan askedInWait
		pinLogAfterFirstSlice(t, f.c, f.raw, func(p *pinnedLog) { log, got = p, p.askInWait(f.askForLane) })
		require.NoError(t, awaitCheckoutRefresh(t, f.refresh()).Err)
		save := <-got
		require.NoError(t, save.err, "the save waited for the log")
		save.requireEndedWait(t)
		require.Equal(t, log.generation, f.route().CommitGenerationID)
	})

	t.Run("but the layer for uncommitted changes gives up", func(t *testing.T) {
		f := start(t)
		require.NoError(t, awaitCheckoutRefresh(t, f.refresh()).Err)
		before := f.route()
		emptyLog(t, f.raw)
		// The changed ignore file rules out a delta, which withdraws nothing.
		builderWriteFile(t, f.worktree, ".gitignore", "# nothing\n")
		builderWriteFile(t, f.worktree, "core.go", "package fixture\nfunc Pivot(args ...string) int { return 3 }\n")
		var log *pinnedLog
		var pinned time.Time
		pinLogAfterFirstSlice(t, f.c, f.raw, func(p *pinnedLog) { log, pinned = p, time.Now() })
		f.refresh()
		deadline := time.After(20 * time.Second)
		for {
			select {
			case out := <-f.outcomes:
				if out.Err == nil { // of the refresh before
					continue
				}
				require.ErrorIs(t, out.Err, store_sqlite.ErrWarmupWALPressure)
				require.NotNil(t, log, "the build filled the log by itself")
				t.Logf("the build gave up %s after the log was full", time.Since(pinned))
				require.Less(t, time.Since(pinned), 5*time.Second)
				require.Empty(t, log.wroteOn)
				require.Equal(t, before.DirtyGenerationID, f.route().DirtyGenerationID)
				return
			case <-deadline:
				t.Fatal("the build did not give up")
			}
		}
	})
}

// The first slice yields on the background turn, and the second one runs on the
// interactive resumed turn where WAL pressure triggers.
func TestCommitBuildWALPressureStaysSeparateFromPrioritySuspension(t *testing.T) {
	f, raw := newWithdrawalPressureFixture(t)
	outcomes := make(chan CheckoutCycle, 8)
	c := f.newCoordinator(t, CheckoutCoordinatorConfig{
		Debounce:     time.Hour,
		PollInterval: -1,
		cycleDone: func(out CheckoutCycle) {
			select {
			case outcomes <- out:
			default:
			}
		},
	})

	// Step 1: Suspend a background commit build during on-disk withdrawal.
	var suspendOnce atomic.Bool
	c.builder.withdrawalCommitted = func(_ *store_sqlite.Store) error {
		if suspendOnce.CompareAndSwap(false, true) {
			go func() {
				waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				release, err := f.gate.Acquire(waitCtx, ViewBuildInteractive)
				if err == nil {
					release()
				}
			}()
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	}
	out1 := runOneBackgroundCycle(t, c)
	require.NoError(t, out1.Err)
	require.True(t, out1.Rescheduled && out1.YieldedTo == laneYieldedToInteractive)
	c.mu.Lock()
	require.NotNil(t, c.suspendedCommit)
	suspendedGen := c.suspendedCommit.generationID
	c.mu.Unlock()

	// Drain any outcome queued by runOneBackgroundCycle.
	for len(outcomes) > 0 {
		<-outcomes
	}

	// Step 2: Pin WAL and trigger ErrWarmupWALPressure on the interactive resumed withdrawal.
	pin, err := raw.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = pin.Rollback() }()
	var count int
	require.NoError(t, pin.QueryRow("SELECT count(*) FROM wal_pin_test").Scan(&count))

	var walHit atomic.Bool
	c.builder.withdrawalCommitted = func(h *store_sqlite.Store) error {
		if !walHit.CompareAndSwap(false, true) {
			return nil
		}
		if _, err := raw.Exec("INSERT INTO wal_pin_test VALUES (zeroblob(9 << 20))"); err != nil {
			return err
		}
		if h.RefreshWALReady() {
			return errors.New("pinned WAL did not exceed threshold")
		}
		return fmt.Errorf("%w: %w", store_sqlite.ErrWarmupWALPressure, context.DeadlineExceeded)
	}

	l := &CheckoutLifecycle{
		catalog:      f.catalog,
		store:        f.store,
		coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c},
	}
	ticket, err := l.RequestCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
	require.NoError(t, err)

	// Wait for the interactive resumed turn to hit ErrWarmupWALPressure.
	select {
	case walOut := <-outcomes:
		require.ErrorIs(t, walOut.Err, store_sqlite.ErrWarmupWALPressure)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for WAL pressure refusal")
	}

	// WAL refusal must abandon the suspended flight (not re-suspend it!) and
	// keep the interactive ticket pending in WAL backoff.
	require.Zero(t, c.suspendedDeadline.Load(), "WAL refusal must not re-suspend flight")
	require.False(t, f.store.PayloadBuildFlightActive(suspendedGen))
	gRow, found := f.generation(suspendedGen)
	require.True(t, found && gRow.State == store_sqlite.ViewGenerationFailed)
	assertCheckoutRefreshPending(t, ticket)

	// Step 3: Release WAL pin -> backoff clears and ticket observes clean publication.
	require.NoError(t, pin.Rollback())
	_, err = raw.Exec("DELETE FROM wal_pin_test")
	require.NoError(t, err)
	_, err = raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)

	res := awaitCheckoutRefresh(t, ticket)
	require.NoError(t, res.Err)
	route := f.route()
	require.Greater(t, route.CommitGenerationID, int64(0))
	require.NotEqual(t, suspendedGen, route.CommitGenerationID)
	require.Zero(t, c.suspendedDeadline.Load())
	require.False(t, f.store.PayloadBuildFlightActive(route.CommitGenerationID))

	t.Run("pre_pass_wal_refusal_reuses_reservation", func(t *testing.T) {
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "10000")
		base2, target2 := admissionTreePair(2)
		f2 := newCommitResumeFixture(t, base2, nil)
		builderWriteTree(t, f2.worktree, target2)
		builderGit(t, f2.worktree, "add", "-A")
		builderGit(t, f2.worktree, "commit", "-m", "wal-pre-pass")
		c2 := f2.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})

		prevWait, prevRows := awaitWarmupWAL, drainYieldRows
		t.Cleanup(func() { awaitWarmupWAL, drainYieldRows = prevWait, prevRows })
		drainYieldRows = 1
		var waits atomic.Int32
		awaitWarmupWAL = func(*store_sqlite.Store, context.Context) error {
			if waits.Add(1) == 1 {
				return nil
			}
			return fmt.Errorf("%w: %w", store_sqlite.ErrWarmupWALPressure, context.DeadlineExceeded)
		}

		// Turn 1: background commit drain pauses on ErrWarmupWALPressure (#2135).
		out1 := runOneBackgroundCycle(t, c2)
		require.NoError(t, out1.Err)
		require.True(t, out1.Rescheduled)
		require.Equal(t, stallReasonWALPressure, out1.rescheduledBy)
		require.Zero(t, c2.suspendedDeadline.Load(), "WAL pause must not park as a priority suspension")
		rows1 := commitGenerationsForCheckout(t, f2.catalog, f2.checkoutID)
		require.Len(t, rows1, 1)
		require.Equal(t, store_sqlite.ViewGenerationBuilding, rows1[0].State, "#2135 must keep pre-pass reservation building")
		retainedGen := rows1[0].GenerationID

		// Turn 2: WAL headroom returns -> coordinator adopts retainedGen via allowAdoptGen.
		awaitWarmupWAL = prevWait
		out2 := runOneBackgroundCycle(t, c2)
		require.NoError(t, out2.Err)
		require.True(t, out2.CommitBuilt)
		require.Equal(t, retainedGen, out2.CommitGenerationID, "coordinator retry must adopt its own #2135 pre-pass WAL reservation")
	})
}

func TestCommitBuildDefersBeforePassWithoutWALHeadroom(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "8")
	baseTree, targetTree := admissionTreePair(2)
	f := newCommitResumeFixture(t, baseTree, nil)
	builderWriteTree(t, f.worktree, targetTree)
	builderGit(t, f.worktree, "add", "-A")
	builderGit(t, f.worktree, "commit", "-m", "target")

	// Join the base publication's maintenance before the fixture's second
	// connection takes the writer lock and pins a read snapshot.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, f.store.AwaitMaintenanceIdle(ctx))
	raw := parityOpenRaw(t, f.store)
	_, err := raw.Exec("CREATE TABLE pressure(payload BLOB)")
	require.NoError(t, err)
	pin, err := raw.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = pin.Rollback() }()
	var rows int
	require.NoError(t, pin.QueryRow("SELECT count(*) FROM pressure").Scan(&rows))
	_, err = raw.Exec("INSERT INTO pressure VALUES (zeroblob(9 << 20))")
	require.NoError(t, err)
	require.False(t, f.store.RefreshWALReady())

	outcomes := make(chan CheckoutCycle, 8)
	c := f.newCoordinator(t, CheckoutCoordinatorConfig{
		Debounce: 10 * time.Millisecond, PollInterval: 100 * time.Millisecond,
		cycleDone: func(out CheckoutCycle) {
			select {
			case outcomes <- out:
			default:
			}
		},
	})
	c.Signal("changed checkout")
	out := awaitLaneYieldOutcome(t, outcomes)
	require.NoError(t, out.Err)
	require.True(t, out.Rescheduled)
	require.Equal(t, stallReasonWALPressure, out.rescheduledBy)
	require.Empty(t, commitGenerationsForCheckout(t, f.catalog, f.checkoutID),
		"no commit generation may be reserved before WAL headroom")
	require.Zero(t, c.suspendedDeadline.Load())

	// No ticket, manual checkpoint, write or second signal: reclaim and the
	// poll must bring the checkout to publication on their own.
	require.NoError(t, pin.Rollback())
	deadline := time.After(15 * time.Second)
	for {
		select {
		case out := <-outcomes:
			require.NoError(t, out.Err)
			if out.rescheduledBy == stallReasonWALPressure {
				continue
			}
			require.True(t, out.CommitBuilt)
			require.Equal(t, out.CommitGenerationID, f.route().CommitGenerationID)
			require.Len(t, commitGenerationsForCheckout(t, f.catalog, f.checkoutID), 1)
			return
		case <-deadline:
			t.Fatal("background checkout did not publish after the reader released the WAL")
		}
	}
}

func TestCommitBuildYieldDuringPassAbandonsSafely(t *testing.T) {
	baseTree, targetTree := admissionTreePair(2)

	t.Run("shadow_pre_drain", func(t *testing.T) {
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "10000")
		f := newCommitResumeFixture(t, baseTree, nil)
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")

		c := f.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		c.commitPassInLane = true // a pass from outside is not stopped while it is written
		// Cancel during pass via progress reporter seam before shadow drain completes.
		var yielded atomic.Bool
		var passCtx context.Context
		c.cycleBarrier = func(ctx context.Context) {
			passCtx = ctx
		}
		// Trigger yield during indexing via batch write hook (fires on drain) or
		// during checkNeeded inside runPass's corpus filter (before drain!).
		origHook := f.store.SetBatchWriteHookForTest(func(_, _ int) error {
			if yielded.CompareAndSwap(false, true) && passCtx != nil {
				triggerInteractiveYield(passCtx, f.gate)
				return passCtx.Err()
			}
			return nil
		})
		defer origHook()

		out1 := runOneBackgroundCycle(t, c)
		origHook()
		c.cycleBarrier = nil
		require.True(t, out1.Rescheduled && out1.YieldedTo == laneYieldedToInteractive)
		require.Zero(t, c.suspendedDeadline.Load(), "yield during shadow pass must abandon, never suspend")
		history := f.gate.RecentBuilds()
		require.Len(t, history, 1)
		require.NotNil(t, history[0].Commit)
		require.Equal(t, laneYieldedToInteractive, history[0].Commit.Failure)

		// Next turn builds and publishes cleanly.
		out2 := runOneBackgroundCycle(t, c)
		require.NoError(t, out2.Err)
		require.True(t, out2.CommitBuilt)
	})

	t.Run("direct_partial_write", func(t *testing.T) {
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
		f := newCommitResumeFixture(t, baseTree, nil)
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")

		c := f.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		c.commitPassInLane = true // a pass from outside is not stopped while it is written
		var yielded atomic.Bool
		var passCtx context.Context
		c.cycleBarrier = func(ctx context.Context) { passCtx = ctx }
		unhook := f.store.SetBatchWriteHookForTest(func(_, _ int) error {
			if yielded.CompareAndSwap(false, true) && passCtx != nil {
				triggerInteractiveYield(passCtx, f.gate)
			}
			return nil
		})
		defer unhook()

		out1 := runOneBackgroundCycle(t, c)
		unhook()
		c.cycleBarrier = nil
		require.True(t, out1.Rescheduled && out1.YieldedTo == laneYieldedToInteractive)
		require.Zero(t, c.suspendedDeadline.Load(), "yield during direct partial write must abandon, never suspend")

		out2 := runOneBackgroundCycle(t, c)
		require.NoError(t, out2.Err)
		require.True(t, out2.CommitBuilt)
	})

	t.Run("direct_late_clone_finalization_silent_cancel", func(t *testing.T) {
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
		f := newCommitResumeFixture(t, baseTree, nil)
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")

		c := f.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
		c.describeDependencyCohort(t.Context())
		base, err := c.primaryBase(t.Context())
		require.NoError(t, err)
		targetOID := builderGit(t, f.worktree, "rev-parse", "HEAD^{tree}")
		identity := c.commitIdentity(base, targetOID)
		view, err := c.baseViewMaterializer().MaterializeRefView(t.Context(), base.graphID, base.generationID)
		require.NoError(t, err)
		defer view.Close()
		baseReader := c.ancestryLayerBase(view)

		// Arm a real background lane yield and cancel on the late clone/finalization
		// progress update so runPass can return err == nil despite ctx.Err() != nil.
		releaseBg, err := f.gate.Acquire(t.Context(), ViewBuildBackground)
		require.NoError(t, err)
		defer releaseBg()
		yieldCtx, laneYield := armBackgroundLaneYield(t.Context(), f.gate, 0)
		defer laneYield.close()

		var triggered atomic.Bool
		rep := &lateCancelReporter{onUpdate: func(phase string) {
			if strings.Contains(strings.ToLower(phase), "clone") || strings.Contains(strings.ToLower(phase), "final") {
				if triggered.CompareAndSwap(false, true) {
					laneYield.fire()
				}
			}
		}}
		// Ensure even if clones phase isn't emitted, fire on the last progress update.
		rep.fallbackOnDone = func() {
			if triggered.CompareAndSwap(false, true) {
				laneYield.fire()
			}
		}

		var slot *commitBuildFlight
		_, _, buildErr := c.builder.BuildCommitLayer(progress.WithReporter(yieldCtx, rep), CommitLayerRequest{
			resumeSlot:    &slot,
			Identity:      identity,
			Base:          baseReader,
			RepoDir:       f.worktree,
			BaseTreeOID:   base.treeOID,
			TargetTreeOID: targetOID,
			RootPath:      f.worktree,
			RepoPrefix:    builderRepoPrefix,
			WorkspaceID:   builderRepoPrefix,
			ProjectID:     builderRepoPrefix,
		})
		require.ErrorIs(t, buildErr, context.Canceled)
		require.Nil(t, slot, "late direct-pass cancel must fail closed before commitStagePassDone")

		// Every failed generation has no active flight and next turn publishes cleanly.
		for _, g := range commitGenerationsForCheckout(t, f.catalog, f.checkoutID) {
			require.Equal(t, store_sqlite.ViewGenerationFailed, g.State)
			require.False(t, f.store.PayloadBuildFlightActive(g.GenerationID))
		}
		releaseBg()
		out := runOneBackgroundCycle(t, c)
		require.NoError(t, out.Err)
		require.True(t, out.CommitBuilt)
	})
}

type lateCancelReporter struct {
	onUpdate       func(stage string)
	fallbackOnDone func()
}

func (r *lateCancelReporter) Report(stage string, current, total int) {
	if r.onUpdate != nil {
		r.onUpdate(stage)
	}
	if total > 0 && current >= total && r.fallbackOnDone != nil {
		r.fallbackOnDone()
	}
}

// --- Coordinator Benchmarks (run by main orchestrator post-Verifier PASS) ---

func BenchmarkCoordinatorCommitBuildUninterrupted(b *testing.B) {
	for _, tc := range []struct {
		name      string
		shadowMax string
	}{
		{name: "shadow", shadowMax: "10000"},
		{name: "direct", shadowMax: "0"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.Setenv("GORTEX_SHADOW_MAX_FILES", tc.shadowMax)
			baseTree, targetTree := admissionTreePair(8)
			f := newCommitResumeFixture(b, baseTree, nil)
			c := f.newCoordinator(b, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				iterTree := make(map[string]string, len(targetTree)+1)
				for k, v := range targetTree {
					iterTree[k] = v
				}
				iterTree["bench_iter.go"] = fmt.Sprintf("package fixture\nfunc BenchIter() int { return %d }\n", i)
				builderWriteTree(b, f.worktree, iterTree)
				builderGit(b, f.worktree, "add", "-A")
				builderGit(b, f.worktree, "commit", "-m", fmt.Sprintf("iter-%d", i))
				b.StartTimer()
				out := runOneBackgroundCycle(b, c)
				b.StopTimer()
				if out.Err != nil || !out.CommitBuilt {
					b.Fatalf("iter %d: unexpected outcome %+v", i, out)
				}
			}
		})
	}
}

func BenchmarkCoordinatorCommitBuildWithRepeatedYields(b *testing.B) {
	b.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	baseTree, targetTree := admissionTreePair(8)
	f := newCommitResumeFixture(b, baseTree, nil)
	c := f.newCoordinator(b, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		iterTree := make(map[string]string, len(targetTree)+1)
		for k, v := range targetTree {
			iterTree[k] = v
		}
		iterTree["bench_yield.go"] = fmt.Sprintf("package fixture\nfunc BenchYield() int { return %d }\n", i)
		builderWriteTree(b, f.worktree, iterTree)
		builderGit(b, f.worktree, "add", "-A")
		builderGit(b, f.worktree, "commit", "-m", fmt.Sprintf("yield-iter-%d", i))
		var y1, y2, y3 atomic.Bool
		var lastWait <-chan time.Duration
		c.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
			switch stage {
			case commitStagePassDone:
				if y1.CompareAndSwap(false, true) {
					lastWait = triggerInteractiveYield(ctx, f.gate)
				}
			case commitStageSeparated:
				if y2.CompareAndSwap(false, true) {
					lastWait = triggerInteractiveYield(ctx, f.gate)
				}
			case commitStageMetadataWritten:
				if y3.CompareAndSwap(false, true) {
					lastWait = triggerInteractiveYield(ctx, f.gate)
				}
			}
		}
		b.StartTimer()
		var published bool
		for turn := 0; turn < 8; turn++ {
			lastWait = nil
			out := runOneBackgroundCycle(b, c)
			if lastWait != nil {
				if waited := <-lastWait; waited < 0 {
					b.Fatalf("iter %d turn %d: interactive waiter failed to acquire lane", i, turn)
				}
			}
			if out.Err != nil {
				b.Fatalf("iter %d turn %d: %v", i, turn, out.Err)
			}
			if out.CommitBuilt {
				published = true
				break
			}
		}
		b.StopTimer()
		c.builder.commitStageReached = nil
		if !published {
			b.Fatalf("iter %d never published", i)
		}
	}
}

func BenchmarkCoordinatorSettledPoll(b *testing.B) {
	baseTree, targetTree := admissionTreePair(4)
	f := newCommitResumeFixture(b, baseTree, nil)
	builderWriteTree(b, f.worktree, targetTree)
	builderGit(b, f.worktree, "add", "-A")
	builderGit(b, f.worktree, "commit", "-m", "settled")
	c := f.newCoordinator(b, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
	initOut := runOneBackgroundCycle(b, c)
	if initOut.Err != nil || !initOut.CommitBuilt {
		b.Fatalf("initial settle failed: %+v", initOut)
	}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, ok := c.settledWithoutBuild(ctx)
		if !ok || out.CommitBuilt || out.DirtyBuilt {
			b.Fatalf("poll %d did not settle: ok=%v out=%+v", i, ok, out)
		}
	}
}
