package store_sqlite

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/platform"
)

// The first index of an empty store is written at synchronous=OFF. The system
// still has every write if only this process dies, but a power cut can leave
// any part of the file behind, and SQLite doesn't notice most of the damage.
//
// So a mark with the id of the boot lies next to the store, on disk before the
// first unsynced write, until a checkpoint has synced everything. Once the
// index is complete, the mark says that too. If the machine has restarted
// during an incomplete index, the store is rebuilt. In every other case the
// store stays, and the log says what may be wrong with it.

// firstLoadBootID and firstLoadSameBoot are variables only for the tests.
var (
	firstLoadBootID   = platform.BootID
	firstLoadSameBoot = platform.SameBoot
)

// ErrFirstLoadLost is returned by Open when a restart of the machine cut off
// the first index of a store and the caller did not pass WithRebuild.
var ErrFirstLoadLost = errors.New("store_sqlite: the machine restarted while the first index was being written, and the store must be rebuilt")

func firstLoadMarkPath(dbPath string) string { return dbPath + ".first-load" }

const (
	firstLoadUnknownBoot = "unknown"
	firstLoadFinished    = "finished"
)

// markFirstLoad puts the mark on disk. Writing it again with finished says that
// the store is complete and only not synced yet.
func markFirstLoad(dbPath string, finished bool) error {
	content, err := firstLoadBootID()
	if err != nil {
		content = firstLoadUnknownBoot
	}
	if finished {
		content += "\n" + firstLoadFinished
	}
	path := firstLoadMarkPath(dbPath)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.WriteString(content + "\n")
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// firstLoadState is what the mark says about a store.
type firstLoadState struct {
	marked bool
	// lost means that an incomplete index was certainly cut off by a restart of
	// the machine.
	lost bool
	// doubt is why the store may be damaged when that isn't certain.
	doubt string
}

func checkFirstLoadMark(dbPath string) (firstLoadState, error) {
	if isMemoryPath(dbPath) {
		return firstLoadState{}, nil
	}
	content, err := os.ReadFile(firstLoadMarkPath(dbPath))
	if errors.Is(err, fs.ErrNotExist) {
		return firstLoadState{}, nil
	}
	if err != nil {
		return firstLoadState{}, fmt.Errorf("sqlite first load mark: %w", err)
	}
	state := firstLoadState{marked: true}
	boot, rest, complete := strings.Cut(string(content), "\n")
	if !complete || boot == "" || boot == firstLoadUnknownBoot {
		state.doubt = "its first index was interrupted, and the mark doesn't say in which run of the machine"
		return state, nil
	}
	same, err := firstLoadSameBoot(boot)
	switch {
	case err != nil:
		state.doubt = fmt.Sprintf("its first index was interrupted, and it is unknown whether the machine has restarted since: %v", err)
	case same:
	case strings.TrimSpace(rest) == "":
		state.lost = true
	default:
		state.doubt = "the machine restarted before its finished first index was synced to disk"
	}
	return state, nil
}

// markFirstLoadFinished notes that the index is complete. It does nothing while
// a window is still open, as in a FlushBulk inside a coordinated load.
func (s *Store) markFirstLoadFinished() {
	if !s.firstLoadMarked.Load() {
		return
	}
	if err := s.lockForFirstLoad(context.Background()); err != nil {
		return
	}
	defer s.writeMu.Unlock()
	if !s.firstLoadMarked.Load() || s.bulkConn != nil || s.coordinatedBulkLoad {
		return
	}
	if err := markFirstLoad(s.dbPath, true); err != nil {
		log.Printf("store_sqlite: first load mark: %v", err)
	}
}

// lockForFirstLoad takes the write gate without waiting for a checkpoint at the
// bound of the log, because its callers lead to that checkpoint.
func (s *Store) lockForFirstLoad(ctx context.Context) error {
	return s.writeMu.LockContext(context.WithValue(ctx, durabilityCheckpointKey{}, true))
}

// settleFirstLoad syncs what the first index wrote and then removes the mark.
// It does nothing while the index is still being written, or without a mark. If
// readers hold the checkpoint back, the mark stays and the checkpoint loop
// calls this again. The mode is that of the checkpoint: "TRUNCATE" where the
// log was empty before, "PASSIVE" where readers must not be waited for.
func (s *Store) settleFirstLoad(ctx context.Context, mode string) error {
	if !s.firstLoadMarked.Load() {
		return nil
	}
	if err := s.lockForFirstLoad(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	if s.bulkConn != nil || s.coordinatedBulkLoad {
		return nil
	}
	// SQLite syncs the database file only at the end of a checkpoint that
	// copies something, and the bulk writer's own checkpoints may have copied
	// everything without a sync. Writing the version again adds one page.
	version, err := readUserVersion(s.writerDB)
	if err != nil {
		return err
	}
	if _, err := s.writerDB.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		return err
	}
	if _, err := s.checkpointWALOnce(ctx, mode); err != nil {
		return err
	}
	if err := platform.RemoveFile(firstLoadMarkPath(s.dbPath)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s.firstLoadMarked.Store(false)
	return nil
}

func (s *Store) settleFirstLoadWithin(mode string) {
	ctx, cancel := context.WithTimeout(context.Background(), bulkFinalCheckpointTimeout)
	defer cancel()
	if err := s.settleFirstLoad(ctx, mode); err != nil && !errors.Is(err, errSQLiteCheckpointIncomplete) {
		log.Printf("store_sqlite: first index not synced yet: %v", err)
	}
}
