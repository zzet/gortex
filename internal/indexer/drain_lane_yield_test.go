//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
)

// An edit-driven (interactive) build that starts waiting for the lane while
// a background cycle is in the middle of a long durable drain gets the lane
// within the bound: the drain stops at its next sub-batch boundary, the
// background build fails with the cancellation and publishes nothing.
func TestBackgroundDrainGivesTheLaneToAnEditWithinTheBound(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	b.WriteString("package big\n\n")
	for i := range 60 {
		fmt.Fprintf(&b, "func F%d(x int) int {\n\treturn G%d(x) + %d\n}\n\nfunc G%d(x int) int {\n\treturn x * %d\n}\n\n", i, i, i, i, i)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/big\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.go"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	store := builderOpenStore(t, "drain-yield")

	gate := NewViewBuildGate()
	gate.Open()
	releaseBackground, err := gate.Acquire(context.Background(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	ctx, yield := armBackgroundLaneYield(context.Background(), gate, 0)
	if yield == nil {
		t.Fatal("no yield armed for the background holder")
	}

	var (
		mu      sync.Mutex
		subs    int
		granted = make(chan struct{}, 1)
	)
	prevRows, prevHook := drainYieldRows, drainSubBatchHook
	drainYieldRows = 2
	drainSubBatchHook = func() {
		mu.Lock()
		subs++
		first := subs == 1
		mu.Unlock()
		if first {
			// The edit arrives while the drain is flushing.
			go func() {
				release, err := gate.Acquire(context.Background(), ViewBuildInteractive)
				if err != nil {
					t.Error(err)
					return
				}
				granted <- struct{}{}
				release()
			}()
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				t.Error("background drain did not yield to the waiting edit")
			}
		}
	}
	t.Cleanup(func() { drainYieldRows, drainSubBatchHook = prevRows, prevHook })

	idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix(builderRepoPrefix)
	_, indexErr := idx.IndexCtx(ctx, dir)
	idx.Close()
	yield.close()
	releaseBackground()

	select {
	case <-granted:
	case <-time.After(time.Minute):
		t.Fatal("the edit never got the lane")
	}
	mu.Lock()
	drained := subs
	mu.Unlock()
	if drained != 1 {
		t.Fatalf("drain ran %d sub-batches after yielding, want exactly one", drained)
	}
	if !yield.Yielded() || indexErr == nil || !errors.Is(indexErr, context.Canceled) {
		t.Fatalf("the background build did not stop for the lane: yielded=%v err=%v", yield.Yielded(), indexErr)
	}
}

func TestBackgroundDrainWALRefusalKeepsReservationForRetry(t *testing.T) {
	builder, fixture, _ := privateDedicatedBuilderFixture(t)
	ctx := t.Context()
	target, err := source.NewGitTreeSource(ctx, fixture.RootPath, fixture.Identity.TreeOID)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	req := BuildRequest{
		Identity: fixture.Identity, Base: graph.New(), Target: target,
		Changes:  []LayerPathChange{{Path: "base.go", Kind: LayerPathAdded}},
		RootPath: fixture.RootPath, RepoPrefix: fixture.RepoPrefix,
		WorkspaceID: fixture.WorkspaceID, ProjectID: fixture.ProjectID,
	}
	// Checkout cycles name a layer; unnamed builds are never adopted.
	req.Identity.LayerID = commitLayerID(fixture.Identity.CheckoutID)
	previousWait, previousRows := awaitWarmupWAL, drainYieldRows
	t.Cleanup(func() { awaitWarmupWAL, drainYieldRows = previousWait, previousRows })
	drainYieldRows = 1
	waits := 0
	awaitWarmupWAL = func(*store_sqlite.Store, context.Context) error {
		waits++
		if waits == 1 {
			return nil // persist one slice before refusing the next
		}
		return fmt.Errorf("%w: %w", store_sqlite.ErrWarmupWALPressure, context.DeadlineExceeded)
	}
	gate := NewViewBuildGate()
	gate.Open()
	build := func() (int64, error) {
		release, err := gate.Acquire(ctx, ViewBuildBackground)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		attempt, yield := armBackgroundLaneYield(ctx, gate, 0)
		defer yield.close()
		id, _, err := builder.Build(attempt, req)
		return id, err
	}
	id, err := build()
	if id <= 0 || !errors.Is(err, store_sqlite.ErrWarmupWALPressure) || strings.Contains(err.Error(), "persist bulk graph batch") {
		t.Fatalf("background drain did not stop cooperatively: generation=%d error=%v", id, err)
	}
	row, found, err := builder.Store.Catalog().GetViewGeneration(ctx, id)
	if err != nil || !found || row.State != store_sqlite.ViewGenerationBuilding {
		t.Fatalf("reservation not retained: %+v, %v", row, err)
	}

	awaitWarmupWAL = previousWait
	retryID, err := build()
	if err != nil || retryID != id {
		t.Fatalf("retry did not adopt the same generation: first=%d retry=%d error=%v", id, retryID, err)
	}
	row, found, err = builder.Store.Catalog().GetViewGeneration(ctx, retryID)
	if err != nil || !found || !servableGeneration(row.State) {
		t.Fatalf("retry did not publish: %+v, %v", row, err)
	}
}
