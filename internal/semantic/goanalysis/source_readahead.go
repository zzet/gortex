package goanalysis

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// Read-ahead of a whole-module load's sources.
//
// `go list` opens the module's Go files nearly one at a time. In a checkout
// nothing has read recently each open can wait several milliseconds (a disk
// read, an on-access virus scan), and over ten thousand files that is a
// minute, spent holding the heavy admission. Those waits overlap well, so the
// pass opens the files itself first, many at a time and before it asks for
// the admission. In a checkout that is already warm this costs a directory
// walk and cached reads.

// sourceReadAheadWorkers bounds the concurrent opens. They wait rather than
// compute, so the bound does not follow the CPU count: on Windows, 9,905 cold
// files took 8-12 s with 8 workers, 6 s with 16 and 3-5 s with 32.
const sourceReadAheadWorkers = 16

// readAheadModuleSources reads the Go files a whole-module load from loadDir
// lists. It only warms the operating system's caches: a file it cannot read
// is the load's to report, and a canceled ctx just ends it.
func (p *Provider) readAheadModuleSources(ctx context.Context, repoPrefix, loadDir string) {
	start := time.Now()
	files := readAheadSources(ctx, moduleSourceRoots(ctx, loadDir))
	if p.logger != nil {
		p.logger.Info("go-types: module sources read ahead",
			zap.String("repo_prefix", repoPrefix),
			zap.Int64("files", files),
			zap.Duration("elapsed", time.Since(start)))
	}
}

// moduleSourceRoots returns the directories whose packages
// wholeModulePatterns names: loadDir and the nested modules its build holds.
func moduleSourceRoots(ctx context.Context, loadDir string) []string {
	roots := []string{loadDir}
	for dir := range findNestedBuildModules(loadDir, committedOverlay(ctx), committedEnv(ctx)) {
		roots = append(roots, dir)
	}
	return roots
}

// readAheadSources reads the Go files of the modules at roots and returns how
// many it read.
func readAheadSources(ctx context.Context, roots []string) int64 {
	var (
		wg    sync.WaitGroup
		files atomic.Int64
		paths = make(chan string, sourceReadAheadWorkers)
	)
	for range sourceReadAheadWorkers {
		wg.Go(func() {
			buf := make([]byte, 64<<10)
			for path := range paths {
				if ctx.Err() == nil && readToEnd(path, buf) {
					files.Add(1)
				}
			}
		})
	}
	for _, root := range roots {
		walkModuleGoFiles(root, func(abs string, d fs.DirEntry) error {
			// Opening a named pipe would block until something writes to it.
			if d.Type().IsRegular() {
				paths <- abs
			}
			return ctx.Err()
		})
	}
	close(paths)
	wg.Wait()
	return files.Load()
}

func readToEnd(path string, buf []byte) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	for {
		if _, err := file.Read(buf); err != nil {
			return err == io.EOF
		}
	}
}

// walkModuleGoFiles calls visit for every Go file "./..." from the module
// directory root considers: not those in a directory it ignores or in a
// nested module. An error from visit ends the walk; an unreadable directory
// is skipped.
func walkModuleGoFiles(root string, visit func(abs string, d fs.DirEntry) error) {
	_ = filepath.WalkDir(root, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if abs == root {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if goToolIgnoredSegment(name) || fileExists(filepath.Join(abs, "go.mod")) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || goToolIgnoredSegment(name) {
			return nil
		}
		return visit(abs, d)
	})
}
