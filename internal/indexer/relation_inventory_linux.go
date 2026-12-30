package indexer

import (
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

func observeRelationFile(path string, d os.DirEntry) (relationFileObservation, bool) {
	var info os.FileInfo
	var err error
	if d == nil {
		info, err = os.Lstat(path)
	} else {
		info, err = d.Info()
	}
	if err != nil {
		return relationFileObservation{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Ctim.Sec <= 0 || !info.IsDir() && (!info.Mode().IsRegular() || st.Nlink != 1) {
		return relationFileObservation{}, false
	}
	return relationFileObservation{path, uint64(st.Dev), uint64(st.Ino), st.Ctim, info.ModTime().UnixNano(), info.Size()}, true
}

func (s relationFileObservation) ambiguous(cutoff time.Time) bool {
	return s.change.Nsec == 0 || !time.Unix(int64(s.change.Sec), int64(s.change.Nsec)).Before(cutoff)
}
