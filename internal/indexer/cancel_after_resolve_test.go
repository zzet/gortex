package indexer

import (
	"context"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/progress"
)

type cancelAtStageReporter struct {
	mu     sync.Mutex
	stage  string
	cancel context.CancelFunc
	seen   []string
}

func (r *cancelAtStageReporter) Report(stage string, _, _ int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.seen) == 0 || r.seen[len(r.seen)-1] != stage {
		r.seen = append(r.seen, stage)
	}
	if stage == r.stage {
		r.cancel()
	}
}

func cancelAfterResolveFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/m\n\ngo 1.26\n")
	writeFile(t, filepath.Join(dir, "a.go"), `package m

type Greeter interface{ Greet() string }

type English struct{}

func (English) Greet() string { return hello() }

func hello() string { return "hello" }
`)
	writeFile(t, filepath.Join(dir, "a_test.go"), `package m

import "testing"

func TestHello(t *testing.T) {
	if hello() == "" {
		t.Fatal("empty")
	}
}
`)
	return dir
}

func newCancelAfterResolveIndexer(t *testing.T, store graph.Store, logger *zap.Logger) *Indexer {
	t.Helper()
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	cfg := config.Default().Index
	cfg.Workers = 1
	idx := New(store, reg, cfg, logger)
	idx.SetRepoPrefix("repo")
	t.Cleanup(idx.Close)
	return idx
}

func openCancelAfterResolveStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func edgeSet(store graph.Store) []string {
	var out []string
	for _, e := range store.AllEdges() {
		out = append(out, string(e.Kind)+" "+e.From+" -> "+e.To)
	}
	sort.Strings(out)
	return out
}

func TestIndexCtxStopsAfterResolveWhenCancelled(t *testing.T) {
	const resolved = "resolve pass logged"
	stages := []string{
		"inferring interfaces",
		"building search index",
		"extracting contracts",
		"test edge pass",
		"clone detection pass",
		"framework dispatch synthesis",
		"external-call synthesis",
	}
	reference := openCancelAfterResolveStore(t)
	dir := cancelAfterResolveFixture(t)
	_, err := newCancelAfterResolveIndexer(t, reference, zap.NewNop()).IndexCtx(context.Background(), dir)
	require.NoError(t, err)
	want := edgeSet(reference)
	require.True(t, slices.ContainsFunc(reference.AllEdges(), func(e *graph.Edge) bool { return e.Kind == graph.EdgeImplements }))
	require.True(t, slices.ContainsFunc(reference.AllEdges(), func(e *graph.Edge) bool { return e.Kind == graph.EdgeTests }))

	for i, stage := range append([]string{resolved}, stages...) {
		t.Run(stage, func(t *testing.T) {
			store := openCancelAfterResolveStore(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reporter := &cancelAtStageReporter{stage: stage, cancel: cancel}
			logger := zap.NewNop()
			if stage == resolved {
				core := zapcore.NewCore(zapcore.NewJSONEncoder(zapcore.EncoderConfig{}), zapcore.AddSync(discardWriter{}), zap.InfoLevel)
				logger = zap.New(core, zap.Hooks(func(e zapcore.Entry) error {
					if e.Message == "indexer: resolve pass" {
						cancel()
					}
					return nil
				}))
			}

			result, err := newCancelAfterResolveIndexer(t, store, logger).IndexCtx(progress.WithReporter(ctx, reporter), dir)
			require.ErrorIs(t, err, context.Canceled)
			assert.Nil(t, result)
			assert.Contains(t, reporter.seen, "resolving references")
			for _, later := range stages[i:] {
				assert.NotContains(t, reporter.seen, later, "a pass started after the cancellation")
			}
			assert.Zero(t, store.NodeCount(), "a cancelled build published nodes")
			assert.Zero(t, store.EdgeCount(), "a cancelled build published edges")
			assertFirstIndexNoReceipts(t, store, "repo")

			_, err = newCancelAfterResolveIndexer(t, store, zap.NewNop()).IndexCtx(context.Background(), dir)
			require.NoError(t, err)
			assert.Equal(t, want, edgeSet(store), "the build after a cancelled one differs from a clean build")
		})
	}
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }
