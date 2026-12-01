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
	if _, err := store.CopyPayloadGenerationCooperatively(t.Context(), 0, to, copyFixtureRepo); err != nil {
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

// TestHoldingCopyCompletesWithAWriterQueued: the copy that follows a yield must
// not yield again. A writer that queues while it is mid-transaction waits for
// it to commit, and the copied payload is generation zero's.
func TestHoldingCopyCompletesWithAWriterQueued(t *testing.T) {
	store := openCatalogStore(t)
	store.stopCheckpointLoop()
	seedGenerationZero(t, store, copyFixtureRepo, 32, 64)
	// Enrichment generation zero received after its index pass: an edge only
	// a compiler-grade provider produces, which a re-parse cannot rebuild.
	seeded := store.GetRepoNodes(copyFixtureRepo)[0]
	enrichedFrom := seeded.ID
	enriched := &graph.Edge{From: enrichedFrom, To: enrichedFrom, Kind: graph.EdgeReferences, FilePath: seeded.FilePath,
		Line: 1, Origin: graph.OriginLSPResolved, Confidence: 1, ConfidenceLabel: "EXTRACTED"}
	if err := store.AddBatchChecked(nil, []*graph.Edge{enriched}); err != nil {
		t.Fatal(err)
	}
	to := reservedGeneration(t, store, "holding")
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
	copyPayloadGenerationStepHook = func(context.Context) {
		close(entered)
		// Stay in the transaction until a writer is queued behind it, and a
		// few yield polls longer, so a yielding copy would have given up.
		deadline := time.Now().Add(3 * time.Second)
		for store.writeMu.waiting() == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(5 * chainFoldYieldPoll)
	}
	t.Cleanup(func() { copyPayloadGenerationStepHook = nil })

	copied, writer := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := store.CopyPayloadGenerationHoldingWriter(t.Context(), 0, to, copyFixtureRepo)
		copied <- err
	}()
	<-entered
	go func() {
		writer <- store.AddBatchChecked([]*graph.Node{{ID: "queued", Name: "queued", Kind: graph.KindFunction}}, nil)
	}()
	select {
	case err := <-copied:
		if err != nil {
			t.Fatalf("holding copy did not complete: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("holding copy did not return")
	}
	select {
	case err := <-writer:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued writer never ran after the copy committed")
	}
	for _, table := range append([]string{"nodes", "edges"}, payloadSweepTables()...) {
		if !reflect.DeepEqual(generationRows(t, store, table, 0, copyFixtureRepo), generationRows(t, store, table, to, copyFixtureRepo)) {
			t.Fatalf("holding copy changed %s payload", table)
		}
	}
	kept := false
	for _, e := range handle.GetOutEdges(enrichedFrom) {
		if e.Kind == graph.EdgeReferences && e.To == enrichedFrom && e.Origin == graph.OriginLSPResolved {
			kept = true
		}
	}
	if !kept {
		t.Fatal("the copied base lost generation zero's lsp_resolved edge")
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
