package gitstate

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ReadSetAbsences holds control paths proven absent through payload capture.
// The evidence belongs to one sampler and one sampled state.
type ReadSetAbsences struct {
	origin  *sampleOrigin
	parents map[string][]os.FileInfo
}

// CaptureReadSetAbsences checks only the caller's named control paths. An
// absent path is eligible when every existing directory on its path has a
// trusted stamp older than the sample. This covers the earlier payload reads,
// including named controls that some readers checked without a receipt.
func (s *DirtySampler) CaptureReadSetAbsences(ctx context.Context, before DirtySnapshot, paths []string) ReadSetAbsences {
	if len(paths) == 0 || s == nil {
		return ReadSetAbsences{}
	}
	origin, owned := s.ownOrigin(before)
	if !owned || !s.changeStampsTrusted() ||
		!dirtyClockContinuous(time.Duration(time.Now().UnixNano()-origin.started.UnixNano()), time.Since(origin.started)) {
		return ReadSetAbsences{}
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return ReadSetAbsences{}
	}
	defer root.Close()
	reported := make(map[string]bool, len(before.Contents))
	for _, content := range before.Contents {
		reported[content.Path] = true
	}
	cutoff := origin.started.Add(-readSetChangeMargin)
	out := ReadSetAbsences{origin: origin, parents: make(map[string][]os.FileInfo)}
	for _, path := range paths {
		if ctx.Err() != nil {
			return ReadSetAbsences{}
		}
		clean, ok := cleanRepoPath(path)
		if !ok || clean == "." || clean != path || reported[path] {
			continue
		}
		parents, absent := absentReadSetParents(root, path)
		if !absent {
			continue
		}
		// Recheck after the first walk, so a change during the capture
		// cannot borrow a stamp obtained before the absent lookup.
		current, stillAbsent := absentReadSetParents(root, path)
		if !stillAbsent || !sameAbsentReadSetParents(parents, current) {
			continue
		}
		stable := true
		for i, info := range current {
			stamp := dirtyVersion(info)
			if !stamp.cacheable || !time.Unix(stamp.changeSec, stamp.changeNsec).Before(cutoff) ||
				dirtyVersion(parents[i]) != stamp {
				stable = false
				break
			}
		}
		if stable {
			out.parents[path] = current
		}
	}
	return out
}

// absentReadSetParents walks only the path's components. It rejects symlink
// ancestors and looks up every component beneath the opened checkout root.
func absentReadSetParents(root *os.Root, path string) ([]os.FileInfo, bool) {
	info, err := root.Lstat(".")
	if err != nil || !info.IsDir() {
		return nil, false
	}
	parents := []os.FileInfo{info}
	parts := strings.Split(path, "/")
	current := "."
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := root.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			return parents, true
		}
		if err != nil || i == len(parts)-1 || !info.IsDir() {
			return nil, false
		}
		parents = append(parents, info)
	}
	return nil, false
}

func sameAbsentReadSetParents(captured, current []os.FileInfo) bool {
	if len(captured) != len(current) {
		return false
	}
	for i, info := range current {
		if !os.SameFile(info, captured[i]) {
			return false
		}
	}
	return true
}
