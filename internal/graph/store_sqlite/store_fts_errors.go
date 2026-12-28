package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
)

// ErrSymbolSearchBusy identifies a retryable SQLite symbol-search read failure:
// a busy or locked database, or a schema that kept changing during the read.
var ErrSymbolSearchBusy = errors.New("symbol search store is busy")

// IsSymbolSearchBusy recognizes the store sentinel and native BUSY/LOCKED causes.
func IsSymbolSearchBusy(err error) bool {
	return errors.Is(err, ErrSymbolSearchBusy) || isSQLiteBusyErr(err)
}

// symbolSearchSchemaAttempts bounds how often one symbol read runs when SQLite
// keeps answering SQLITE_SCHEMA.
const symbolSearchSchemaAttempts = 5

// isSQLiteSchemaErr matches SQLITE_SCHEMA. SQLite re-prepares an ordinary
// statement itself after a schema change, but not when the change lands while
// FTS5 is connecting symbol_fts: that surfaces as "vtable constructor failed".
func isSQLiteSchemaErr(err error) bool {
	var sqliteErr interface{ Code() int }
	return errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == 17 // SQLITE_SCHEMA
}

// retrySymbolSchemaRead runs a read-only symbol_fts read again, with fresh
// statements, while it fails with SQLITE_SCHEMA. read must be safe to repeat.
func retrySymbolSchemaRead[T any](ctx context.Context, read func() (T, error)) (T, error) {
	for attempt := 1; ; attempt++ {
		result, err := read()
		if !isSQLiteSchemaErr(err) || attempt >= symbolSearchSchemaAttempts || (ctx != nil && ctx.Err() != nil) {
			return result, err
		}
	}
}

type symbolSearchErrorCounters struct {
	busy      atomic.Uint64
	fatal     atomic.Uint64
	cancelled atomic.Uint64
}

// SymbolSearchErrorCounts counts read failures by class for this store.
// Cancelled tracks interrupted reads separately from storage failures.
type SymbolSearchErrorCounts struct {
	Busy      uint64
	Fatal     uint64
	Cancelled uint64
}

// SymbolSearchErrors reports cumulative counters across this store's views.
func (s *Store) SymbolSearchErrors() SymbolSearchErrorCounts {
	counts := &s.symbolSearchErrorCounts
	return SymbolSearchErrorCounts{Busy: counts.busy.Load(), Fatal: counts.fatal.Load(), Cancelled: counts.cancelled.Load()}
}

func (s *Store) symbolSearchReadError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		s.symbolSearchErrorCounts.cancelled.Add(1)
		return ctx.Err()
	}
	switch {
	case errors.Is(err, context.Canceled):
		s.symbolSearchErrorCounts.cancelled.Add(1)
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		s.symbolSearchErrorCounts.cancelled.Add(1)
		return context.DeadlineExceeded
	case errors.Is(err, sql.ErrConnDone), errors.Is(err, sql.ErrNoRows), isStoreClosedErr(err):
		return nil
	case isSQLiteBusyErr(err), isSQLiteSchemaErr(err):
		s.symbolSearchErrorCounts.busy.Add(1)
		return fmt.Errorf("%w: %w", ErrSymbolSearchBusy, err)
	default:
		s.symbolSearchErrorCounts.fatal.Add(1)
		panicOnFatal(err)
		return nil
	}
}

// ClassifySymbolSearchReadError handles an optimized ranker's raw read failure
// at the same store boundary as the ordinary FTS path. Call only for reads
// which have not already been classified by a Store search entry point.
func (s *Store) ClassifySymbolSearchReadError(ctx context.Context, err error) error {
	return s.symbolSearchReadError(ctx, err)
}

// checkedSymbolRead keeps ordinary Reader calls compatible. A marked search
// never receives partial rows after a storage failure or teardown.
func checkedSymbolRead[T any](s *Store, ctx context.Context, result T, err error) (T, error) {
	if err == nil || !graph.IsSymbolSearchRead(ctx) {
		return result, err
	}
	var empty T
	return empty, s.symbolSearchReadError(ctx, err)
}
