package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
)

// ErrSymbolSearchBusy identifies a retryable SQLite symbol-search read failure.
var ErrSymbolSearchBusy = errors.New("symbol search store is busy")

// IsSymbolSearchBusy recognizes the store sentinel and native BUSY/LOCKED causes.
func IsSymbolSearchBusy(err error) bool {
	return errors.Is(err, ErrSymbolSearchBusy) || isSQLiteBusyErr(err)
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
	case isSQLiteBusyErr(err):
		s.symbolSearchErrorCounts.busy.Add(1)
		return fmt.Errorf("%w: %w", ErrSymbolSearchBusy, err)
	default:
		s.symbolSearchErrorCounts.fatal.Add(1)
		panicOnFatal(err)
		return nil
	}
}
