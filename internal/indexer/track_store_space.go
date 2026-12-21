package indexer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/platform"
)

// ErrTrackStoreSpace reports that the graph database volume has no space available for a new index.
var ErrTrackStoreSpace = errors.New("indexer: no space available on graph database volume")

// ErrTrackStoreSpaceForecast reports that a new index is forecast to need more
// space than the graph database volume has free. It wraps ErrTrackStoreSpace,
// so every surface that reports exhaustion (the control socket's
// track_store_space code, the CLI, the MCP track outcome) reports it too.
var ErrTrackStoreSpaceForecast = fmt.Errorf("%w: forecast exceeds free space", ErrTrackStoreSpace)

// trackForecastBytesPerSourceByte forecasts the space a first index needs, as
// a multiple of the bytes of source its walk admits. It is deliberately the
// optimistic end of what has been measured, because a false refusal stops a
// user from indexing at all: the forecast refuses only when even the final
// store would not fit beside the reserve.
//
// Measured so far, in store bytes per admitted source byte: about 90 for the
// final store of a cold first index of this repository (38.2 MB of admitted
// source, 3.44 GB store) and about 124 for its peak (store plus a WAL that
// peaked near 1.3 GB); about 64 for the final store and about 500 for the
// peak in the cold index reported in #1820 (2.46 GB store, 19 GB peak) on an
// older release. Repositories less symbol-dense than Go produce smaller
// stores per byte, so the factor takes the lowest final-store figure. The
// write-ahead log's own peak is left to the reserve. Replace it with a
// measured value when one exists.
const trackForecastBytesPerSourceByte = 64

// trackForecastMinimum is the smallest forecast the check refuses on. Below
// it the estimate's error dominates, and an exhausted volume is still refused
// by the zero-free check and reported by daemon health.
const trackForecastMinimum = uint64(256) << 20 // 256 MiB

// trackForecastReserve is the free space a forecast must leave on the volume:
// room for the write-ahead log, which the forecast factor does not cover. It
// matches the floor of daemon health's low-disk threshold, so a track the
// forecast admits does not, by its own forecast, leave the daemon low on disk.
const trackForecastReserve = uint64(1) << 30 // 1 GiB

// checkTrackStoreSpace refuses a new index when the store's volume has no free
// space, or when the index is forecast to need more than the volume has free
// (see trackForecastBytesPerSourceByte). idx is the repository's indexer
// and root its directory: the forecast walks root with idx's own admission
// rules and reads sizes only. A content-source track (no on-disk walk), an
// unreadable free-space figure and a failed walk are unknown inputs, and the
// check admits them. It is a preflight only: a disk-full error during the
// index is still reported as itself.
func (mi *MultiIndexer) checkTrackStoreSpace(ctx context.Context, idx *Indexer, root string, content source.ContentSource) error {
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
	// An unreadable free-space figure is unknown: no refusal on it.
	if err != nil {
		return nil
	}
	if available == 0 {
		return fmt.Errorf("%w (%s); free disk space and retry", ErrTrackStoreSpace, dir)
	}
	if idx == nil || root == "" || content != nil {
		return nil
	}
	refuseAt := trackForecastRefusalSourceBytes(available)
	sourceBytes, err := trackForecastSourceBytes(ctx, idx, root, refuseAt)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		if mi.logger != nil {
			mi.logger.Warn("indexer: disk forecast skipped; the source walk failed",
				zap.String("path", root), zap.Error(err))
		}
		return nil
	}
	if sourceBytes < refuseAt {
		return nil
	}
	needed := sourceBytes * trackForecastBytesPerSourceByte
	return fmt.Errorf("%w (%s): indexing %s is forecast to need at least %s plus a %s reserve, %s available; free disk space and retry",
		ErrTrackStoreSpaceForecast, dir, root, forecastBytes(needed), forecastBytes(trackForecastReserve), forecastBytes(available))
}

// trackForecastRefusalSourceBytes is the smallest admitted source size whose
// forecast is refused with available bytes free: the forecast must reach
// trackForecastMinimum, and the forecast plus the reserve must exceed what is
// free.
func trackForecastRefusalSourceBytes(available uint64) uint64 {
	minimum := (trackForecastMinimum + trackForecastBytesPerSourceByte - 1) / trackForecastBytesPerSourceByte
	if available <= trackForecastReserve {
		return minimum
	}
	return max(minimum, (available-trackForecastReserve)/trackForecastBytesPerSourceByte+1)
}

// errForecastWalkDone stops the forecast walk once the admitted bytes reach
// the refusal size: the rest of the tree cannot change the answer.
var errForecastWalkDone = errors.New("indexer: forecast walk reached the refusal size")

// trackForecastSourceBytes sums the sizes of the files idx's index walk would
// admit under root, stopping once the sum reaches stopAt. It stats entries and
// reads no content beyond what language detection reads.
func trackForecastSourceBytes(ctx context.Context, idx *Indexer, root string, stopAt uint64) (uint64, error) {
	var total uint64
	err := idx.walkDisk(root, root, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil || d == nil || d.IsDir() {
			// An unreadable entry is skipped, as the index walk skips it;
			// walkDisk has already pruned the excluded directories.
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if adm := idx.admitFileInOpenDir(root, path, info.Size(), info.Mode()); !adm.admit {
			return nil
		}
		if info.Size() > 0 {
			total += uint64(info.Size())
		}
		if total >= stopAt {
			return errForecastWalkDone
		}
		return nil
	})
	if errors.Is(err, errForecastWalkDone) {
		return total, nil
	}
	return total, err
}

// forecastBytes renders a byte count for the refusal message.
func forecastBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}
