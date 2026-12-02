package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrGenerationCopyYielded means the entire copy transaction has rolled back
// and released its writer. It is not cancellation of the caller's build.
var ErrGenerationCopyYielded = errors.New("store_sqlite: generation copy yielded to queued writer")

func (s *Store) withInitialCopyTx(ctx context.Context, destination *Store, fn func(context.Context, *sql.Tx) error) error {
	return s.withInitialCopyRetryTx(ctx, destination, nil, fn)
}

func (s *Store) withInitialCopyRetryTx(ctx context.Context, destination *Store, previous error, fn func(context.Context, *sql.Tx) error) error {
	return s.withInitialCopyRetryBudget(ctx, destination, previous, initialCopyWALLimit, fn)
}

func (s *Store) withInitialCopyRetryBudget(ctx context.Context, destination *Store, previous error, limit int64, fn func(context.Context, *sql.Tx) error) (copyErr error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	// All inner defers (including rollback) finish first. Close the matching
	// bulk window before handing the writer to post-copy or foreground writes.
	// Otherwise its checkpoint lease needlessly covers post-copy writes.
	defer func() {
		finish, closeErr := s.endGenerationBulkLoadLocked(destination.viewGen)
		s.writeMu.Unlock()
		finish()
		if closeErr != nil {
			// Never retry a yield beside an unsuccessfully closed bulk owner.
			copyErr = fmt.Errorf("initial copy (%v), bulk close failed: %w", copyErr, closeErr)
		}
	}()
	// Recheck after acquiring the writer: a foreground write may have consumed
	// headroom since the builder checked it before/after retry backoff.
	if previous != nil {
		if err := s.checkGenerationCopyRetry(previous, limit); err != nil {
			return err
		}
	}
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
					cancel(fmt.Errorf("%w: %d waiting", ErrGenerationCopyYielded, queued))
					return
				}
			}
		}
	}()
	defer func() { close(stop); <-joined }()
	budget := &initialCopyBudget{}
	cause := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(context.Cause(step), ErrGenerationCopyYielded) {
			return &initialCopyYield{cause: context.Cause(step), written: budget.written}
		}
		return err
	}
	conn, release, err := s.activeWriteConnLocked(step)
	if err != nil {
		return cause(err)
	}
	defer release()
	unobserve, err := s.observeInitialCopyWAL(conn, budget)
	if err != nil {
		return err
	}
	defer unobserve()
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
	if err := step.Err(); err != nil {
		return cause(err)
	}
	if err := tx.Commit(); err != nil {
		// Commit uses the detached transaction lifetime. A queued writer may
		// cancel step meanwhile, but cannot turn a real commit failure into
		// a retryable yield (and hide disk-full or I/O errors).
		return err
	}
	destination.constantInputCounter(destination.viewGen).Add(1)
	return nil
}
