package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

func setupTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	// main.go
	writeFile(t, filepath.Join(dir, "main.go"), `package main

import "fmt"

func main() {
	fmt.Println("hello")
	helper()
}

func helper() {}
`)

	// pkg/util.go
	pkgDir := filepath.Join(dir, "pkg")
	require.NoError(t, os.MkdirAll(pkgDir, 0o755))
	writeFile(t, filepath.Join(pkgDir, "util.go"), `package pkg

type Config struct {
	Port int
}

func NewConfig() *Config {
	return &Config{Port: 8080}
}
`)

	// vendor/ should be excluded.
	vendorDir := filepath.Join(dir, "vendor")
	require.NoError(t, os.MkdirAll(vendorDir, 0o755))
	writeFile(t, filepath.Join(vendorDir, "lib.go"), `package vendor

func Ignored() {}
`)

	return dir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func newTestIndexer(g graph.Store) *Indexer {
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	cfg := config.Default().Index
	cfg.Workers = 2
	return New(g, reg, cfg, zap.NewNop())
}

// newFTSStore opens a throwaway sqlite store — the only Store that carries a
// native symbol FTS, and the one production always runs on.
func newFTSStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "fts.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// newFTSIndexer indexes dir into a real sqlite store and returns both. It is
// the fixture for every assertion about what indexing makes SEARCHABLE:
// production always runs on a store whose native FTS answers symbol search, so
// idx.Search() here is the SymbolSearcherBackend reading store.SearchSymbols
// rather than an in-process index the daemon never builds.
//
// prepare runs on the indexer before Index, for the SetEmbedder /
// SetEmbeddingChunkOptions wiring some fixtures need.
func newFTSIndexer(
	t *testing.T,
	dir string,
	reg *parser.Registry,
	cfg config.IndexConfig,
	prepare ...func(*Indexer),
) (*Indexer, *store_sqlite.Store) {
	t.Helper()
	store := newFTSStore(t)
	idx := New(store, reg, cfg, zap.NewNop())
	for _, p := range prepare {
		p(idx)
	}
	_, err := idx.Index(dir)
	require.NoError(t, err)
	requireSymbolFTS(t, store)
	return idx, store
}

// requireSymbolFTS fails unless the store's symbol corpus actually holds
// something. An empty corpus satisfies every "must NOT be searchable"
// assertion for the wrong reason and turns the whole fixture into a silent
// pass, so no search test may run without this gate.
func requireSymbolFTS(t *testing.T, store *store_sqlite.Store) {
	t.Helper()
	count, err := store.SymbolFTSCount()
	require.NoError(t, err)
	require.Greater(t, count, 0, "fixture left the symbol FTS empty — search assertions would be vacuous")
}

// newTestIndexerGoJava registers both the Go and Java extractors — used by
// the cross-language Temporal join tests.
func newTestIndexerGoJava(g graph.Store) *Indexer {
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewJavaExtractor())
	cfg := config.Default().Index
	cfg.Workers = 2
	return New(g, reg, cfg, zap.NewNop())
}

// stripFileFingerprints removes the extraction fingerprints from every file
// node, the shape of an index written before whole indexes stamped them.
func stripFileFingerprints(t *testing.T, g *graph.Graph) {
	t.Helper()
	for _, n := range g.AllNodes() {
		if n == nil || n.Kind != graph.KindFile || n.Meta == nil {
			continue
		}
		copied := *n
		copied.Meta = make(map[string]any, len(n.Meta))
		for k, v := range n.Meta {
			if !isFingerprintMeta(k) {
				copied.Meta[k] = v
			}
		}
		g.AddNode(&copied)
	}
}
