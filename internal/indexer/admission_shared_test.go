package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// newAdmissionTestIndexer mirrors production on the two axes a fixture can
// silently diverge on: the LAYERED exclude list (config.Default().Index.Exclude
// is intentionally empty, so passing it asserts a branch production never
// takes) and the full registry (a hand-picked one manufactures unindexable
// verdicts for .sql / .sh / .parquet that production never produces).
func newAdmissionTestIndexer(t testing.TB, root string, extra ...string) *Indexer {
	t.Helper()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cfg := config.Default().Index
	cfg.Exclude = append(append([]string{}, excludes.Builtin...), extra...)
	idx := New(graph.New(), reg, cfg, zap.NewNop())
	idx.storeRootPath(root)
	return idx
}

// writeExcludeFixture is writeFile plus parent directories.
func writeExcludeFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, body)
}

// mustIndexability fails when the indexer cannot answer at all.
func mustIndexability(t *testing.T, idx *Indexer, path string) PathSkip {
	t.Helper()
	skip, ok := idx.PathIndexability(path)
	if !ok {
		t.Fatalf("PathIndexability(%q) could not answer; expected a verdict", path)
	}
	return skip
}
