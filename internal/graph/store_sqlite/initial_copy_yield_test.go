package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

func copyAndPublishForTest(ctx context.Context, store *Store, to int64) error {
	w, err := store.CaptureInitialCopyWitness(ctx, copyFixtureRepo)
	if err != nil {
		return err
	}
	defer w.ReleaseInitialCopyWitness(store)
	if _, err := store.CopyPayloadGenerationCooperatively(ctx, to, w, nil); err != nil {
		return err
	}
	return store.PublishPayloadGenerationWithInputWitness(ctx, to, 100, w)
}

func TestInitialCopyYieldsAfterSQLAndRollsBackBeforeWriter(t *testing.T) {
	store := openCatalogStore(t)
	store.stopCheckpointLoop()
	seedGenerationZero(t, store, copyFixtureRepo, 32, 64)
	to := reservedGeneration(t, store, "cooperative")
	handle, err := store.AtManagedGeneration(to)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := handle.BeginGenerationBulkLoad(to)
	if err != nil || !opened {
		t.Fatalf("bulk open=%v err=%v", opened, err)
	}
	defer func() {
		if err := handle.EndGenerationBulkLoad(); err != nil {
			t.Error(err)
		}
	}()
	entered := make(chan struct{})
	copied, writer := make(chan error, 1), make(chan error, 1)
	go func() {
		copied <- store.withInitialCopyTx(t.Context(), handle, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := copyGenerationTableTx(ctx, tx, "nodes", 0, to, copyFixtureRepo); err != nil {
				return err
			}
			close(entered) // The copy has executed real SQL inside its pinned transaction.
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-entered
	if got := handle.GetRepoNodes(copyFixtureRepo); len(got) != 0 {
		t.Fatalf("uncommitted copy became visible: %d", len(got))
	}
	go func() {
		writer <- store.AddBatchChecked([]*graph.Node{{ID: "foreground", Name: "foreground", Kind: graph.KindFunction}}, nil)
	}()
	select {
	case err := <-copied:
		if !errors.Is(err, ErrGenerationCopyYielded) {
			t.Fatalf("copy: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued writer did not interrupt copy")
	}
	select {
	case err := <-writer:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("writer inherited held transaction")
	}
	if got := handle.GetRepoNodes(copyFixtureRepo); len(got) != 0 {
		t.Fatalf("rolled-back payload survived: %d", len(got))
	}
	if store.GetNode("foreground") == nil {
		t.Fatal("foreground write was lost")
	}
	if err := copyAndPublishForTest(t.Context(), store, to); err != nil {
		t.Fatalf("bulk connection unusable after rollback: %v", err)
	}
	for _, table := range append([]string{"nodes", "edges"}, payloadSweepTables()...) {
		if !reflect.DeepEqual(generationRows(t, store, table, 0, copyFixtureRepo), generationRows(t, store, table, to, copyFixtureRepo)) {
			t.Fatalf("retry changed %s payload", table)
		}
	}
	for _, fts := range generationFTSDocidMaps {
		if !reflect.DeepEqual(ftsDocuments(t, store, fts, 0, copyFixtureRepo), ftsDocuments(t, store, fts, to, copyFixtureRepo)) {
			t.Fatalf("retry changed %s", fts.fts)
		}
	}
}

func TestInitialCopyCancellationRollsBackAndLeavesWriterUsable(t *testing.T) {
	store := openCatalogStore(t)
	store.stopCheckpointLoop()
	to := reservedGeneration(t, store, "cancel-copy")
	handle, err := store.AtManagedGeneration(to)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err = store.withInitialCopyTx(ctx, handle, func(step context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(step, `INSERT INTO nodes(id,view_gen,kind,name,file_path,repo_prefix)VALUES('canceled',?,'function','canceled','repo/cancel.go','repo')`, to); err != nil {
			return err
		}
		cancel()
		return step.Err()
	})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrGenerationCopyYielded) {
		t.Fatalf("wrong cancellation: %v", err)
	}
	if handle.GetNode("canceled") != nil {
		t.Fatal("canceled copy committed")
	}
	if err := store.AddBatchChecked([]*graph.Node{{ID: "after", Name: "after", Kind: graph.KindFunction}}, nil); err != nil {
		t.Fatal(err)
	}
}

// TestYieldedInitialCopyAddsNothingToTheCommittedLog: the builder decides
// whether to retry a yielded copy from the committed log size
// (WALWriteMark.LogBytes). A yielded copy rolls back, so it must leave that
// figure where the queued writer's own commit puts it; only a copy that
// commits adds its payload. The yield also reports the queued writer.
func TestYieldedInitialCopyAddsNothingToTheCommittedLog(t *testing.T) {
	store := openCatalogStore(t)
	store.stopCheckpointLoop()
	seedGenerationZero(t, store, copyFixtureRepo, 500, 1000)
	to := reservedGeneration(t, store, "log-after-yield")
	handle, err := store.AtManagedGeneration(to)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := handle.BeginGenerationBulkLoad(to)
	if err != nil || !opened {
		t.Fatalf("bulk open=%v err=%v", opened, err)
	}
	defer func() {
		if err := handle.EndGenerationBulkLoad(); err != nil {
			t.Error(err)
		}
	}()

	// Hold the first copy open, after its payload is written, until a writer
	// queues behind it and the yield poll has seen it.
	entered := make(chan struct{})
	restore := store.SetInitialCopyHookForTest(func(ctx context.Context) {
		close(entered)
		deadline := time.Now().Add(3 * time.Second)
		for store.writeMu.waiting() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	})
	before := store.WALWriteMark()
	copied, writer := make(chan error, 1), make(chan error, 1)
	go func() {
		copied <- copyAndPublishForTest(t.Context(), store, to)
	}()
	<-entered
	go func() {
		writer <- store.AddBatchChecked([]*graph.Node{{ID: "queued", Name: "queued", Kind: graph.KindFunction}}, nil)
	}()
	var yield *GenerationCopyYield
	if err := <-copied; !errors.Is(err, ErrGenerationCopyYielded) || !errors.As(err, &yield) || yield.QueuedWriters < 1 {
		t.Fatalf("copy did not yield to the queued writer: %v", err)
	}
	if err := <-writer; err != nil {
		t.Fatal(err)
	}
	restore()
	afterYield := store.WALWriteMark()

	// The same writer's commit on its own, for scale.
	if err := store.AddBatchChecked([]*graph.Node{{ID: "alone", Name: "alone", Kind: graph.KindFunction}}, nil); err != nil {
		t.Fatal(err)
	}
	afterWriter := store.WALWriteMark()
	if err := copyAndPublishForTest(t.Context(), store, to); err != nil {
		t.Fatalf("retry after the yield: %v", err)
	}
	afterCopy := store.WALWriteMark()
	for _, mark := range []WALWriteMark{before, afterYield, afterWriter, afterCopy} {
		if !mark.Valid || mark.Salt != before.Salt {
			t.Fatalf("the log was unreadable or reset during the test: %+v then %+v", before, mark)
		}
	}
	yielded := afterYield.LogBytes() - before.LogBytes()
	writerAlone := afterWriter.LogBytes() - afterYield.LogBytes()
	copiedBytes := afterCopy.LogBytes() - afterWriter.LogBytes()
	if copiedBytes <= 2*writerAlone {
		t.Fatalf("fixture too small to tell a copy from a writer: copy added %d bytes, a writer %d", copiedBytes, writerAlone)
	}
	if yielded > 2*writerAlone {
		t.Fatalf("the yielded copy added to the committed log: %d bytes across the yield, a writer alone adds %d, the committed copy %d",
			yielded, writerAlone, copiedBytes)
	}
}
