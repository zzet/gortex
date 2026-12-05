package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"runtime"
	"testing"
	"time"

	"modernc.org/libc"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zzet/gortex/internal/graph"
)

func TestInitialCopyCommitErrorIsNotHiddenByQueuedYield(t *testing.T) {
	s := openCatalogStore(t)
	s.stopCheckpointLoop()
	if _, err := s.writerDB.Exec("PRAGMA wal_autocheckpoint=1234"); err != nil {
		t.Fatal(err)
	}
	to := reservedGeneration(t, s, "commit-error")
	h, err := s.AtManagedGeneration(to)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := h.BeginGenerationBulkLoad(to); err != nil || !ok {
		t.Fatalf("open: %t %v", ok, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	commitEntered := make(chan struct{})
	writer := make(chan error, 1)
	go func() {
		select {
		case <-commitEntered:
			writer <- s.AddBatchChecked([]*graph.Node{{ID: "after-commit-error", Name: "after-commit-error", Kind: graph.KindFunction}}, nil)
		case <-ctx.Done():
			writer <- ctx.Err()
		}
	}()
	var hook func(*libc.TLS, uintptr) int32
	var yieldCause error
	err = s.withInitialCopyTx(ctx, h, func(step context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(step, "INSERT INTO nodes(id,view_gen,kind,name,file_path,repo_prefix) VALUES ('failed-copy',?,'function','failed-copy','repo/x.go','repo')", to); err != nil {
			return err
		}
		return s.bulkConn.Raw(func(dc any) error {
			db, tls, ok := driverConnHandles(dc)
			if !ok {
				return errors.New("missing SQLite connection handle")
			}
			// The waiter appears only once Commit has begun. SQLite's native
			// commit hook then rejects the commit independently of step's
			// cancellation; this must remain SQLITE_CONSTRAINT_COMMITHOOK.
			hook = func(tls *libc.TLS, _ uintptr) int32 {
				sqlite3.Xsqlite3_commit_hook(tls, db, 0, 0)
				close(commitEntered)
				<-step.Done()
				yieldCause = context.Cause(step)
				return 1
			}
			sqlite3.Xsqlite3_commit_hook(tls, db, funcPointer(hook), 0)
			return nil
		})
	})
	runtime.KeepAlive(hook)
	if !errors.Is(yieldCause, ErrGenerationCopyYielded) {
		t.Fatalf("fixture did not queue a writer during commit: %v", yieldCause)
	}
	var commitError *sqlite.Error
	if !errors.As(err, &commitError) || commitError.Code() != sqlite3.SQLITE_CONSTRAINT_COMMITHOOK || errors.Is(err, ErrGenerationCopyYielded) {
		t.Fatalf("real commit error was hidden: %v", err)
	}
	if err := <-writer; err != nil {
		t.Fatal(err)
	}
	assertCopyWindowReleased(t, s)
	if h.GetNode("failed-copy") != nil || s.GetNode("after-commit-error") == nil {
		t.Fatal("failed commit or next writer has incorrect payload")
	}
}

func TestInitialCopyRetryAcceptsReadableEmptyWALIndex(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mark    WALWriteMark
		reserve int64
		want    error
	}{
		{name: "empty-recovered", mark: WALWriteMark{Valid: true}, reserve: 1024},
		{name: "empty-with-page-size", mark: WALWriteMark{Valid: true, PageSize: 4096}, reserve: 1024},
		{name: "unreadable", mark: WALWriteMark{}, want: ErrGenerationCopyGuardUnavailable},
		{name: "nonempty-without-page-size", mark: WALWriteMark{Valid: true, MxFrame: 1}, want: ErrGenerationCopyGuardUnavailable},
		{name: "empty-reserve-exhausted", mark: WALWriteMark{Valid: true}, reserve: initialCopyWALLimit, want: ErrGenerationCopyWALBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkInitialCopyRetryMark(tc.mark, tc.reserve, initialCopyWALLimit)
			if !errors.Is(err, tc.want) {
				t.Fatalf("retry headroom: %v, want %v", err, tc.want)
			}
		})
	}
}
