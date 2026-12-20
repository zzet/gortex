package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/parser"
)

// savingExtractor lands one editor save on path while the per-file pass
// extracts trigger, a file the same chunk parses after path. By then path's
// bytes were read, parsed and re-confirmed for the chunk, so the save lands
// between its read and the chunk's read-receipt check: the receipt is stale.
// With early set, it first lands another save on path while the pass
// extracts early, a file the chunk parses before path, so the bytes the pass
// then reads for path are already newer than the build's sample.
// Armed once; every other call is the plain extractor. With earlyEvery set,
// the early save instead lands at every extraction of early while it reports
// true, and earlySaves counts them.
type savingExtractor struct {
	parser.Extractor
	trigger, path string
	armed         atomic.Bool
	early         string
	earlyArmed    atomic.Bool
	earlyEvery    func() bool
	earlySaves    atomic.Int32
	// line is what the save appends to path ("// moved\n" when empty), and
	// onSave runs just before it. Both are set before the extractor is armed.
	line   string
	onSave func()

	mu      sync.Mutex
	savedAt time.Time
	err     error
	// reread is when each parse of path's saved (newer) bytes began.
	reread []time.Time
}

func (e *savingExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	if filepath.Base(filePath) == filepath.Base(e.path) && strings.Contains(string(src), "// moved") {
		e.mu.Lock()
		e.reread = append(e.reread, time.Now())
		e.mu.Unlock()
	}
	if e.early != "" && filepath.Base(filePath) == e.early &&
		(e.earlyArmed.CompareAndSwap(true, false) || (e.earlyEvery != nil && e.earlyEvery())) {
		e.earlySaves.Add(1)
		if err := appendToFile(e.path, "// early\n"); err != nil {
			e.mu.Lock()
			e.err = err
			e.mu.Unlock()
		}
	}
	if filepath.Base(filePath) == e.trigger && e.armed.CompareAndSwap(true, false) {
		if e.onSave != nil {
			e.onSave()
		}
		line := e.line
		if line == "" {
			line = "// moved\n"
		}
		err := appendToFile(e.path, line)
		e.mu.Lock()
		e.savedAt = time.Now()
		if e.err == nil {
			e.err = err
		}
		e.mu.Unlock()
	}
	return e.Extractor.Extract(filePath, src)
}

// appendToFile is an in-place editor save of path: line appended.
func appendToFile(path, line string) error {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = file.WriteString(line)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (e *savingExtractor) saved() (time.Time, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.savedAt, e.err
}

// rereadsBefore counts the parses of path's saved bytes that began before at.
func (e *savingExtractor) rereadsBefore(at time.Time) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, began := range e.reread {
		if began.Before(at) {
			n++
		}
	}
	return n
}
