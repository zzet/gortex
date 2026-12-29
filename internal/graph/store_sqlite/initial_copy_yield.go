package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrGenerationCopyYielded means the current page has rolled back
// and released its writer. It is not cancellation of the caller's build.
var ErrGenerationCopyYielded = errors.New("store_sqlite: generation copy yielded to queued writer")

// GenerationCopyYield is the error a yielded initial copy returns. It matches
// ErrGenerationCopyYielded under errors.Is and records how many writers were
// queued on the write gate when the copy gave way, for the caller's log.
type GenerationCopyYield struct {
	QueuedWriters     int
	Writer, Operation string
	Steps             int
	Rows              int64
}

func (y *GenerationCopyYield) Error() string {
	return fmt.Sprintf("%s (%d queued)", ErrGenerationCopyYielded, y.QueuedWriters)
}

// Is makes a GenerationCopyYield match ErrGenerationCopyYielded.
func (y *GenerationCopyYield) Is(target error) bool { return target == ErrGenerationCopyYielded }

// SetInitialCopyHookForTest installs a hook every initial-base copy on this
// store runs inside each transaction, after the page is written and before
// the commit, with the copy's own context: the copy still yields to a writer
// that queues while the hook runs. The hook runs under the write gate, so it
// must not call the store's write methods. restore puts the previous hook back.
func (s *Store) SetInitialCopyHookForTest(hook func(ctx context.Context)) (restore func()) {
	previous := s.initialCopyHook.Swap(&hook)
	return func() { s.initialCopyHook.Store(previous) }
}

func (s *Store) runInitialCopyHook(ctx context.Context) {
	if hook := s.initialCopyHook.Load(); hook != nil && *hook != nil {
		(*hook)(ctx)
	}
}

func (s *Store) withInitialCopyTx(ctx context.Context, destination *Store, fn func(context.Context, *sql.Tx) error) error {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	var waiter initialCopyWaiter
	s.writeMu.copyWaiter.Store(&waiter)
	defer s.writeMu.copyWaiter.Store(nil)
	step, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop, joined := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(joined)
		ticker := time.NewTicker(chainFoldYieldPoll)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-step.Done():
				return
			case <-ticker.C:
				// Checkout demand may be waiting for this very base. Only a real writer
				// queued behind the held gate proves competing work can use this turn.
				if queued := s.writeMu.waiting(); queued > 0 {
					yield := &GenerationCopyYield{QueuedWriters: int(queued)}
					if op := waiter.operation.Load(); op != nil {
						yield.Writer = *op
					}
					cancel(yield)
					return
				}
			}
		}
	}()
	defer func() { close(stop); <-joined }()
	cause := func(err error) error {
		if !errors.Is(err, context.Canceled) && !isSQLiteInterrupt(err) {
			return err
		}
		if yielded := context.Cause(step); errors.Is(yielded, ErrGenerationCopyYielded) {
			return yielded
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	conn, release, err := s.activeWriteConnLocked(step)
	if err != nil {
		return cause(err)
	}
	defer release()
	// SQL cancellation must not let database/sql asynchronously roll back a
	// pinned bulk writer after this method has handed the gate to the waiter.
	tx, err := destination.beginWriteOnWithLifetimeContext(step, context.WithoutCancel(step), conn)
	if err != nil {
		return cause(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(step, tx); err != nil {
		return cause(err)
	}
	s.runInitialCopyHook(step)
	if err := step.Err(); err != nil {
		return cause(err)
	}
	// A writer arriving during COMMIT cannot turn a storage failure into a retry.
	if err := tx.Commit(); err != nil {
		return err
	}
	destination.constantInputCounter(destination.viewGen).Add(1)
	return nil
}
