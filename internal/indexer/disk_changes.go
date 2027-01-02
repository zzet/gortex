package indexer

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// DiskChangeKind says how a file on disk differs from the index.
type DiskChangeKind string

const (
	DiskFileAdded    DiskChangeKind = "added"
	DiskFileModified DiskChangeKind = "modified"
	DiskFileDeleted  DiskChangeKind = "deleted"
)

// DiskChange is one file whose state on disk is not the indexed one.
type DiskChange struct {
	Path string // relative to the root, with forward slashes
	Kind DiskChangeKind
}

// ErrNoFileRecords reports an index that holds no file records to compare with.
var ErrNoFileRecords = errors.New("the index has no file records")

// DiskChanges compares the files under the root with the last published index.
// It covers the files the index would hold, sorted by path, and writes nothing.
//
// The index keeps the modification time of each file and a hash of its text,
// not the text. A file whose time is unchanged counts as unchanged. One whose
// time differs is read and compared by hash, so a touched or rewritten file
// with the same text is not reported. A file without a stored hash, such as
// some manifests, is compared by time alone.
func (idx *Indexer) DiskChanges(ctx context.Context) ([]DiskChange, error) {
	root := idx.rootPath
	if root == "" {
		return nil, ErrNoFileRecords
	}
	rows, err := idx.fileRecords(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNoFileRecords
	}
	mtimes := idx.FileMtimes()

	var changes []DiskChange
	onDisk := make(map[string]bool, len(mtimes))
	err = idx.walkDisk(root, root, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if adm := idx.admitFileInOpenDir(root, path, -1, d.Type()); !adm.admit && !adm.manifest {
			return nil
		}
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil // removed during the walk: the pass below reports it
		}
		if err != nil {
			return err
		}
		rel := idx.relKey(path)
		onDisk[rel] = true
		row, hashed := rows[rel]
		mtime, known := mtimes[rel]
		switch {
		case !known && !hashed:
			changes = append(changes, DiskChange{rel, DiskFileAdded})
		case known && mtime == info.ModTime().UnixNano():
		case hashed && idx.sameIndexedText(path, rel, info, row):
		default:
			changes = append(changes, DiskChange{rel, DiskFileModified})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	gone := func(rel string) {
		if onDisk[rel] {
			return
		}
		onDisk[rel] = true // in both maps, but reported once
		// A file that is there but no longer admitted was excluded, not deleted.
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); errors.Is(err, fs.ErrNotExist) {
			changes = append(changes, DiskChange{rel, DiskFileDeleted})
		}
	}
	for rel := range rows {
		gone(rel)
	}
	for rel := range mtimes {
		gone(rel)
	}
	slices.SortFunc(changes, func(a, b DiskChange) int { return strings.Compare(a.Path, b.Path) })
	return changes, nil
}

// fileRecords returns the published content records of the repository, keyed by
// path relative to the root. Rows without a hash are left out.
func (idx *Indexer) fileRecords(ctx context.Context) (map[string]graph.FileMetaRow, error) {
	var rows []graph.FileMetaRow
	var err error
	switch reader := idx.graph.(type) {
	case interface {
		FileMetasForRepoContext(context.Context, string) ([]graph.FileMetaRow, error)
	}:
		rows, err = reader.FileMetasForRepoContext(ctx, idx.repoPrefix)
	case graph.FileMetaReader:
		rows, err = reader.FileMetasForRepo(idx.repoPrefix)
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]graph.FileMetaRow, len(rows))
	for _, row := range rows {
		if rel, ok := idx.graphPathRelKey(row.FilePath); ok && row.ContentHash != "" {
			out[rel] = row
		}
	}
	return out, nil
}

// sameIndexedText reports whether the file still has the text row describes. A
// file over the size limit is not read: the index never holds such text.
func (idx *Indexer) sameIndexedText(path, rel string, info fs.FileInfo, row graph.FileMetaRow) bool {
	if limit := idx.config.MaxFileSize; limit > 0 && info.Size() > limit {
		return false
	}
	src, err := readFileWithinRoot(idx.rootPath, path)
	if err != nil {
		return false
	}
	src = idx.transforms.run(rel, src)
	return len(src) == row.Size && contentHashForSource(src) == row.ContentHash
}
