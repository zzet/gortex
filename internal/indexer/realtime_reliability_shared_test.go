package indexer

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
)

// toggleExtractor is a parser.Extractor whose Extract result is flipped
// at runtime. In good mode it emits a file node plus one function node;
// in fail mode it returns (nil, err) — the exact shape that drives
// indexFile's `result == nil` branch (a transient parse failure /
// quarantine), which tree-sitter's error-tolerant grammars never
// produce for real Go source. The custom ".fk" extension keeps it off
// every other extractor's turf.
type toggleExtractor struct {
	mu    sync.Mutex
	fail  bool
	funcs []string
}

func (e *toggleExtractor) Language() string     { return "faketoggle" }
func (e *toggleExtractor) Extensions() []string { return []string{".fk"} }

func (e *toggleExtractor) setFail(f bool) {
	e.mu.Lock()
	e.fail = f
	e.mu.Unlock()
}

func (e *toggleExtractor) setFuncs(names ...string) {
	e.mu.Lock()
	e.funcs = names
	e.mu.Unlock()
}

func (e *toggleExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	e.mu.Lock()
	fail := e.fail
	funcs := append([]string(nil), e.funcs...)
	e.mu.Unlock()
	if fail {
		return nil, errors.New("toggleExtractor: forced parse failure")
	}
	nodes := []*graph.Node{{
		ID:       filePath,
		Kind:     graph.KindFile,
		Name:     filepath.Base(filePath),
		FilePath: filePath,
		Language: "faketoggle",
	}}
	for _, fn := range funcs {
		nodes = append(nodes, &graph.Node{
			ID:       filePath + "::" + fn,
			Kind:     graph.KindFunction,
			Name:     fn,
			FilePath: filePath,
			Language: "faketoggle",
		})
	}
	return &parser.ExtractionResult{Nodes: nodes}, nil
}

func newToggleIndexer(t *testing.T) (*Indexer, *toggleExtractor, *store_sqlite.Store) {
	t.Helper()
	ext := &toggleExtractor{}
	reg := parser.NewRegistry()
	reg.Register(ext)
	// A real sqlite store, so idx.search is the production
	// SymbolSearcherBackend over the store's native symbol FTS: the
	// "search entry survived / was evicted" assertions below then pin the
	// corpus the daemon actually serves. The store rides out so a test can
	// gate on a non-empty corpus before trusting any of them.
	store := newFTSStore(t)
	idx := New(store, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	return idx, ext, store
}
