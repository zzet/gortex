package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

func assertCopyWindowReleased(t *testing.T, s *Store) {
	t.Helper()
	s.writeMu.Lock()
	open := s.generationBulkLoad != 0 || s.bulkConn != nil
	s.writeMu.Unlock()
	s.backgroundCheckpoint.mu.Lock()
	lease := s.backgroundCheckpoint.generationLease
	s.backgroundCheckpoint.mu.Unlock()
	if open || lease != 0 {
		t.Fatalf("copy left bulk window=%t checkpoint lease=%d", open, lease)
	}
	var auto int
	if err := s.writerDB.QueryRow("PRAGMA wal_autocheckpoint").Scan(&auto); err != nil {
		t.Fatal(err)
	}
	if auto != 1234 {
		t.Fatalf("copy did not restore checkpoint policy: %d", auto)
	}
}

func TestInitialCopyClosesLeaseBeforePostCopyWrites(t *testing.T) {
	s := openCatalogStore(t)
	s.stopCheckpointLoop()
	if _, err := s.writerDB.Exec("PRAGMA wal_autocheckpoint=1234"); err != nil {
		t.Fatal(err)
	}
	to := reservedGeneration(t, s, "copy-post-write")
	h, err := s.AtManagedGeneration(to)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := h.BeginGenerationBulkLoad(to); err != nil || !ok {
		t.Fatalf("open: %t %v", ok, err)
	}
	limit := walFileSize(s.dbPath+"-wal") + 128<<10
	err = s.withInitialCopyRetryBudget(t.Context(), h, nil, limit, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO nodes(id,view_gen,kind,name,file_path,repo_prefix) VALUES ('copied',?,'function','copied','repo/x.go','repo')`, to)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	assertCopyWindowReleased(t, s)
	// Post-copy writes must not retain the copy's checkpoint lease.
	if _, err := s.writerDB.Exec(`INSERT INTO nodes(id,view_gen,kind,name,file_path,repo_prefix) VALUES ('after',?,'function',hex(zeroblob(?)),'repo/x.go','repo')`, to, limit); err != nil {
		t.Fatal(err)
	}
	assertCopyWindowReleased(t, s)
	if h.GetNode("copied") == nil || h.GetNode("after") == nil {
		t.Fatal("post-copy write lost payload")
	}
}

func TestInitialCopyCommitMayExceedRetryHeadroom(t *testing.T) {
	s := openCatalogStore(t)
	s.stopCheckpointLoop()
	if _, err := s.writerDB.Exec("PRAGMA wal_autocheckpoint=1234"); err != nil {
		t.Fatal(err)
	}
	to := reservedGeneration(t, s, "commit-budget")
	h, err := s.AtManagedGeneration(to)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := h.BeginGenerationBulkLoad(to); err != nil || !ok {
		t.Fatalf("open: %t %v", ok, err)
	}
	limit := walFileSize(s.dbPath+"-wal") + 32<<10
	statementSucceeded := false
	err = s.withInitialCopyRetryBudget(t.Context(), h, &initialCopyYield{cause: ErrGenerationCopyYielded}, limit, func(ctx context.Context, tx *sql.Tx) error {
		// The early-yield retry fits the headroom gate. Its actual COMMIT
		// writes more than predicted, but an admitted copy must finish.
		if _, err := tx.ExecContext(ctx, "PRAGMA cache_spill=OFF"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO nodes(id,view_gen,kind,name,file_path,repo_prefix) VALUES ('commit-full',?,'function',hex(zeroblob(?)),'repo/x.go','repo')`, to, limit)
		statementSucceeded = err == nil
		return err
	})
	if !statementSucceeded || err != nil {
		t.Fatalf("statement succeeded=%t err=%v", statementSucceeded, err)
	}
	if walFileSize(s.dbPath+"-wal") <= limit {
		t.Fatal("fixture did not exceed retry headroom at commit")
	}
	assertCopyWindowReleased(t, s)
	if h.GetNode("commit-full") == nil {
		t.Fatal("admitted commit lost payload")
	}
	if err := s.AddBatchChecked([]*graph.Node{{ID: "after-full", Name: "after-full", Kind: graph.KindFunction}}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestInitialCopyRetryReusesRolledBackFrames(t *testing.T) {
	s := openCatalogStore(t)
	s.stopCheckpointLoop()
	if _, err := s.writerDB.Exec("PRAGMA wal_autocheckpoint=1234"); err != nil {
		t.Fatal(err)
	}
	to := reservedGeneration(t, s, "reuse-budget")
	h, err := s.AtManagedGeneration(to)
	if err != nil {
		t.Fatal(err)
	}
	aborted := errors.New("rollback spilled frames")
	err = s.withInitialCopyTx(t.Context(), h, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "PRAGMA cache_size=8"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO nodes(id,view_gen,kind,name,file_path,repo_prefix) VALUES ('spill',?,'function',hex(zeroblob(1048576)),'repo/x.go','repo')`, to); err != nil {
			return err
		}
		return aborted
	})
	if !errors.Is(err, aborted) {
		t.Fatal(err)
	}
	mark := s.WALWriteMark()
	if !mark.Valid {
		t.Fatal("missing WAL mark")
	}
	end := int64(32) + int64(mark.MxFrame)*(int64(mark.PageSize)+walFrameHeaderBytes)
	size := walFileSize(s.dbPath + "-wal")
	reserve := size - end
	if reserve < 64<<10 {
		t.Fatalf("fixture did not spill enough reusable frames: size=%d end=%d", size, end)
	}
	// Even a physical file above the budget is harmless when its tail is
	// rolled back and reusable. Only committed end + expected writes counts.
	reserve /= 2
	limit := end + reserve + 4096
	if size <= limit {
		t.Fatal("fixture did not leave a physical tail above the retry budget")
	}
	if size+reserve <= limit {
		t.Fatal("fixture does not expose double-counting")
	}
	if err := s.checkInitialCopyRetry(reserve, limit); err != nil {
		t.Fatalf("reusable tail refused: %v", err)
	}
	if err := s.checkInitialCopyRetry(limit, limit); !errors.Is(err, ErrGenerationCopyWALBudget) {
		t.Fatalf("real excess admitted: %v", err)
	}
}

func TestInitialCopyBudgetWithPauseDisabled(t *testing.T) {
	if os.Getenv("GORTEX_TEST_COPY_PAUSE_CHILD") == "1" {
		s := openCatalogStore(t)
		s.stopCheckpointLoop()
		seedGenerationZero(t, s, copyFixtureRepo, 4, 4)
		to := reservedGeneration(t, s, "pause-off")
		if _, err := s.CopyPayloadGenerationCooperatively(t.Context(), 0, to, copyFixtureRepo); err != nil {
			t.Fatal(err)
		}
		conn, err := s.writerDB.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, ok := pausableConn(conn); ok {
			t.Fatal("pause disabled but checkpoint pacing still enabled")
		}
		TestInitialCopyCommitMayExceedRetryHeadroom(t)
		TestInitialCopyYieldAccountsSuccessfulWALWrites(t)
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInitialCopyBudgetWithPauseDisabled$")
	cmd.Env = append(os.Environ(), "GORTEX_TEST_COPY_PAUSE_CHILD=1", "GORTEX_SQLITE_WAL_COPY_PAUSE=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pause-off child: %v\n%s", err, out)
	}
}
