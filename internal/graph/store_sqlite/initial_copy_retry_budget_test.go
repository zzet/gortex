package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

func TestInitialCopyYieldAccountsSuccessfulWALWrites(t *testing.T) {
	for _, spill := range []bool{false, true} {
		name := "before-first-spill"
		if spill {
			name = "after-spill"
		}
		t.Run(name, func(t *testing.T) {
			s := openCatalogStore(t)
			s.stopCheckpointLoop()
			to := reservedGeneration(t, s, "accounted-yield")
			h, err := s.AtManagedGeneration(to)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			entered := make(chan struct{})
			writer := make(chan error, 1)
			go func() {
				select {
				case <-entered:
					writer <- s.AddBatchChecked([]*graph.Node{{ID: "waiting", Name: "waiting", Kind: graph.KindFunction}}, nil)
				case <-ctx.Done():
					writer <- ctx.Err()
				}
			}()
			err = s.withInitialCopyTx(ctx, h, func(step context.Context, tx *sql.Tx) error {
				if spill {
					if _, err := tx.ExecContext(step, "PRAGMA cache_size=8"); err != nil {
						return err
					}
					if _, err := tx.ExecContext(step, "INSERT INTO nodes(id,view_gen,kind,name,file_path,repo_prefix) VALUES ('spill',?,'function',hex(zeroblob(1048576)),'repo/x.go','repo')", to); err != nil {
						return err
					}
				}
				close(entered)
				<-step.Done()
				return step.Err()
			})
			var observed *initialCopyYield
			if !errors.As(err, &observed) || !errors.Is(err, ErrGenerationCopyYielded) {
				t.Fatalf("yield without accounting: %v", err)
			}
			if spill && observed.written < 1<<20 {
				t.Fatalf("spilled bytes not counted: %d", observed.written)
			}
			if !spill && observed.written != 0 {
				t.Fatalf("early yield wrote WAL: %d", observed.written)
			}
			if err := <-writer; err != nil {
				t.Fatal(err)
			}
			if h.GetNode("spill") != nil {
				t.Fatal("yield retained uncommitted payload")
			}
			if spill {
				if err := s.checkGenerationCopyRetry(observed, observed.written); !errors.Is(err, ErrGenerationCopyWALBudget) {
					t.Fatalf("retry ignored recorded write traffic: %v", err)
				}
			} else if err := s.CheckGenerationCopyRetry(observed); err != nil {
				t.Fatalf("measured zero should permit retry: %v", err)
			}
		})
	}
}

func TestInitialCopyRetryRechecksHeadroomUnderWriterGate(t *testing.T) {
	s := openCatalogStore(t)
	s.stopCheckpointLoop()
	if _, err := s.writerDB.Exec("PRAGMA wal_autocheckpoint=1234"); err != nil {
		t.Fatal(err)
	}
	to := reservedGeneration(t, s, "retry-gate")
	h, err := s.AtManagedGeneration(to)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := h.BeginGenerationBulkLoad(to); err != nil || !ok {
		t.Fatalf("open: %t %v", ok, err)
	}
	previous := &initialCopyYield{cause: ErrGenerationCopyYielded}
	limit := walFileSize(s.dbPath+"-wal") + 32<<10
	if err := s.checkGenerationCopyRetry(previous, limit); err != nil {
		t.Fatal(err)
	}
	// The external check passed. A writer commits before the retry takes
	// writeMu, so the final in-gate check must refuse its transaction.
	if _, err := s.bulkConn.ExecContext(t.Context(), "INSERT INTO nodes(id,view_gen,kind,name,file_path,repo_prefix) VALUES ('other',0,'function',hex(zeroblob(1048576)),'repo/x.go','repo')"); err != nil {
		t.Fatal(err)
	}
	err = s.withInitialCopyRetryBudget(t.Context(), h, previous, limit, func(context.Context, *sql.Tx) error {
		t.Fatal("retry started after another writer consumed headroom")
		return nil
	})
	if !errors.Is(err, ErrGenerationCopyWALBudget) {
		t.Fatalf("retry headroom: %v", err)
	}
	assertCopyWindowReleased(t, s)
}
