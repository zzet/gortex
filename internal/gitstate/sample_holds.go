package gitstate

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Bounds of SampleHolds: past them reading the paths again stops being cheap
// next to the sample it is meant to spare.
const (
	sampleHoldsPathLimit = 32
	sampleHoldsByteLimit = 4 << 20
)

// SampleHolds reports whether snap still describes HEAD and every one of paths
// (repository-relative), without running git. HEAD must resolve as it did for
// the sample, and each path must hold now exactly what the sample recorded for
// it: the same bytes and mode, or nothing where the sample found nothing.
//
// It compares content, not change stamps, so it also answers on a filesystem
// without trusted stamps, Windows included. False means "not shown", not
// "changed": a path the sample did not report (clean, ignored, or new since)
// cannot be judged without git.
//
// A plain directory is passed over when another of paths lies below it. Saving
// a file through a rename also reports the directory it lies in, which says
// nothing the file's own report does not. A directory reported alone may have
// been moved in with files no event names, so the sample is not shown to hold.
//
// It says nothing about any other path. A caller may plan with a sample that
// holds, and has to confirm what it built separately.
func (s *DirtySampler) SampleHolds(ctx context.Context, snap DirtySnapshot, paths []string) bool {
	if s == nil || ctx.Err() != nil || len(paths) > sampleHoldsPathLimit {
		return false
	}
	own, ok := s.ownOrigin(snap)
	if !ok {
		return false
	}
	if own.head.ok {
		if !own.head.unchanged() {
			return false
		}
	} else if !s.routeHeadMatches(snap) {
		return false
	}
	if len(paths) == 0 {
		return true
	}
	contents := make(map[string]DirtyContent, len(snap.Contents))
	for _, content := range snap.Contents {
		contents[content.Path] = content
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	var read int64
	for _, p := range paths {
		clean, ok := cleanRepoPath(p)
		if !ok {
			return false
		}
		content, reported := contents[clean]
		name := filepath.FromSlash(clean)
		info, err := root.Lstat(name)
		if !reported {
			if err == nil && info.IsDir() && reportsBelow(paths, clean) {
				continue
			}
			return false
		}
		if errors.Is(err, fs.ErrNotExist) {
			if content.State != DirtyContentAbsent {
				return false
			}
			continue
		}
		if err != nil || content.State != DirtyContentPresent || info.IsDir() {
			return false
		}
		if read += info.Size(); read > sampleHoldsByteLimit {
			return false
		}
		memo, err := readDirtyContent(ctx, root, name, info)
		if err != nil || memo.mode != content.Mode || memo.sha256 != content.SHA256 {
			return false
		}
	}
	return true
}

// reportsBelow reports whether one of paths lies below the directory dir.
func reportsBelow(paths []string, dir string) bool {
	return slices.ContainsFunc(paths, func(p string) bool {
		clean, ok := cleanRepoPath(p)
		return ok && clean != dir && (dir == "." || strings.HasPrefix(clean, dir+"/"))
	})
}
