package mcp

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/platform"
)

// A v2 journal identifies objects, not just paths and bytes. Neither a
// replacement containing the same text nor a reused inode is sufficient.
type physicalBatchID struct {
	File   string `json:"file"`
	Parent string `json:"parent"`
}

type physicalBatchStage struct {
	Name     string `json:"name"`
	Identity string `json:"identity"`
}

const physicalBatchStagePrefix = ".gortex-batch-"

func newPhysicalStageName() string {
	return physicalBatchStagePrefix + rand.Text()[:26]
}

func (s physicalBatchStage) valid() bool {
	return validPhysicalStageName(s.Name) && strings.TrimSpace(s.Identity) != ""
}

func validPhysicalStageName(name string) bool {
	suffix, ok := strings.CutPrefix(name, physicalBatchStagePrefix)
	if !ok || len(suffix) != 26 {
		return false
	}
	for _, c := range suffix {
		if (c < 'A' || c > 'Z') && (c < '2' || c > '7') {
			return false
		}
	}
	return true
}

// Keep both names relative to the same directory handle through the actual
// rename/unlink. Recheck that the handle is still the named parent as well:
// an open directory on Unix may have moved during a retry.
type physicalBatchDirectory struct {
	root     *os.Root
	info     os.FileInfo
	identity string
}

func openPhysicalBatchDirectory(path string) (*physicalBatchDirectory, error) {
	dir := filepath.Dir(path)
	named, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !named.IsDir() || named.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("batch parent is not a directory: %s", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	parent, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	defer parent.Close()
	info, err := parent.Stat()
	if err != nil {
		root.Close()
		return nil, err
	}
	id := gitstate.OpenDirectoryIdentity(parent)
	if id == "" || !os.SameFile(named, info) {
		root.Close()
		return nil, fmt.Errorf("cannot prove batch parent identity: %s", dir)
	}
	return &physicalBatchDirectory{root: root, info: info, identity: id}, nil
}

func (d *physicalBatchDirectory) checkParent(expected string) error {
	named, err := os.Lstat(d.root.Name())
	if err != nil {
		return err
	}
	if d.identity != expected || !named.IsDir() || named.Mode()&os.ModeSymlink != 0 || !os.SameFile(named, d.info) {
		return fmt.Errorf("batch parent changed: %s", d.root.Name())
	}
	return nil
}

func openPhysicalBatchParent(path, parentID string) (*physicalBatchDirectory, error) {
	dir, err := openPhysicalBatchDirectory(path)
	if err != nil {
		return nil, err
	}
	if err := dir.checkParent(parentID); err != nil {
		dir.root.Close()
		return nil, err
	}
	return dir, nil
}

// physicalBatchDirCache reuses one verified parent handle across the files of
// a single proof while still rechecking the named parent around each entry.
type physicalBatchDirCache struct {
	path, parentID string
	dir            *physicalBatchDirectory
}

func (c *physicalBatchDirCache) close() {
	if c.dir != nil {
		_ = c.dir.root.Close()
	}
	c.path, c.parentID, c.dir = "", "", nil
}

func (c *physicalBatchDirCache) open(path, parentID string) (*physicalBatchDirectory, error) {
	dirPath := filepath.Dir(path)
	if c.dir != nil && c.path == dirPath && c.parentID == parentID {
		if err := c.dir.checkParent(parentID); err != nil {
			return nil, err
		}
		return c.dir, nil
	}
	c.close()
	dir, err := openPhysicalBatchParent(path, parentID)
	if err != nil {
		return nil, err
	}
	c.path, c.parentID, c.dir = dirPath, parentID, dir
	return dir, nil
}

type physicalBatchSnapshotPurpose uint8

const (
	physicalBatchInspect physicalBatchSnapshotPurpose = iota
	physicalBatchCapture
	physicalBatchUnlink
)

type physicalBatchSnapshot struct {
	id   string
	info os.FileInfo
	data []byte // original capture only
	hash string // streaming verification only
}

var physicalBatchHashBuffers = sync.Pool{New: func() any { return new([32 << 10]byte) }}

func hashPhysicalBatchFile(f *os.File, size int64) (string, error) {
	scratch := physicalBatchHashBuffers.Get().(*[32 << 10]byte)
	defer physicalBatchHashBuffers.Put(scratch)
	h := sha256.New()
	n, err := io.CopyBuffer(h, io.LimitReader(f, size+1), scratch[:])
	if err != nil {
		return "", err
	}
	if n != size {
		return "", errPhysicalFileMoved
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (d *physicalBatchDirectory) checkName(name string, opened os.FileInfo) error {
	named, err := d.root.Lstat(name)
	if err != nil {
		return err
	}
	if !samePhysicalFileVersion(named, opened) || named.Mode() != opened.Mode() {
		return fmt.Errorf("batch entry changed: %s", name)
	}
	return nil
}

// Require the named regular entry both before opening and after I/O. Capture
// identity and bytes from the same descriptor, never by reopening the path.
func (d *physicalBatchDirectory) snapshot(name string, purpose physicalBatchSnapshotPurpose) (physicalBatchSnapshot, error) {
	named, err := d.root.Lstat(name)
	if err != nil {
		return physicalBatchSnapshot{}, err
	}
	if !named.Mode().IsRegular() {
		return physicalBatchSnapshot{}, fmt.Errorf("%s: %w", name, errNotRegularFile)
	}
	f, err := platform.OpenRootLeaf(d.root, name)
	if err != nil {
		return physicalBatchSnapshot{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return physicalBatchSnapshot{}, err
	}
	if !samePhysicalFileVersion(named, info) || named.Mode() != info.Mode() {
		return physicalBatchSnapshot{}, fmt.Errorf("batch entry changed while opening: %s", name)
	}
	s := physicalBatchSnapshot{id: gitstate.OpenFileIdentity(f), info: info}
	if s.id == "" {
		return physicalBatchSnapshot{}, fmt.Errorf("batch file identity unavailable: %s", name)
	}
	if purpose == physicalBatchCapture {
		s.data, err = readAllSizedBounded(f, info.Size(), 0)
		if err == nil && int64(len(s.data)) != info.Size() {
			err = errPhysicalFileMoved
		}
	} else {
		s.hash, err = hashPhysicalBatchFile(f, info.Size())
	}
	if err != nil {
		return physicalBatchSnapshot{}, err
	}
	if err := d.checkName(name, info); err != nil {
		return physicalBatchSnapshot{}, err
	}
	// A consumed stage can reappear as a hard link to the installed file.
	// Its identity and bytes would match, but the new alias is not ours.
	if purpose == physicalBatchUnlink && !platform.HasSingleLink(f) {
		return physicalBatchSnapshot{}, fmt.Errorf("cannot prove exclusive batch stage: %s", name)
	}
	return s, nil
}

func observePhysicalBatchFile(path string, purpose physicalBatchSnapshotPurpose) (physicalBatchSnapshot, physicalBatchID, error) {
	dir, err := openPhysicalBatchDirectory(path)
	if err != nil {
		return physicalBatchSnapshot{}, physicalBatchID{}, err
	}
	defer dir.root.Close()
	s, err := dir.snapshot(filepath.Base(path), purpose)
	if err != nil {
		return physicalBatchSnapshot{}, physicalBatchID{}, err
	}
	if err := dir.checkParent(dir.identity); err != nil {
		return physicalBatchSnapshot{}, physicalBatchID{}, err
	}
	return s, physicalBatchID{File: s.id, Parent: dir.identity}, nil
}

func readPhysicalBatchFile(path string) ([]byte, os.FileInfo, physicalBatchID, error) {
	s, id, err := observePhysicalBatchFile(path, physicalBatchCapture)
	return s.data, s.info, id, err
}

func inspectPhysicalBatchFile(path string) (physicalBatchID, string, os.FileMode, error) {
	s, id, err := observePhysicalBatchFile(path, physicalBatchInspect)
	if err != nil {
		return physicalBatchID{}, "", 0, err
	}
	return id, s.hash, s.info.Mode().Perm(), nil
}

func (s physicalBatchSnapshot) matches(identity, hash string, mode os.FileMode, allowEmpty bool) bool {
	return s.id == identity && s.info.Mode().Perm() == mode &&
		(s.hash == hash || (allowEmpty && s.info.Size() == 0))
}

func (d *physicalBatchDirectory) verify(name, identity, hash string, mode os.FileMode) (os.FileInfo, error) {
	s, err := d.snapshot(name, physicalBatchInspect)
	if err != nil {
		return nil, err
	}
	if !s.matches(identity, hash, mode, false) {
		return nil, fmt.Errorf("batch entry identity, contents or permissions changed: %s", name)
	}
	return s.info, nil
}

func openPhysicalBatchStageParent(path, parentID, name string) (*physicalBatchDirectory, error) {
	if !validPhysicalStageName(name) || strings.EqualFold(name, filepath.Base(path)) {
		return nil, errors.New("invalid batch stage name")
	}
	return openPhysicalBatchParent(path, parentID)
}

func openPhysicalBatchStage(path, parentID string, stage physicalBatchStage) (*physicalBatchDirectory, error) {
	if strings.TrimSpace(stage.Identity) == "" {
		return nil, errors.New("invalid batch stage identity")
	}
	return openPhysicalBatchStageParent(path, parentID, stage.Name)
}

// Keep the exclusive create handle until the empty identities are durable.
// A stage with a read-only final mode can still be filled through this handle.
func reservePhysicalBatchStage(path, parentID, name string, mode os.FileMode) (physicalBatchStage, *os.File, error) {
	dir, err := openPhysicalBatchStageParent(path, parentID, name)
	if err != nil {
		return physicalBatchStage{}, nil, err
	}
	defer dir.root.Close()
	return reservePhysicalBatchStageIn(dir, path, parentID, name, mode)
}

func reservePhysicalBatchStageIn(dir *physicalBatchDirectory, path, parentID, name string, mode os.FileMode) (physicalBatchStage, *os.File, error) {
	if !validPhysicalStageName(name) || strings.EqualFold(name, filepath.Base(path)) {
		return physicalBatchStage{}, nil, errors.New("invalid batch stage name")
	}
	target, err := dir.root.Lstat(filepath.Base(path))
	if err != nil {
		return physicalBatchStage{}, nil, err
	}
	file, err := dir.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return physicalBatchStage{}, nil, err
	}
	// The identity includes the creation time, so match it before recording.
	err = platform.MatchCreationTime(file, target)
	stage := physicalBatchStage{Name: name, Identity: gitstate.OpenFileIdentity(file)}
	if stage.Identity == "" {
		return physicalBatchStage{}, nil, errors.Join(errors.New("batch stage identity unavailable"), err, file.Close())
	}
	if err == nil {
		err = file.Chmod(mode)
	}
	if err == nil {
		err = dir.checkReservation(parentID, name, file, mode)
	}
	if err != nil {
		// A failed reservation never authorizes removing an entry by name.
		closeErr := file.Close()
		cleanupErr := cleanupPhysicalBatchStage(path, parentID, stage, digestBatchBytes(nil), mode)
		return physicalBatchStage{}, nil, errors.Join(err, closeErr, cleanupErr)
	}
	return stage, file, nil
}

func (d *physicalBatchDirectory) checkReservation(parentID, name string, file *os.File, mode os.FileMode) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	// A hard link added after creation would expose the payload at another name.
	if !info.Mode().IsRegular() || info.Size() != 0 || info.Mode().Perm() != mode || !platform.HasSingleLink(file) {
		return fmt.Errorf("batch reservation changed: %s", name)
	}
	if err := d.checkName(name, info); err != nil {
		return err
	}
	return d.checkParent(parentID)
}

// The caller closes file on every exit. Never reopen the stage for writing.
func fillPhysicalBatchStage(path, parentID string, stage physicalBatchStage, file *os.File, data []byte, mode os.FileMode) error {
	dir, err := openPhysicalBatchStage(path, parentID, stage)
	if err != nil {
		return err
	}
	defer dir.root.Close()
	return fillPhysicalBatchStageIn(dir, parentID, stage, file, data, mode)
}

func fillPhysicalBatchStageIn(dir *physicalBatchDirectory, parentID string, stage physicalBatchStage, file *os.File, data []byte, mode os.FileMode) error {
	if strings.TrimSpace(stage.Identity) == "" || !validPhysicalStageName(stage.Name) {
		return errors.New("invalid batch stage identity")
	}
	if gitstate.OpenFileIdentity(file) != stage.Identity {
		return fmt.Errorf("batch reservation identity changed: %s", stage.Name)
	}
	if err := dir.checkReservation(parentID, stage.Name, file, mode); err != nil {
		return err
	}
	if _, err := file.WriteAt(data, 0); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if _, err := dir.verify(stage.Name, stage.Identity, digestBatchBytes(data), mode); err != nil {
		return err
	}
	return dir.checkParent(parentID)
}

func checkPhysicalBatchStage(path, parentID string, stage physicalBatchStage, hash string, mode os.FileMode) error {
	dir, err := openPhysicalBatchStage(path, parentID, stage)
	if err != nil {
		return err
	}
	defer dir.root.Close()
	if _, err := dir.verify(stage.Name, stage.Identity, hash, mode); err != nil {
		return err
	}
	return dir.checkParent(parentID)
}

func cleanupPhysicalBatchStage(path, parentID string, stage physicalBatchStage, hash string, mode os.FileMode) error {
	return removePhysicalBatchStage(path, parentID, stage, hash, mode, false)
}

// Only before authorization can an owned stage legitimately still be empty.
func cleanupPhysicalBatchReservation(path, parentID string, stage physicalBatchStage, hash string, mode os.FileMode) error {
	return removePhysicalBatchStage(path, parentID, stage, hash, mode, true)
}

var errUnverifiedReservationBytes = errors.New("unverified batch reservation contents")

func removePhysicalBatchStage(path, parentID string, stage physicalBatchStage, hash string, mode os.FileMode, allowEmpty bool) error {
	dir, err := openPhysicalBatchStage(path, parentID, stage)
	if err != nil {
		return err
	}
	defer dir.root.Close()
	err = platform.RemoveFileGuarded(dir.root, stage.Name, func() error {
		s, err := dir.snapshot(stage.Name, physicalBatchUnlink)
		if err != nil {
			return err
		}
		if !s.matches(stage.Identity, hash, mode, allowEmpty) {
			if allowEmpty && s.id == stage.Identity && s.info.Mode().Perm() == mode {
				return fmt.Errorf("%w: %s", errUnverifiedReservationBytes, stage.Name)
			}
			return fmt.Errorf("batch stage identity, contents or permissions changed: %s", stage.Name)
		}
		return dir.checkParent(parentID)
	})
	if errors.Is(err, os.ErrNotExist) {
		return dir.checkParent(parentID)
	}
	return err
}

// Forward and restore differ only in which proven object must occupy each
// name. A returned error can be post-rename: the caller classifies disk state.
func installPhysicalBatchFile(path string, stage physicalBatchStage, expected physicalBatchID, beforeHash, afterHash string, mode os.FileMode, guard func() error) error {
	if guard == nil || expected.File == stage.Identity {
		return errors.New("invalid batch replacement authority")
	}
	dir, err := openPhysicalBatchStage(path, expected.Parent, stage)
	if err != nil {
		return err
	}
	defer dir.root.Close()
	name := filepath.Base(path)
	err = platform.ReplaceFileGuarded(dir.root, stage.Name, name, func() error {
		if err := guard(); err != nil {
			return err
		}
		if err := dir.checkParent(expected.Parent); err != nil {
			return err
		}
		dest, err := dir.verify(name, expected.File, beforeHash, mode)
		if err != nil {
			return err
		}
		if _, err := dir.verify(stage.Name, stage.Identity, afterHash, mode); err != nil {
			return err
		}
		// Don't accept a destination swapped while hashing the stage.
		if err := dir.checkName(name, dest); err != nil {
			return err
		}
		return dir.checkParent(expected.Parent)
	})
	if err != nil {
		return err
	}
	if _, err := dir.verify(name, stage.Identity, afterHash, mode); err != nil {
		return err
	}
	return dir.checkParent(expected.Parent)
}
