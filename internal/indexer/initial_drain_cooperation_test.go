//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestInitialClaimedDrainDoesNotWaitForItsCheckoutTicket(t *testing.T) {
	builder, request, claim := privateClaimedDedicatedFixture(t)
	// A checkout keeps this announcement while waiting for its committed
	// base. No actual writer is queued and no ordinary mutation is announced.
	release := builder.Store.AnnounceCheckoutRefresh()
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	previousRows := drainYieldRows
	drainYieldRows = 1
	defer func() { drainYieldRows = previousRows }()
	core, _ := observer.New(zap.InfoLevel)
	var deadline *time.Timer
	builder.Logger = zap.New(core, zap.Hooks(func(e zapcore.Entry) error {
		if e.Message == "indexer: drain start (shadow → disk)" {
			// Start the guard at the drain, excluding Git/source preparation.
			// With one row per slice the old self-demand wait exhausts this
			// deadline; writing this tiny fixture takes only a few milliseconds.
			deadline = time.AfterFunc(3*time.Second, cancel)
		}
		return nil
	}))
	id, _, err := builder.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{
		Claim: claim, RootPath: request.RootPath, WorkspaceID: request.WorkspaceID, ProjectID: request.ProjectID,
		PrePublish: func(ctx context.Context, _ int64) error {
			// Observe the callback the real builder installed, rather than
			// testing a separately injected predicate. Always-false must not
			// satisfy the checkout-only regression while dropping writer priority.
			wanted := initialDrainDemand(ctx)
			if wanted == nil || wanted() {
				return fmt.Errorf("initial drain did not preserve checkout-only demand semantics")
			}
			releaseOrdinary := builder.Store.AnnounceWrite()
			defer releaseOrdinary()
			if !wanted() {
				return fmt.Errorf("initial drain ignored an ordinary announced write")
			}
			releaseOrdinary()
			if wanted() {
				return fmt.Errorf("initial drain retained released ordinary write demand")
			}
			return nil
		},
	})
	if deadline == nil {
		t.Fatal("fixture did not exercise an initial reparse drain")
	}
	deadline.Stop()
	if err != nil {
		t.Fatalf("checkout ticket prevented its prerequisite base from publishing: %v", err)
	}
	if !builder.Store.WriteWanted() {
		t.Fatal("base build consumed the checkout's global demand announcement")
	}
	row, found, err := builder.Store.Catalog().GetViewGeneration(t.Context(), id)
	if err != nil || !found || !servableGeneration(row.State) {
		t.Fatalf("initial base not ready: %+v, %v", row, err)
	}
}

func TestInitialClaimedDrainPublishesAfterWALRefusal(t *testing.T) {
	builder, request, claim := privateClaimedDedicatedFixture(t)
	releaseTicket := builder.Store.AnnounceCheckoutRefresh()
	defer releaseTicket()
	previousWait, previousRows := awaitWarmupWAL, drainYieldRows
	t.Cleanup(func() { awaitWarmupWAL, drainYieldRows = previousWait, previousRows })
	drainYieldRows = 1
	waits := 0
	awaitWarmupWAL = func(*store_sqlite.Store, context.Context) error {
		waits++
		return fmt.Errorf("%w: %w", store_sqlite.ErrWarmupWALPressure, context.DeadlineExceeded)
	}

	id, _, err := builder.BuildClaimedDedicatedBase(t.Context(), ClaimedDedicatedBaseRequest{
		Claim: claim, RootPath: request.RootPath, WorkspaceID: request.WorkspaceID, ProjectID: request.ProjectID,
	})
	if err != nil || id != claim.GenerationID {
		t.Fatalf("WAL pressure prevented publishing the prerequisite: generation=%d error=%v", id, err)
	}
	row, found, err := builder.Store.Catalog().GetViewGeneration(t.Context(), id)
	if err != nil || !found || !servableGeneration(row.State) || !builder.Store.WriteWanted() {
		t.Fatalf("prerequisite not ready for its waiting ticket: %+v, %v", row, err)
	}
	if waits != 1 {
		t.Fatalf("waits = %d, want one bounded wait for the entire drain", waits)
	}
}

type initialDrainRecordingStore struct {
	*graph.Graph
	batches []int
	ids     []string
	before  func()
}

func (s *initialDrainRecordingStore) AddBatch(nodes []*graph.Node, edges []*graph.Edge) {
	if s.before != nil {
		s.before()
	}
	s.batches = append(s.batches, len(nodes)+len(edges))
	for _, node := range nodes {
		s.ids = append(s.ids, node.ID)
	}
	for _, edge := range edges {
		s.ids = append(s.ids, edge.To)
	}
	s.Graph.AddBatch(nodes, edges)
}

func TestInitialDrainContinuesWhenInteractiveDemandClears(t *testing.T) {
	var demand atomic.Bool
	demand.Store(true)
	observed, cleared := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var checks int
	ctx := withInitialDrainCooperation(t.Context(), func() bool {
		once.Do(func() { close(observed) })
		checks++
		if checks == 1 {
			return true
		}
		<-cleared
		return demand.Load()
	})
	go func() {
		<-observed
		demand.Store(false)
		close(cleared)
	}()
	target := &initialDrainRecordingStore{Graph: graph.New(), before: func() {
		if demand.Load() {
			t.Error("drain wrote before the interactive writer cleared its demand")
		}
	}}
	if err := drainAddBatch(ctx, target, []*graph.Node{{ID: "payload"}}, nil); err != nil {
		t.Fatal(err)
	}
	<-cleared
	if !slices.Equal(target.batches, []int{1}) || target.GetNode("payload") == nil {
		t.Fatalf("cleared demand lost the payload: batches=%v", target.batches)
	}
}

func TestInitialDrainMakesBoundedProgressWithContinuousDemandAndPreservesPayload(t *testing.T) {
	nodes := make([]*graph.Node, 2049)
	edges := make([]*graph.Edge, 1025)
	var wantIDs []string
	for i := range nodes {
		nodes[i] = &graph.Node{ID: fmt.Sprintf("repo/file.go::N%04d", i), Kind: graph.KindFunction,
			FilePath: "repo/file.go", Meta: map[string]interface{}{"signature": fmt.Sprintf("N%d()", i)}}
		wantIDs = append(wantIDs, nodes[i].ID)
	}
	for i := range edges {
		edges[i] = &graph.Edge{From: nodes[0].ID, To: nodes[i+1].ID, Kind: graph.EdgeCalls, FilePath: "repo/file.go"}
		wantIDs = append(wantIDs, edges[i].To)
	}
	var checks int
	ctx := withInitialDrainCooperation(t.Context(), func() bool { checks++; return true })
	target := &initialDrainRecordingStore{Graph: graph.New()}
	// Demand never clears. The helper must return because each stand-down is
	// bounded, not because a test clears demand or cancels the build.
	if err := drainAddBatch(ctx, target, nodes, edges); err != nil {
		t.Fatal(err)
	}
	if checks < len(target.batches) || !slices.Equal(target.batches, []int{1024, 1024, 1, 1024, 1}) ||
		!slices.Equal(target.ids, wantIDs) {
		t.Fatalf("continuous demand changed slices or order: checks=%d batches=%v", checks, target.batches)
	}
	baseline := graph.New()
	baseline.AddBatch(nodes, edges)
	for _, node := range nodes {
		if !reflect.DeepEqual(target.GetNode(node.ID), baseline.GetNode(node.ID)) {
			t.Fatalf("slice changed node %s", node.ID)
		}
	}
	gotEdges, wantEdges := target.GetOutEdges(nodes[0].ID), baseline.GetOutEdges(nodes[0].ID)
	byTarget := func(a, b *graph.Edge) int { return strings.Compare(a.To, b.To) }
	slices.SortFunc(gotEdges, byTarget)
	slices.SortFunc(wantEdges, byTarget)
	if !reflect.DeepEqual(gotEdges, wantEdges) {
		t.Fatal("slice changed edge payload")
	}
	ordinary := &initialDrainRecordingStore{Graph: graph.New()}
	if err := drainAddBatch(t.Context(), ordinary, nodes, edges); err != nil ||
		!slices.Equal(ordinary.batches, []int{len(nodes) + len(edges)}) {
		t.Fatalf("ordinary drain changed: batches=%v err=%v", ordinary.batches, err)
	}
}

func TestInitialDrainCancellationStopsBeforeAnotherWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = withInitialDrainCooperation(ctx, func() bool { cancel(); return true })
	target := &initialDrainRecordingStore{Graph: graph.New()}
	err := drainAddBatch(ctx, target, []*graph.Node{{ID: "unwritten"}}, nil)
	if !errors.Is(err, context.Canceled) || len(target.batches) != 0 {
		t.Fatalf("canceled demand wait wrote payload: batches=%v err=%v", target.batches, err)
	}
}

func TestInitialClaimedDrainCancellationDoesNotPublish(t *testing.T) {
	builder, request, claim := privateClaimedDedicatedFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	previous := drainSubBatchHook
	defer func() { drainSubBatchHook = previous }()
	var slices int
	// This small committed fixture drains one node slice and one edge slice.
	// Cancel on its last edge slice to exercise the post-drain success guard.
	drainSubBatchHook = func() {
		slices++
		if slices == 2 {
			cancel()
		}
	}
	_, _, err := builder.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{
		Claim: claim, RootPath: request.RootPath, WorkspaceID: request.WorkspaceID, ProjectID: request.ProjectID,
	})
	if slices != 2 || !errors.Is(err, context.Canceled) {
		t.Fatalf("initial drain did not stop: slices=%d err=%v", slices, err)
	}
	_, present, stateErr := builder.Store.AtGeneration(claim.GenerationID).GetRepoIndexState(request.RepoPrefix)
	if stateErr != nil || present {
		t.Fatalf("canceled final slice recorded successful index provenance: present=%t err=%v", present, stateErr)
	}
	row, found, err := builder.Store.Catalog().GetViewGeneration(t.Context(), claim.GenerationID)
	if err != nil || !found || row.State != store_sqlite.ViewGenerationBuilding {
		t.Fatalf("canceled initial reservation was published or lost: row=%+v found=%t err=%v", row, found, err)
	}
	if _, err := builder.Store.Catalog().AdoptDedicatedBaseGeneration(t.Context(),
		store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: claim}); err == nil {
		t.Fatal("canceled initial generation was adoptable")
	}
}
