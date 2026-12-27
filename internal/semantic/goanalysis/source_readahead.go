package goanalysis

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// Read-ahead of a whole-module load's sources.
//
// `go list` opens the module's Go files nearly one at a time. In a checkout
// nothing has read recently each open can take several milliseconds (a disk
// read, an on-access virus scan), and over ten thousand files that is a
// minute, spent holding the heavy admission. The opens overlap well, so the
// pass does them itself first, several at a time and before it asks for the
// admission. In a checkout that is already warm this costs a directory walk
// and cached reads.

// maxSourceReaders bounds the files one kind of pass reads at a time.
const maxSourceReaders = 16

// The slots every pass of the process shares, so that checkouts building at
// once do not multiply the readers. A cold open is not only a wait: on
// Windows the scan behind it kept about one CPU busy per reader. The readers
// therefore follow the parallelism of the load they precede, and
// committed-tree passes, which are background work, have slots of their own
// that never hold back an interactive pass.
var (
	interactiveReadSlots = sync.OnceValue(func() chan struct{} {
		return make(chan struct{}, min(maxSourceReaders, runtime.GOMAXPROCS(0)))
	})
	backgroundReadSlots = sync.OnceValue(func() chan struct{} {
		return make(chan struct{}, min(maxSourceReaders, backgroundBuildParallelism()))
	})
)

func sourceReadSlots(ctx context.Context) chan struct{} {
	if committedPass(ctx) {
		return backgroundReadSlots()
	}
	return interactiveReadSlots()
}

// readAheadModuleSources reads the Go files a whole-module load from loadDir
// lists and returns how long that took. It only warms the operating system's
// caches: a file it cannot read is the load's to report, and a canceled ctx
// just ends it.
func (p *Provider) readAheadModuleSources(ctx context.Context, repoPrefix, loadDir string) time.Duration {
	start := time.Now()
	files := readAheadSources(ctx, moduleSourceRoots(ctx, loadDir), sourceReadSlots(ctx))
	elapsed := time.Since(start)
	if p.logger != nil {
		p.logger.Info("go-types: module sources read ahead",
			zap.String("repo_prefix", repoPrefix),
			zap.Int64("files", files),
			zap.Duration("elapsed", elapsed))
	}
	return elapsed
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

// readAheadSources reads the Go files of the modules at roots, each while
// holding one of slots, and returns how many it read. Test files are read
// even when the provider leaves tests out: the go command parses their
// imports without -test too.
func readAheadSources(ctx context.Context, roots []string, slots chan struct{}) int64 {
	var (
		wg    sync.WaitGroup
		files atomic.Int64
		paths = make(chan string, cap(slots))
	)
	for range cap(slots) {
		wg.Go(func() {
			buf := make([]byte, 64<<10)
			for path := range paths {
				select {
				case slots <- struct{}{}:
				case <-ctx.Done():
					continue // drain, so the walk is never left blocked
				}
				if ctx.Err() == nil && readToEnd(path, buf) {
					files.Add(1)
				}
				<-slots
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
