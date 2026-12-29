package store_sqlite

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/gofrs/flock"
)

// ErrStoreInUse means Open found an upgrade that needs the store to itself, and
// could not have it. The store is unchanged, or as an earlier start left it.
var ErrStoreInUse = errors.New("the sqlite store has to be upgraded, and another process is using it: stop that process, then try again")

// lockStoreForUpgrade gives Open the store lock while it upgrades a store whose
// graph tables have to be converted. A caller that passes WithRebuild holds the
// lock already. probe is read again once the lock is held, because its previous
// holder may have changed the store.
func lockStoreForUpgrade(probe *storeProbe, current int, migrations []schemaMigration, o openOptions) (unlock func(), err error) {
	unlock = func() {}
	converts := func() bool {
		if !probe.exists || probe.stored <= 0 {
			return false
		}
		for _, step := range planSchemaMigrationWith(probe.from(), current, migrations).inPlace {
			if step.convertsGraph {
				return true
			}
		}
		return false
	}
	if o.allowRebuild || !converts() {
		return unlock, nil
	}
	lock := flock.New(probe.filename + ".lock")
	held, err := lock.TryLock()
	if err != nil {
		return unlock, fmt.Errorf("lock the store for its upgrade: %w", err)
	}
	if !held {
		return unlock, ErrStoreInUse
	}
	fresh, err := probeStoreSchema(probe.filename)
	if err == nil {
		err = fresh.refuseNewer(current)
	}
	if err != nil {
		return unlock, errors.Join(err, lock.Unlock())
	}
	fresh.uri, fresh.locked = probe.uri, true
	*probe = fresh
	return func() { _ = lock.Unlock() }, nil
}

// GraphConversionError means the conversion of the graph tables failed for a
// reason that will not go away by itself, such as a damaged store. The store
// already carries the new version, so what is left is said here.
type GraphConversionError struct {
	Path     string
	From, To int
	Backup   string // the copy taken before the upgrade, or empty
	Err      error
}

// Summary is Error without the cause, whose text can quote the database.
func (e *GraphConversionError) Summary() string {
	text := fmt.Sprintf("converting the graph tables of %s from schema v%d to v%d failed, and the store cannot be used until that is done. "+
		"Start again to retry. If it fails the same way, the store has to be deleted and the repositories indexed again", e.Path, e.From, e.To)
	if e.Backup == "" {
		return text + "; there is no backup of it"
	}
	return text + fmt.Sprintf("; the release that wrote it can still open the backup %s", e.Backup)
}

func (e *GraphConversionError) Error() string {
	return e.Summary() + fmt.Sprintf(" (cause: %v)", e.Err)
}

func (e *GraphConversionError) Unwrap() error { return e.Err }

// graphConversionError explains why a conversion stopped, unless err already
// says what to do: a full disk, a stop, or another process.
func graphConversionError(err error, path string, from, to int) error {
	if errors.Is(err, ErrInsufficientUpgradeSpace) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrStoreInUse) || errors.Is(err, errGraphConversionMoved) || isSQLiteBusyErr(err) {
		return err
	}
	failure := &GraphConversionError{Path: path, From: from, To: to, Err: err}
	if backup := UpgradeBackupPath(path, from); path != "" {
		if _, statErr := os.Stat(backup); statErr == nil {
			failure.Backup = backup
		}
	}
	return failure
}
