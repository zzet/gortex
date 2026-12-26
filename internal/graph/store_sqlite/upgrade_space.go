package store_sqlite

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"

	"github.com/zzet/gortex/internal/platform"
)

// Free-space precheck for an in-place schema upgrade.
//
// Open runs the pending in-place steps in one transaction with automatic
// checkpoints off, then rebuilds the core and sidecar indexes, so the -wal
// file holds every page they touched until the first checkpoint after Open. A
// step that converts the graph tables is the exception: it runs in short
// transactions and folds the -wal file after each (graph_conversion.go).
// Running out of disk partway leaves a store the next start can continue
// from, but also a daemon that fails the same way until there is space. The
// precheck refuses before the writer connection exists instead, so a store
// the disk cannot upgrade is never touched.
//
// The estimate is deliberately version-agnostic: it reads only the store's
// page counts and whether every pending step is an explicitly additive one,
// so new registry entries need no sizing data of their own.

const (
	// upgradeRewritePercent is the share of live pages a transition is
	// assumed to write when any pending step may reshape graph data (a
	// re-scoped hot index, a backfill). Measured worst case, WAL peak plus
	// main-file growth: 0.56x live upgrading the v21 fixture and 0.46x
	// upgrading a 1.5 GB v21 store a release wrote, against about 1.0x for
	// this share. A step that rebuilds whole graph tables (edges and nodes
	// with their indexes are about 80% of a real store) writes more than
	// that and must raise this share.
	upgradeRewritePercent = 50
	// upgradeConversionPercent is the share of the live pages a chunked graph
	// conversion needs free, scaled by the share of the graph rows it copies.
	// The file hardly grows, because the copies go where the old indexes were;
	// what takes space is the largest index build, once in its sort file and
	// once in the -wal file. Measured on real stores of 1.5 and 5.2 GB: 11 and
	// 12 percent of the live pages at the peak.
	upgradeConversionPercent = 20
	// upgradeAdditiveStepPercent is the share of live pages each explicitly
	// additive step (one that preserves analysis: a single new or reshaped
	// index) is assumed to write, capped at upgradeRewritePercent in total.
	// The three such steps measured wrote 0.016x live each; the largest
	// secondary index of a real store is 7.2% of it, which this share
	// still covers.
	upgradeAdditiveStepPercent = 10
	// upgradeSpaceHeadroom covers what the estimate does not model: the
	// tables and columns schemaSQL adds, the FTS backfills, the analysis
	// invalidation, and the -shm file. It equals journal_size_limit, the
	// WAL size a store keeps between checkpoints anyway.
	upgradeSpaceHeadroom = 64 << 20

	// walFileHeaderBytes is the fixed header at the start of a -wal file;
	// each frame after it carries walFrameHeaderBytes of its own.
	walFileHeaderBytes = 32
)

// ErrInsufficientUpgradeSpace means Open refused a schema upgrade because
// the volume holding the store has less free space than the upgrade needs.
// The store is left exactly as it was.
var ErrInsufficientUpgradeSpace = errors.New("not enough free disk space to upgrade the sqlite store schema")

// InsufficientUpgradeSpaceError names the store, the transition, and both
// byte counts. Callers can match ErrInsufficientUpgradeSpace with errors.Is.
type InsufficientUpgradeSpaceError struct {
	Path      string
	From      int
	To        int
	Need      uint64
	Available uint64
	// Interrupted means the disk filled while the upgrade was running. Need
	// is unknown then; the next start continues from what is already done.
	Interrupted error
}

func (e *InsufficientUpgradeSpaceError) Error() string {
	if e.Interrupted != nil {
		return fmt.Sprintf("%v: the disk filled while upgrading %s from v%d to v%d, %d bytes (%s) available; "+
			"the store is intact and the upgrade continues from where it stopped — free disk space on that volume, then start again",
			ErrInsufficientUpgradeSpace, e.Path, e.From, e.To, e.Available, formatMiB(e.Available))
	}
	return fmt.Sprintf("%v: upgrading %s from v%d to v%d needs %d bytes (%s) free, %d bytes (%s) available; "+
		"the store was not modified — free disk space on that volume or move the store to a larger one, then start again",
		ErrInsufficientUpgradeSpace, e.Path, e.From, e.To, e.Need, formatMiB(e.Need), e.Available, formatMiB(e.Available))
}

func (e *InsufficientUpgradeSpaceError) Unwrap() []error {
	if e.Interrupted == nil {
		return []error{ErrInsufficientUpgradeSpace}
	}
	return []error{ErrInsufficientUpgradeSpace, e.Interrupted}
}

// upgradeSpaceError names a full disk as what stopped an upgrade. Any other
// error is returned unchanged.
func upgradeSpaceError(err error, path string, from, to int) error {
	available, availErr := platform.DiskAvailBytes(filepath.Dir(path))
	// A volume can report running out of space as a plain I/O error.
	full := isSQLiteFullFailure(err) || isSQLiteIOFailure(err) && availErr == nil && available < upgradeSpaceHeadroom
	if !full {
		return err
	}
	return &InsufficientUpgradeSpaceError{Path: path, From: from, To: to, Available: available, Interrupted: err}
}

func formatMiB(n uint64) string {
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

// storeSpaceStats is the on-disk shape of a store as the read-only probe sees
// it, WAL contents included.
type storeSpaceStats struct {
	pageSize      uint64
	pageCount     uint64
	freelistPages uint64
	mainBytes     uint64 // main database file size
	walBytes      uint64 // -wal file size; 0 when absent
	// converts is set when nodes or edges still have to be copied into the
	// layout this binary writes, and copiedShare is the share of the rows of
	// those tables that will be: the rest belongs to generations that are
	// already dead.
	converts    bool
	copiedShare float64
}

func (s storeSpaceStats) livePages() uint64 {
	if s.freelistPages >= s.pageCount {
		return 0
	}
	return s.pageCount - s.freelistPages
}

// readStoreSpaceStats reads page counts through the probe's read-only URI, so
// nothing about the store changes.
func readStoreSpaceStats(probe storeProbe, converts bool) (storeSpaceStats, error) {
	var stats storeSpaceStats
	db, err := openSQLiteStoreDB(probe.uri)
	if err != nil {
		return stats, err
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	for _, p := range []struct {
		pragma string
		out    *uint64
	}{
		{"page_size", &stats.pageSize},
		{"page_count", &stats.pageCount},
		{"freelist_count", &stats.freelistPages},
	} {
		if err := db.QueryRow("PRAGMA " + p.pragma).Scan(p.out); err != nil {
			return stats, fmt.Errorf("PRAGMA %s: %w", p.pragma, err)
		}
	}
	if converts {
		if stats.converts, err = graphConversionPending(db, currentGraphLayout); err != nil {
			return stats, err
		}
		stats.copiedShare = graphConversionCopiedShare(db, currentGraphLayout)
	}
	info, err := os.Stat(probe.filename)
	if err != nil {
		return stats, err
	}
	stats.mainBytes = uint64(info.Size())
	if info, err := os.Stat(probe.filename + "-wal"); err == nil {
		stats.walBytes = uint64(info.Size())
	} else if !os.IsNotExist(err) {
		return stats, err
	}
	return stats, nil
}

// upgradeSpaceEstimate is how many bytes an in-place upgrade may claim on the
// store's volume before its first checkpoint completes.
type upgradeSpaceEstimate struct {
	// WALPeak is the -wal file the transition can grow: one frame per page
	// it writes, since automatic checkpoints are off during Open.
	WALPeak uint64
	// Growth is how far the main file may extend once those frames are
	// checkpointed, after the free list has absorbed what it can.
	Growth uint64
	// Conversion is what a chunked graph conversion needs on top.
	Conversion uint64
	// Headroom is the fixed allowance for everything the estimate does not
	// model.
	Headroom uint64
	// Need is the sum, and the figure the precheck compares with the free
	// space on the volume.
	Need uint64
}

// estimateUpgradeSpace sizes a pending transition from the store's live
// pages. An additive-only transition (every step preserves analysis) writes
// a fixed share of the live pages per step; anything else is assumed to
// write upgradeRewritePercent of them.
func estimateUpgradeSpace(stats storeSpaceStats, pending []schemaMigration) upgradeSpaceEstimate {
	pending = slices.DeleteFunc(slices.Clone(pending), func(m schemaMigration) bool { return m.convertsGraph })
	percent := uint64(upgradeRewritePercent)
	if len(pending) == 0 {
		percent = 0
	} else if additiveOnly(pending) {
		percent = min(uint64(len(pending))*upgradeAdditiveStepPercent, upgradeRewritePercent)
	}
	written := (stats.livePages()*percent + 99) / 100
	est := upgradeSpaceEstimate{Headroom: upgradeSpaceHeadroom}
	if written > 0 {
		est.WALPeak = walFileHeaderBytes + written*(stats.pageSize+walFrameHeaderBytes)
	}
	if free := stats.freelistPages; written > free {
		est.Growth = (written - free) * stats.pageSize
	}
	if stats.converts {
		est.Conversion = uint64(float64(stats.livePages()*upgradeConversionPercent/100*stats.pageSize) * stats.copiedShare)
	}
	est.Need = est.WALPeak + est.Growth + est.Conversion + est.Headroom
	return est
}

func additiveOnly(pending []schemaMigration) bool {
	if len(pending) == 0 {
		return false
	}
	for _, step := range pending {
		if step.inPlace == nil || step.rebuild || !step.preserveAnalysis {
			return false
		}
	}
	return true
}

// upgradeSpace is the free-space picture of one pending in-place upgrade.
type upgradeSpace struct {
	path      string
	from, to  int
	stats     storeSpaceStats
	estimate  upgradeSpaceEstimate
	available uint64
	// measured is false when the volume's free space could not be read; the
	// upgrade then proceeds unchecked rather than bricking startup on a
	// filesystem statfs does not understand.
	measured bool
}

// measureUpgradeSpace sizes the in-place upgrade plan would run on the probed
// store. It reports false when there is nothing to size: an in-memory or new
// store, a current or pre-versioning one, a refused version, or a rebuild
// (which deletes the file instead of growing it).
func measureUpgradeSpace(probe storeProbe, current int, plan schemaPlan, diskAvail func(string) (uint64, error)) (upgradeSpace, bool) {
	if !probe.exists || probe.filename == "" || probe.stored <= 0 || plan.err != nil || plan.wipe || len(plan.inPlace) == 0 {
		return upgradeSpace{}, false
	}
	space := upgradeSpace{path: probe.filename, from: probe.from(), to: current}
	stats, err := readStoreSpaceStats(probe, slices.ContainsFunc(plan.inPlace, func(m schemaMigration) bool { return m.convertsGraph }))
	if err != nil {
		log.Printf("store_sqlite: upgrade space check skipped path=%s from=v%d to=v%d reason=%q", space.path, space.from, space.to, err)
		return space, true
	}
	space.stats = stats
	space.estimate = estimateUpgradeSpace(stats, plan.inPlace)
	if diskAvail == nil {
		diskAvail = platform.DiskAvailBytes
	}
	available, err := diskAvail(filepath.Dir(probe.filename))
	if err != nil {
		log.Printf("store_sqlite: upgrade space check skipped path=%s from=v%d to=v%d need=%d reason=%q", space.path, space.from, space.to, space.estimate.Need, err)
		return space, true
	}
	space.available, space.measured = available, true
	return space, true
}

// refuseShort returns the typed refusal when the volume measurably cannot
// hold the upgrade.
func (s upgradeSpace) refuseShort() error {
	if !s.measured || s.available >= s.estimate.Need {
		return nil
	}
	return &InsufficientUpgradeSpaceError{Path: s.path, From: s.from, To: s.to, Need: s.estimate.Need, Available: s.available}
}
