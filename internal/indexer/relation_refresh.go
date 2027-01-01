package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zzet/gortex/internal/graph"
)

// refreshRelations joins the same incremental pass as the watcher and janitor.
// A request can arrive before a save or ref notification. A point refresh of
// the target would miss newly added callers, including transitive ones.
func (mi *MultiIndexer) refreshRelations(ctx context.Context, idx *Indexer, paths []string, w *Watcher) error {
	mi.mu.RLock()
	meta, current := mi.repos[idx.repoPrefix], mi.indexers[idx.repoPrefix]
	mi.mu.RUnlock()
	if meta == nil || current != idx {
		return errRepositoryMutationCoordinatorClosed
	}
	lane, ok := mi.repositoryMutationCoordinatorForSnapshot(idx.repoPrefix, meta, idx)
	if !ok {
		return errRepositoryMutationCoordinatorClosed
	}
	canonical, err := canonicalRepositoryMutationPaths(meta.RootPath, paths)
	if err != nil {
		return err
	}
	if _, err := lane.reconcileRelations(ctx, canonical, w); err != nil {
		return err
	}
	if idx.owesResolution() {
		return fmt.Errorf("resolution still pending for %q", idx.repoPrefix)
	}
	return nil
}

// validateRelationSources checks the generation-zero files against disk while
// the reader still holds its accepted source pins. Mtimes alone cannot prove
// this: a checkout or editor can replace a file and preserve its timestamp.
func (idx *Indexer) validateRelationSources(ctx context.Context) (*relationInventory, error) {
	reader, ok := idx.graph.(interface {
		FileMetasForRepoContext(context.Context, string) ([]graph.FileMetaRow, error)
	})
	if !ok {
		return nil, fmt.Errorf("no accepted source inventory for %q", idx.repoPrefix)
	}
	rows, err := reader.FileMetasForRepoContext(ctx, idx.repoPrefix)
	if err != nil {
		return nil, err
	}
	files := make(map[string]*graph.FileMetaRow, len(rows))
	for i := range rows {
		files[rows[i].FilePath] = &rows[i]
	}
	root := idx.RootPath()
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	gate := idx.newContentAdmissionGate()
	untracked := idx.newUntrackedAssetGate(ctx, root)
	inventory := &relationInventory{directories: make(map[string]struct{})}
	err = idx.walkDisk(root, root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			inventory.record(path, idx.relKey(path), d)
			return nil
		}
		adm := idx.admitFileInOpenDir(root, path, -1, d.Type())
		if !adm.admit && !adm.manifest {
			return nil
		}
		rel := idx.relKey(path)
		inventory.record(path, rel, d)
		key := idx.prefixPath(rel)
		row := files[key]
		if row == nil {
			// Contract manifests and deliberately skipped assets have no
			// parsed source rows. An unobserved source is not a skip.
			if adm.manifest && !idx.IsStale(rel) {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			_, omitted := gate.skip(adm.lang, info.Size())
			_, ignored := untracked.skip(adm.lang, path)
			if omitted || ignored || idx.config.MaxFileSize > 0 && info.Size() > idx.config.MaxFileSize {
				return nil
			}
			return errFileVersionChanged
		}
		if err := idx.validateRelationFile(dir, rel, row, d.Type()); err != nil {
			return err
		}
		delete(files, key)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(files) != 0 || idx.owesResolution() {
		return nil, errFileVersionChanged
	}
	return inventory, ctx.Err()
}

// A dirty frontier is the union of all path notifications since the last
// disk proof, not a walk of the requested symbol's old incoming edges.
func (idx *Indexer) validateRelationDelta(ctx context.Context, paths []string) error {
	if len(paths) == 0 {
		return ctx.Err()
	}
	reader, ok := idx.graph.(fileMetaPathContextReader)
	if !ok {
		_, err := idx.validateRelationSources(ctx)
		return err
	}
	keys := make([]string, len(paths))
	for i, rel := range paths {
		keys[i] = idx.prefixPath(rel)
	}
	rows, err := reader.FileMetasByPathsContext(ctx, idx.repoPrefix, keys)
	if err != nil {
		return err
	}
	dir, err := os.OpenRoot(idx.rootPath)
	if err != nil {
		return err
	}
	defer dir.Close()
	for i, rel := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, found := rows[keys[i]]
		info, err := dir.Lstat(filepath.FromSlash(rel))
		if errors.Is(err, os.ErrNotExist) {
			if found || idx.IsTracked(rel) || len(idx.graph.GetFileNodes(keys[i])) != 0 {
				return errFileVersionChanged
			}
			continue
		}
		if err != nil {
			return err
		}
		if !found || !info.Mode().IsRegular() {
			// Skips, manifests, symlinks and admission rules need the full census.
			_, err := idx.validateRelationSources(ctx)
			return err
		}
		if err := idx.validateRelationFile(dir, rel, &row, info.Mode()); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (idx *Indexer) validateRelationFile(dir *os.Root, rel string, row *graph.FileMetaRow, mode os.FileMode) error {
	if !mode.IsRegular() || row.ContentHash == "" || idx.IsStale(rel) {
		return errFileVersionChanged
	}
	src, err := dir.ReadFile(filepath.FromSlash(rel))
	if err != nil {
		return err
	}
	hash, size, safe := idx.CoordinateSafeContentIdentity(rel, idx.prefixPath(rel), src)
	if !safe || size != row.Size || hash != row.ContentHash {
		return errFileVersionChanged
	}
	return nil
}
