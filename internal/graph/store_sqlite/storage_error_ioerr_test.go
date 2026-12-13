package store_sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	sqlite "modernc.org/sqlite"
	sqlvfs "modernc.org/sqlite/vfs"
)

// A full volume does not always reach the store as SQLITE_FULL. SQLite reports
// a failed truncate, sync or write as an I/O error whatever its cause, and on
// Windows a disk that runs out of space during a WAL or journal resize arrives
// as SQLITE_IOERR_TRUNCATE. The legacy Store methods turn driver failures into
// panics, and the watcher, index and repository-mutation boundaries recover
// only a *StorageError payload: an I/O error that panics as anything else
// takes the daemon down.

// ioFaultVFS is an in-memory SQLite file system whose truncate can be made to
// fail, so the driver itself produces a genuine SQLITE_IOERR_TRUNCATE.
type ioFaultVFS struct {
	mu           sync.Mutex
	files        map[string]*ioFaultFile
	failTruncate atomic.Bool
}

func (v *ioFaultVFS) Open(name string, flags sqlvfs.OpenFlag) (sqlvfs.File, sqlvfs.OpenFlag, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f, ok := v.files[name]
	switch {
	case ok && flags&sqlvfs.OpenCreate != 0 && flags&sqlvfs.OpenExclusive != 0:
		return nil, 0, fs.ErrExist
	case !ok && flags&sqlvfs.OpenCreate == 0:
		return nil, 0, fs.ErrNotExist
	case !ok:
		f = &ioFaultFile{owner: v}
		v.files[name] = f
	}
	return f, flags, nil
}

func (v *ioFaultVFS) Delete(name string, _ bool) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.files[name]; !ok {
		return fs.ErrNotExist
	}
	delete(v.files, name)
	return nil
}

func (v *ioFaultVFS) Access(name string, _ sqlvfs.AccessFlag) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	_, ok := v.files[name]
	return ok, nil
}

func (v *ioFaultVFS) FullPathname(name string) (string, error) { return name, nil }

type ioFaultFile struct {
	owner *ioFaultVFS
	mu    sync.Mutex
	data  []byte
}

func (f *ioFaultFile) ReadAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *ioFaultFile) WriteAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if end := off + int64(len(p)); end > int64(len(f.data)) {
		f.data = append(f.data, make([]byte, end-int64(len(f.data)))...)
	}
	return copy(f.data[off:], p), nil
}

func (f *ioFaultFile) Truncate(size int64) error {
	if f.owner.failTruncate.Load() {
		return errors.New("injected: there is not enough space on the disk")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if size < int64(len(f.data)) {
		f.data = f.data[:size]
	} else {
		f.data = append(f.data, make([]byte, size-int64(len(f.data)))...)
	}
	return nil
}

func (f *ioFaultFile) Sync(sqlvfs.SyncFlag) error { return nil }
func (f *ioFaultFile) Close() error               { return nil }

func (f *ioFaultFile) Size() (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return int64(len(f.data)), nil
}

// realSQLiteTruncateIOError provokes SQLITE_IOERR_TRUNCATE from the driver: in
// journal_mode=TRUNCATE a commit truncates the rollback journal, and the
// injected failure makes that truncate refuse, as a full Windows volume does.
func realSQLiteTruncateIOError(t *testing.T) error {
	t.Helper()
	v := &ioFaultVFS{files: map[string]*ioFaultFile{}}
	name, fsys, err := sqlvfs.Register(v)
	if err != nil {
		t.Fatalf("register fault VFS: %v", err)
	}
	t.Cleanup(func() { _ = fsys.Close() })
	db, err := sql.Open("sqlite", "file:ioerr.db?vfs="+name)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	var mode string
	if err := db.QueryRow(`PRAGMA journal_mode=TRUNCATE`).Scan(&mode); err != nil || mode != "truncate" {
		t.Fatalf("journal mode: got %q err=%v", mode, err)
	}
	if _, err := db.Exec(`CREATE TABLE probe(x INTEGER)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO probe VALUES (1)`); err != nil {
		t.Fatalf("healthy write: %v", err)
	}
	v.failTruncate.Store(true)
	_, err = db.Exec(`INSERT INTO probe VALUES (2)`)
	if err == nil {
		t.Fatal("the failing truncate never reached a commit, so this fixture proves nothing")
	}
	return err
}

// TestAnIOErrorFromAFullVolumePanicsAsAStorageError pins the legacy write
// gate for the I/O-error form of a full volume: panicOnFatal must panic with a
// *StorageError, the one payload every recovery boundary converts into an
// error, and the readiness wording must name the I/O failure.
//
// Revert-red: drop the isSQLiteIOFailure arm from panicOnFatal and the panic
// payload is a plain wrapped error, which StorageErrorFromPanic refuses and
// the watcher's guard re-panics.
func TestAnIOErrorFromAFullVolumePanicsAsAStorageError(t *testing.T) {
	cause := realSQLiteTruncateIOError(t)
	var driverErr *sqlite.Error
	if !errors.As(cause, &driverErr) || driverErr.Code()&0xff != 10 {
		t.Fatalf("fixture did not produce a driver I/O error: %T %v", cause, cause)
	}
	t.Logf("driver code %d: %v", driverErr.Code(), cause)

	for _, err := range []error{cause, fmt.Errorf("add batch: %w", cause)} {
		recovered := captureStorageEmissionPanic(func() { panicOnFatal(err) })
		if recovered == nil {
			t.Fatalf("panicOnFatal returned on a driver I/O error: %v", err)
		}
		storageErr, ok := StorageErrorFromPanic(recovered)
		if !ok {
			t.Fatalf("panic payload %T (%v) is not a *StorageError, so recovery boundaries re-panic it", recovered, recovered)
		}
		if !errors.Is(storageErr, cause) {
			t.Fatalf("storage error lost its driver cause: %v", storageErr)
		}
		if reason := SafeStorageFailureReason(storageErr); !strings.Contains(reason, "SQLite code 10") {
			t.Fatalf("readiness reason %q does not name the I/O failure", reason)
		}
	}
}
