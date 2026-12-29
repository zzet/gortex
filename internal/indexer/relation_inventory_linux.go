package indexer

import (
	"context"
	"os"
	"syscall"
	"time"
)

// A root marker cannot prove recursive inotify coverage. A child watch can
// fail silently and a write through an outside hard link has no directory
// event. Keep an independent observation of every admitted file and folder.
type relationFileObservation struct {
	path          string
	device, inode uint64
	change        syscall.Timespec
	mtime, size   int64
}

func observeRelationFile(path string, info os.FileInfo) (relationFileObservation, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Ctim.Sec <= 0 || !info.IsDir() && (!info.Mode().IsRegular() || st.Nlink != 1) {
		return relationFileObservation{}, false
	}
	return relationFileObservation{path, uint64(st.Dev), uint64(st.Ino), st.Ctim, info.ModTime().UnixNano(), info.Size()}, true
}

type relationInventory struct {
	directories map[string]struct{}
	entries     []relationFileObservation
	uncertain   bool
	rehash      bool
	cutoff      time.Time
}

func (i *relationInventory) record(path, rel string, d os.DirEntry) {
	if d.IsDir() {
		i.directories[rel] = struct{}{}
	}
	if i.uncertain {
		return
	}
	if i.cutoff.IsZero() {
		// Linux timestamps can lag time.Now by a jiffy (gitstate read-set
		// margin). A racy observation never becomes trustworthy by aging.
		i.cutoff = time.Now().Add(-50 * time.Millisecond)
	}
	info, err := d.Info()
	if err == nil {
		if stamp, ok := observeRelationFile(path, info); ok {
			if stamp.change.Nsec == 0 || !time.Unix(int64(stamp.change.Sec), int64(stamp.change.Nsec)).Before(i.cutoff) {
				i.rehash = true
			}
			i.entries = append(i.entries, stamp)
			return
		}
	}
	i.uncertain = true
	i.entries = nil
}

func (i *relationInventory) unchanged(ctx context.Context) bool {
	if i.uncertain {
		return false
	}
	for _, was := range i.entries {
		if ctx.Err() != nil {
			return false
		}
		info, err := os.Lstat(was.path)
		if err != nil {
			return false
		}
		if now, ok := observeRelationFile(was.path, info); !ok || now != was {
			return false
		}
	}
	return true
}
