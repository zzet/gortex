package store_sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	sqlite3 "modernc.org/sqlite/lib"
)

const initialCopyWALLimit int64 = 2 << 30

var ErrGenerationCopyWALBudget = errors.New("initial copy WAL budget")
var ErrGenerationCopyGuardUnavailable = errors.New("initial copy WAL accounting unavailable")

// Count successful WAL writes for one native copy, including spills that
// later roll back. This is retry headroom accounting, NOT an in-flight cap.
var initialCopyFiles sync.Map // sqlite3_file* -> *initialCopyBudget
var initialCopies atomic.Int32

type initialCopyBudget struct {
	written int64 // touched only by the sole writer during this transaction
}

func noteInitialCopyWrite(file uintptr, n int32) {
	if initialCopies.Load() == 0 {
		return
	}
	if v, ok := initialCopyFiles.Load(file); ok {
		v.(*initialCopyBudget).written += int64(n)
	}
}

type initialCopyYield struct {
	cause   error
	written int64
}

func (e *initialCopyYield) Error() string { return e.cause.Error() }
func (e *initialCopyYield) Unwrap() error { return e.cause }

// CheckGenerationCopyRetry checks headroom outside the lease. A rolled-back
// attempt leaves reusable frames in the physical file, so predict from the
// committed WAL end, not file size plus writes already included in that size.
// This is an admission heuristic: an early yield can write zero bytes, and
// an admitted attempt can exceed the estimate. Never interrupt it for size.
func (s *Store) CheckGenerationCopyRetry(yield error) error {
	return s.checkGenerationCopyRetry(yield, initialCopyWALLimit)
}

func (s *Store) checkGenerationCopyRetry(yield error, limit int64) error {
	var observed *initialCopyYield
	var reserve int64
	if errors.As(yield, &observed) {
		reserve = observed.written
	}
	return s.checkInitialCopyRetry(reserve, limit)
}

func (s *Store) checkInitialCopyRetry(reserve, limit int64) error {
	if s.dbPath == "" || strings.Contains(s.dbPath, ":memory:") {
		return nil
	}
	return checkInitialCopyRetryMark(s.WALWriteMark(), reserve, limit)
}

func checkInitialCopyRetryMark(mark WALWriteMark, reserve, limit int64) error {
	// SQLite can recover an empty WAL with no page size yet. No frames
	// need sizing in that case; a nonempty index must provide its page size.
	if !mark.Valid || (mark.MxFrame != 0 && mark.PageSize == 0) {
		return fmt.Errorf("%w: cannot read committed WAL end", ErrGenerationCopyGuardUnavailable)
	}
	committedEnd := int64(32) + int64(mark.MxFrame)*(int64(mark.PageSize)+walFrameHeaderBytes)
	if reserve > limit-committedEnd {
		return fmt.Errorf("%w: skip remaining retries: committed end %d plus previous attempt WAL writes %d exceeds %d", ErrGenerationCopyWALBudget, committedEnd, reserve, limit)
	}
	return nil
}

func (s *Store) observeInitialCopyWAL(conn *sql.Conn, budget *initialCopyBudget) (func(), error) {
	if s.dbPath == "" || strings.Contains(s.dbPath, ":memory:") {
		return func() {}, nil
	}
	var file uintptr
	err := conn.Raw(func(dc any) error {
		db, tls, ok := driverConnHandles(dc)
		if !ok {
			return fmt.Errorf("%w: unknown driver", ErrGenerationCopyGuardUnavailable)
		}
		var err error
		file, err = controlledFile(db, tls, sqlite3.SQLITE_FCNTL_JOURNAL_POINTER)
		if err != nil {
			return fmt.Errorf("%w: no WAL handle (%v)", ErrGenerationCopyGuardUnavailable, err)
		}
		methods := fileAt(file).FpMethods
		if methods == 0 || (methods != vfsWALMethods.Load() && methods != walCopyMethods.Load()) {
			return fmt.Errorf("%w: cannot count writes on this WAL", ErrGenerationCopyGuardUnavailable)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	initialCopyFiles.Store(file, budget)
	initialCopies.Add(1)
	return func() { initialCopyFiles.Delete(file); initialCopies.Add(-1) }, nil
}
