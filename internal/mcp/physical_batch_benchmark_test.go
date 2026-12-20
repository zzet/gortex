//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

// BenchmarkPublicPhysicalBatchCommit includes tool dispatch, admission and
// the durable ACK. Hold the build gate until after the response in both cases.
func BenchmarkPublicPhysicalBatchCommit(b *testing.B) {
	for _, route := range []string{"cold", "active"} {
		for _, shape := range batchBenchCommits {
			b.Run(route+"/"+shape.name, func(b *testing.B) {
				runBatchBench(b, func(t *batchBench) {
					f := newBatchBenchFixture(t, shape, false)
					f.openGraph = freezePhysicalBatchRoute(t, f.realCheckoutMutationFixture, route)
					defer f.openGraph()
					var events physicalBenchEvents
					if t.instrument {
						f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: events.observe}
					}
					payload := f.public(t, false, "committed", "committed")
					require.Equal(t, "pending", payload["graph_status"])
					if t.instrument {
						events.check(t, shape.files, 0, 0, shape.kib*1024)
					}
					_, proof, found, err := readBatchJournal(f.id)
					require.NoError(t, err)
					require.True(t, found)
					require.NotNil(t, proof, "default public request used routed admission")
					f.checkCommit(t, route == "active")
					f.checkFiles(t, shape.files, shape.files)
				})
			})
		}
	}
}

func BenchmarkPhysicalBatchCommit(b *testing.B) {
	shapes := append(batchBenchCommits, batchBenchShape{"1x4KiB_10hunks", 1, 4, 10, false})
	for _, route := range []string{"cold", "active"} {
		for _, shape := range shapes {
			b.Run(route+"/"+shape.name, func(b *testing.B) {
				runBatchBench(b, func(t *batchBench) {
					f := newBatchBenchFixture(t, shape, false)
					open := freezePhysicalBatchRoute(t, f.realCheckoutMutationFixture, route)
					defer open()
					ctx, edits := f.physicalInput(t)
					var events physicalBenchEvents
					if t.instrument {
						f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: events.observe}
					}
					ctx, m := f.meter(t, ctx)
					t.StartTimer()
					m.begin()
					ctx, release := physicalBatchContext(t, f.realCheckoutMutationFixture, ctx)
					r, err := f.srv.runBatchTransaction(ctx, edits, f.id)
					release()
					m.end()
					t.StopTimer()
					require.NoError(t, err)
					require.Equal(t, "committed", r.DiskStatus, "%+v", r)
					require.Equal(t, "pending", r.GraphStatus)
					if t.instrument {
						_, locked := batchBenchLock(ctx, m.start)
						require.True(t, locked, "missing checkout lock stamp")
						require.Equal(t, shape.files, m.backups)
						events.check(t, shape.files, 0, 0, shape.kib*1024)
						m.report(t, ctx)
					}
					f.openGraph = open
					f.checkCommit(t, route == "active")
					f.checkFiles(t, shape.files, shape.files)
				})
			})
		}
	}
	for _, placement := range []string{"same", "independent"} {
		b.Run("writer/"+placement, func(b *testing.B) {
			runBatchBench(b, func(t *batchBench) { benchmarkBatchWriter(t, placement == "same") })
		})
	}
}

// Keep selection and payload parsing outside the lease clock. Use exactly the
// public payload so the continuation has to match the original fingerprint.
func (f *batchBenchFixture) physicalInput(t *batchBench) (context.Context, []batchEditItem) {
	req := f.request(false)
	edits, err := parseBatchEdits(f.srv.batchRequestArguments(&req)["edits"])
	require.NoError(t, err)
	ctx, _ := physicalBatchSelection(t, f.realCheckoutMutationFixture)
	ctx, _, _ = f.srv.withEditAcknowledgement(ctx)
	return ctx, edits
}

type physicalBenchEvents struct {
	stages, restoreStages       int
	attempts, forward, restored int
}

func (e *physicalBenchEvents) observe(step, _ string) {
	switch step {
	case "staged":
		e.stages++
	case "restore_staged":
		e.restoreStages++
	case "before_replace", "before_restore":
		e.attempts++
	case "replaced":
		e.forward++
	case "restored":
		e.restored++
	}
}

func (e *physicalBenchEvents) check(t *batchBench, forward, restores, restoreStages, size int) {
	require.Equal(t, forward, e.forward)
	require.Equal(t, restores, e.restored)
	require.Equal(t, forward, e.stages)
	require.Equal(t, restoreStages, e.restoreStages)
	require.GreaterOrEqual(t, e.attempts, forward+restores)
	if t.instrument {
		stages := e.stages + e.restoreStages
		t.totals["source-stages"] += float64(stages)
		t.totals["stage-B"] += float64(stages * size)
		t.totals["file-syncs"] += float64(stages)
		t.totals["guarded-rename-attempts"] += float64(e.attempts)
		t.totals["restores"] += float64(e.restored)
	}
}

func BenchmarkPhysicalBatchRecovery(b *testing.B) {
	for _, route := range []string{"cold", "active"} {
		for _, tc := range []struct {
			name, status, disk         string
			installed, restored, after int
		}{
			{"all_original", "aborted", "unchanged", 0, 0, 0},
			{"rollback_5", "aborted", "rolled_back", 5, 0, 0},
			{"resume_3", "aborted", "rolled_back", 5, 2, 0},
			{"all_installed", "committed", "committed", 10, 0, 10},
			{"wrong_identity", "recovery_conflict", "conflict", 0, 0, 1},
		} {
			b.Run(route+"/"+tc.name, func(b *testing.B) {
				runBatchBench(b, func(t *batchBench) {
					shape := batchBenchCommits[1]
					f := newBatchBenchFixture(t, shape, false)
					open := freezePhysicalBatchRoute(t, f.realCheckoutMutationFixture, route)
					defer open()
					f.interruptPhysical(t, tc.installed, tc.restored)
					if tc.disk == "conflict" {
						// An editor wins the name before the first install with the exact
						// planned bytes. It is not the transaction's forward object.
						first := f.files[0]
						require.NoError(t, durableAtomicWriteFile(filepath.Join(f.root, first.name), []byte(first.after), first.entry.Mode().Perm()))
					}
					f.restart(t)
					original := f.manifest(t)
					require.Equal(t, "prepared", original.Status)
					require.Equal(t, route == "active", original.CheckoutGeneration > 0)
					current, _, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
					require.NoError(t, err)
					require.Zero(t, current.DirtyGenerationID, "fixture warmed before replay")
					var events physicalBenchEvents
					f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: events.observe}
					f.public(t, false, tc.status, tc.disk)
					restores, staged := 0, 0
					if tc.disk == "rolled_back" {
						restores = tc.installed - tc.restored
						if tc.restored == 0 {
							staged = restores
						}
					}
					events.check(t, 0, restores, staged, shape.kib*1024)
					f.openGraph = open
					f.checkVerdict(t, tc.status, tc.disk)
					f.checkFiles(t, tc.after, restores)
				})
			})
		}
	}
}

func (f *batchBenchFixture) interruptPhysical(t *batchBench, installed, restored int) {
	ctx, edits := f.physicalInput(t)
	ctx, release := physicalBatchContext(t, f.realCheckoutMutationFixture, ctx)
	writes := 0
	f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
		if step == "replaced" {
			writes++
		}
		if (step == "authorized" && installed == 0) || (step == "replaced" && writes == installed) {
			panic("benchmark forward interruption")
		}
	}}
	require.PanicsWithValue(t, "benchmark forward interruption", func() {
		defer release()
		_, _ = f.srv.runBatchTransaction(ctx, edits, f.id)
	})
	require.Equal(t, installed, writes)
	f.checkTickets(t, 0)
	f.checkFiles(t, installed, installed)
	if restored == 0 {
		return
	}
	// First restart durably authorizes rollback and performs part of the reverse
	// walk. Only the next fresh server's remaining work belongs to the sample.
	f.restart(t)
	count := 0
	f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
		if step == "restored" {
			count++
			if count == restored {
				panic("benchmark restore interruption")
			}
		}
	}}
	f.srv.ToolCallTimeout = -1
	func() {
		defer func() {
			if p := recover(); p != nil {
				require.Equal(t, "benchmark restore interruption", p)
			}
		}()
		ctx := WithSessionCWD(WithSessionID(t.Context(), "batch-benchmark"), f.root)
		_, _ = f.srv.mcpServer.GetTool("edit").Handler(ctx, f.request(false))
	}()
	require.Equal(t, restored, count)
	f.checkTickets(t, 0)
}

// In these two rows ns/op measures second-writer lease admission, not a
// second batch commit. Both disjoint edits must still commit and publish.
// writer-to-lock-ns stops at the coordinator's actual mutation-locked stamp.
func benchmarkBatchWriter(t *batchBench, same bool) {
	shape := batchBenchCommits[1]
	shape.files++
	batch := newBatchBenchFixture(t, shape, false)
	open := freezePhysicalBatchRoute(t, batch.realCheckoutMutationFixture, "cold")
	defer open()
	var writer *batchBenchFixture
	if same {
		// Separate request servers share exactly the same coordinator but not
		// receipt ledgers, so the one-ticket assertion applies to each writer.
		sibling := *batch.realCheckoutMutationFixture
		id, err := normalizeBatchTransactionID("")
		require.NoError(t, err)
		writer = &batchBenchFixture{realCheckoutMutationFixture: &sibling, root: batch.root, id: id, files: batch.files[10:], changes: batch.changes[10:]}
		writer.restart(t)
	} else {
		writer = newBatchBenchFixture(t, shape, false)
		writer.files, writer.changes = writer.files[10:], writer.changes[10:]
		openOther := freezePhysicalBatchRoute(t, writer.realCheckoutMutationFixture, "cold")
		defer openOther()
		openBatch := open
		open = func() { openBatch(); openOther() }
	}
	batch.files, batch.changes = batch.files[:10], batch.changes[:10]
	batchCtx, edits := batch.physicalInput(t)
	writerCtx, disjoint := writer.physicalInput(t)
	writerCtx = indexer.WithPublicationStamps(writerCtx)
	batchCtx, releaseBatch := physicalBatchContext(t, batch.realCheckoutMutationFixture, batchCtx)
	start := make(chan struct{})
	done := make(chan struct{})
	var releasing time.Time
	var batchErr error
	go func() {
		defer close(done)
		defer releaseBatch()
		<-start
		_, batchErr = batch.srv.runBatchTransaction(batchCtx, edits, batch.id)
		releasing = time.Now()
	}()
	defer func() { <-done }()
	t.StartTimer()
	begin := time.Now()
	close(start)
	writerCtx, release := physicalBatchContext(t, writer.realCheckoutMutationFixture, writerCtx)
	t.StopTimer()
	_, err := writer.srv.runBatchTransaction(writerCtx, disjoint, writer.id)
	release()
	<-done
	require.NoError(t, batchErr)
	require.NoError(t, err)
	wait, found := batchBenchLock(writerCtx, begin)
	require.True(t, found)
	if same {
		require.False(t, begin.Add(wait).Before(releasing), "second writer entered the held checkout")
	}
	t.totals["writer-to-lock-ns"] += float64(wait)
	open()
	batch.checkCommit(t, false)
	writer.checkCommit(t, false)
	batch.checkFiles(t, 10, 10)
	writer.checkFiles(t, 1, 1)
}
