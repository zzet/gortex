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

func (s physicalBatchStage) valid() bool {
	suffix, ok := strings.CutPrefix(s.Name, physicalBatchStagePrefix)
	if !ok || len(suffix) != 26 || strings.TrimSpace(s.Identity) == "" {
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
func (d *physicalBatchDirectory) snapshot(name string, capture bool) (physicalBatchSnapshot, error) {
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
	if capture {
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
	return s, nil
}

func observePhysicalBatchFile(path string, capture bool) (physicalBatchSnapshot, physicalBatchID, error) {
	dir, err := openPhysicalBatchDirectory(path)
	if err != nil {
		return physicalBatchSnapshot{}, physicalBatchID{}, err
	}
	defer dir.root.Close()
	s, err := dir.snapshot(filepath.Base(path), capture)
	if err != nil {
		return physicalBatchSnapshot{}, physicalBatchID{}, err
	}
	if err := dir.checkParent(dir.identity); err != nil {
		return physicalBatchSnapshot{}, physicalBatchID{}, err
	}
	return s, physicalBatchID{File: s.id, Parent: dir.identity}, nil
}

func readPhysicalBatchFile(path string) ([]byte, os.FileInfo, physicalBatchID, error) {
	s, id, err := observePhysicalBatchFile(path, true)
	return s.data, s.info, id, err
}

func inspectPhysicalBatchFile(path string) (physicalBatchID, string, os.FileMode, error) {
	s, id, err := observePhysicalBatchFile(path, false)
	if err != nil {
		return physicalBatchID{}, "", 0, err
	}
	return id, s.hash, s.info.Mode().Perm(), nil
}

func (d *physicalBatchDirectory) verify(name, identity, hash string, mode os.FileMode) (os.FileInfo, error) {
	s, err := d.snapshot(name, false)
	if err != nil {
		return nil, err
	}
	if s.id != identity || s.hash != hash || s.info.Mode().Perm() != mode {
		return nil, fmt.Errorf("batch entry identity, contents or permissions changed: %s", name)
	}
	return s.info, nil
}

// Stage exclusively in the pinned, existing parent. The transaction syncs
// distinct directories together before making the stage records durable.
func stagePhysicalBatchFile(path, parentID string, data []byte, mode os.FileMode) (physicalBatchStage, error) {
	dir, err := openPhysicalBatchDirectory(path)
	if err != nil {
		return physicalBatchStage{}, err
	}
	defer dir.root.Close()
	if err := dir.checkParent(parentID); err != nil {
		return physicalBatchStage{}, err
	}
	name := physicalBatchStagePrefix + rand.Text()[:26]
	f, err := dir.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return physicalBatchStage{}, err
	}
	stage := physicalBatchStage{Name: name, Identity: gitstate.OpenFileIdentity(f)}
	if !stage.valid() {
		f.Close()
		return physicalBatchStage{}, errors.New("batch stage identity unavailable")
	}
	var n int
	if err = f.Chmod(mode); err == nil {
		n, err = f.Write(data)
		if err == nil && n != len(data) {
			err = io.ErrShortWrite
		}
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	hash := digestBatchBytes(data[:n])
	if err != nil {
		// A failed write is not a license to unlink by name. A partial
		// stage whose identity, mode or written prefix cannot be proved stays.
		cleanupErr := dir.cleanup(stage, parentID, hash, mode)
		return physicalBatchStage{}, errors.Join(err, cleanupErr)
	}
	if _, err := dir.verify(name, stage.Identity, hash, mode); err != nil {
		return physicalBatchStage{}, err
	}
	if err := dir.checkParent(parentID); err != nil {
		return physicalBatchStage{}, err
	}
	return stage, nil
}

func openPhysicalBatchStage(path, parentID string, stage physicalBatchStage) (*physicalBatchDirectory, error) {
	if !stage.valid() || strings.EqualFold(stage.Name, filepath.Base(path)) {
		return nil, errors.New("invalid batch stage")
	}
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

func (d *physicalBatchDirectory) cleanup(stage physicalBatchStage, parentID, hash string, mode os.FileMode) error {
	err := platform.RemoveFileGuarded(d.root, stage.Name, func() error {
		if _, err := d.verify(stage.Name, stage.Identity, hash, mode); err != nil {
			return err
		}
		return d.checkParent(parentID)
	})
	if errors.Is(err, os.ErrNotExist) {
		return d.checkParent(parentID)
	}
	return err
}

func cleanupPhysicalBatchStage(path, parentID string, stage physicalBatchStage, hash string, mode os.FileMode) error {
	dir, err := openPhysicalBatchStage(path, parentID, stage)
	if err != nil {
		return err
	}
	defer dir.root.Close()
	return dir.cleanup(stage, parentID, hash, mode)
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
