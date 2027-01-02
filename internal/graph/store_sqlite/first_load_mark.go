package store_sqlite

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zzet/gortex/internal/platform"
)

// The first index of an empty store is written at synchronous=OFF. The system
// still has every write if only this process dies, but a power cut can leave
// any part of the file behind, and SQLite doesn't notice most of the damage.
//
// So a mark with the id of the boot lies next to the store, on disk before the
// first unsynced write, until a checkpoint has synced everything. The end of
// the index is a second file, because rewriting the mark could be interrupted
// and leave it saying the wrong thing. If the machine has restarted during an
// incomplete index, the store is rebuilt. In every other case the store stays,
// and the log says what may be wrong with it.

// firstLoadBootID and firstLoadSameBoot are variables only for the tests.
var (
	firstLoadBootID   = platform.BootID
	firstLoadSameBoot = platform.SameBoot
)

// ErrFirstLoadLost is returned by Open when a restart of the machine cut off
// the first index of a store and the caller did not pass WithRebuild.
var ErrFirstLoadLost = errors.New("store_sqlite: the machine restarted while the first index was being written, and the store must be rebuilt")

const (
	firstLoadMarkSuffix = ".first-load"
	firstLoadDoneSuffix = ".first-load-done"

	firstLoadUnknownBoot = "unknown"
)

// The files lie next to the database file, also if the store was opened with a
// file: URI. Open needs them before there is a connection to ask for the path.
func firstLoadMarkPath(dbPath string) string {
	return sqliteWALFallbackPath(dbPath) + firstLoadMarkSuffix
}

func firstLoadDonePath(dbPath string) string {
	return sqliteWALFallbackPath(dbPath) + firstLoadDoneSuffix
}

// markFirstLoad puts the mark on disk. It holds the boot and the schema version,
// since a damaged store may not be able to tell its own.
func markFirstLoad(dbPath string) error {
	boot, err := firstLoadBootID()
	if err != nil {
		boot = firstLoadUnknownBoot
	}
	// Left over from an earlier index, it would speak for this one.
	if err := removeIfPresent(firstLoadDonePath(dbPath)); err != nil {
		return err
	}
	return writeFirstLoadFile(firstLoadMarkPath(dbPath), fmt.Sprintf("%s\n%d\n", boot, currentSchemaVersion))
}

func writeFirstLoadFile(path, content string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.WriteString(content)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func removeIfPresent(path string) error {
	if err := platform.RemoveFile(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// removeFirstLoadMark forgets the mark before the note that the index is
// complete. In the other order, a cut in between would leave a complete store
// with the mark of an incomplete one.
func removeFirstLoadMark(dbPath string) error {
	if err := removeIfPresent(firstLoadMarkPath(dbPath)); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(firstLoadMarkPath(dbPath))); err != nil {
		return err
	}
	return removeIfPresent(firstLoadDonePath(dbPath))
}

// firstLoadState is what the mark says about a store.
type firstLoadState struct {
	marked bool
	// lost means that an incomplete index was certainly cut off by a restart of
	// the machine.
	lost bool
	// schema is the version that the lost store was written with.
	schema int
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
	// Any trace of it counts, whatever it holds: it is only created once the
	// index is complete.
	_, err = os.Lstat(firstLoadDonePath(dbPath))
	done := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return firstLoadState{}, fmt.Errorf("sqlite first load mark: %w", err)
	}
	lines := strings.Split(string(content), "\n")
	if len(lines) != 3 || lines[0] == "" || lines[0] == firstLoadUnknownBoot || lines[2] != "" {
		state.doubt = "its first index was interrupted, and the mark doesn't say in which run of the machine"
		return state, nil
	}
	schema, err := strconv.Atoi(lines[1])
	if err != nil {
		state.doubt = "its first index was interrupted, and the mark can't be read"
		return state, nil
	}
	same, err := firstLoadSameBoot(lines[0])
	switch {
	case err != nil:
		state.doubt = fmt.Sprintf("its first index was interrupted, and it is unknown whether the machine has restarted since: %v", err)
	case same:
	case done:
		state.doubt = "the machine restarted before its finished first index was synced to disk"
	default:
		state.lost, state.schema = true, schema
	}
	return state, nil
}

// removeLostFirstLoad deletes the store of a lost first index, unless a newer
// version wrote it. The store may be too damaged to say so itself, and then the
// mark has to.
func removeLostFirstLoad(path string, state firstLoadState, probe storeProbe, probeErr error, supported int) error {
	if probeErr != nil && !isDamagedStoreError(probeErr) {
		return probeErr
	}
	if err := probe.refuseNewer(supported); err != nil {
		return err
	}
	if state.schema > supported {
		return &SchemaTooNewError{Stored: state.schema, Supported: supported}
	}
	log.Printf("store_sqlite: the machine restarted while the first index was being written; rebuilding %s", path)
	if err := removeStoreFiles(path); err != nil {
		return fmt.Errorf("sqlite rebuild: %w", err)
	}
	return nil
}

func isDamagedStoreError(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	code := sqliteErr.Code() & 0xff
	return code == sqlite3.SQLITE_CORRUPT || code == sqlite3.SQLITE_NOTADB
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
	if err := writeFirstLoadFile(firstLoadDonePath(s.dbPath), ""); err != nil {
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
	if err := removeFirstLoadMark(s.dbPath); err != nil {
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
