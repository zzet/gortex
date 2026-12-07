package indexer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/platform"
)

// ErrTrackStoreSpace reports that the graph database volume has no space available for a new index.
var ErrTrackStoreSpace = errors.New("indexer: no space available on graph database volume")

func (mi *MultiIndexer) checkTrackStoreSpace(ctx context.Context) error {
	store, ok := mi.graph.(*store_sqlite.Store)
	if !ok {
		return nil
	}
	path, err := store.MainDatabasePath(ctx)
	if err == nil && path != "" {
		// SQLite can report the final link's name instead of its target. The
		// two files' parent directories can be on different volumes.
		path, err = filepath.EvalSymlinks(path)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil || path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	probe := mi.trackDiskAvail
	if probe == nil {
		probe = platform.DiskAvailBytes
	}
	available, err := probe(dir)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// An unreadable free-space figure is unknown. Refuse only confirmed exhaustion.
	if err == nil && available == 0 {
		return fmt.Errorf("%w (%s); free disk space and retry", ErrTrackStoreSpace, dir)
	}
	return nil
}
