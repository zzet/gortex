//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/gitstate"
)

func TestCheckoutPhysicalBatchCompletesAfterSingleFileRider(t *testing.T) {
	ctx := t.Context()
	f, c, l := newCheckoutMutationFixture(t)
	batch, proof := beginTestPhysicalBatch(t, f, l)
	if err := batch.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc PublishedBatch() {}\n")
	path := filepath.Join(f.worktree, "helper.go")
	ticket, err := batch.EnqueueBatchRefresh(ctx, []CheckoutBatchFile{{Path: path, SHA256: checkoutBatchHash(t, path)}})
	if err != nil {
		t.Fatal(err)
	}
	batch.Close()
	// Only the batch is owed. The single-file rider therefore follows it in
	// the completion sample regardless of the waiters' map iteration order.
	through := c.checkoutRefreshHighWater()
	single, err := l.BeginCheckoutPhysicalMutation(ctx, f.checkoutID, f.worktree, proof.Incarnation)
	if err != nil {
		t.Fatal(err)
	}
	defer single.Close()
	if err := single.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "extra.go", "package fixture\n\nfunc PublishedSingle() {}\n")
	// Change only the physical witness when the single-file ticket releases
	// its writer. A batch that validated before this completion would succeed.
	c.announceWrite = func() func() {
		return func() { replacePhysicalBatchMarker(t, filepath.Join(proof.GitDir, "commondir")) }
	}
	rider, err := single.EnqueueRefresh(ctx, filepath.Join(f.worktree, "extra.go"))
	c.announceWrite = nil
	if err != nil {
		t.Fatal(err)
	}
	single.Close()
	out := c.reconcile(ctx)
	c.completeCheckoutRefreshTickets(ctx, through, out)
	select {
	case got := <-rider.Ticket.Done:
		if got.Err != nil || !got.Reindexed || got.AppliedGeneration != uint64(out.DirtyGenerationID) {
			t.Fatalf("single-file rider: %+v, cycle=%+v", got, out)
		}
	default:
		t.Fatalf("single-file rider still pending: %+v", out)
	}
	select {
	case got := <-ticket.Ticket.Done:
		if got.Reindexed || !errors.Is(got.Err, ErrCheckoutRefreshSuperseded) || !errors.Is(got.Err, ErrPhysicalBatchConflict) {
			t.Fatalf("batch did not fence after the rider completed: %+v", got)
		}
	default:
		t.Fatalf("physical batch still pending: %+v", out)
	}
	requirePhysicalBatchReleased(t, c)
}

func TestCheckoutPhysicalBatchTicketOwnsWitnessAndRespectsSampleCutoff(t *testing.T) {
	t.Setenv("GIT_DEFAULT_REF_FORMAT", "files")
	ctx := t.Context()
	f, c, l := newCheckoutMutationFixture(t)
	m, _ := beginTestPhysicalBatch(t, f, l)
	if err := m.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc SnapshotBatch() {}\n")
	path := filepath.Join(f.worktree, "helper.go")
	m.physicalBatch.head = gitstate.HeadEvidence{}
	m.physicalBatch.byValue = true
	ticket, err := m.EnqueueBatchRefresh(ctx, []CheckoutBatchFile{{Path: path, SHA256: checkoutBatchHash(t, path)}})
	if err != nil {
		t.Fatal(err)
	}
	// Drop the live lease's shortcut. Its already queued ticket must still
	// prove HEAD by value, without falling back to new Git processes.
	m.mu.Lock()
	m.physicalBatch.byValue = false
	m.mu.Unlock()
	m.Close()
	through := c.checkoutRefreshHighWater()
	out := c.reconcile(ctx)
	sample, started, err := c.sampler.SampleSinceStarted(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	late, err := l.RequestBoundCheckoutRefresh(ctx, f.checkoutID, f.worktree)
	if err != nil {
		t.Fatal(err)
	}
	c.refreshSample = func(context.Context, time.Time) (gitstate.DirtySnapshot, time.Time, error) {
		return sample, started, nil
	}
	var spawns atomic.Int64
	c.completeCheckoutRefreshTickets(gitcmd.WithSpawnCounter(ctx, &spawns), through, out)
	c.refreshSample = nil
	select {
	case got := <-ticket.Ticket.Done:
		if got.Err != nil || !got.Reindexed || got.AppliedGeneration != uint64(out.DirtyGenerationID) || spawns.Load() != 0 {
			t.Fatalf("batch witness lost: %+v, Git spawns=%d", got, spawns.Load())
		}
	default:
		t.Fatalf("physical batch still pending: %+v", out)
	}
	select {
	case got := <-late.Ticket.Done:
		t.Fatalf("late rider inherited an earlier sample: %+v", got)
	default:
	}
	through = c.checkoutRefreshHighWater()
	c.completeCheckoutRefreshTickets(ctx, through, c.reconcile(ctx))
	select {
	case got := <-late.Ticket.Done:
		if got.Err != nil || !got.Reindexed {
			t.Fatalf("next cycle failed to serve late rider: %+v", got)
		}
	default:
		t.Fatal("late rider still pending after the next cycle")
	}
	requirePhysicalBatchReleased(t, c)
}
