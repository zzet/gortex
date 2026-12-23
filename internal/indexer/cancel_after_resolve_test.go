//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/resolver"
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

func nodeSet(store graph.Store) []string {
	var out []string
	for _, n := range store.AllNodes() {
		out = append(out, string(n.Kind)+" "+n.ID)
	}
	sort.Strings(out)
	return out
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

func TestCancelledDirectBuildKeepsItsRecordAndRestartRepairsIt(t *testing.T) {
	stages := []string{"resolving references", "inferring interfaces", "extracting contracts", "test edge pass", "framework dispatch synthesis"}
	for _, streaming := range []bool{false, true} {
		for _, tracked := range []bool{false, true} {
			for _, stage := range stages {
				name := "direct"
				if streaming {
					name = "streaming"
				}
				if tracked {
					name += "/re-index"
				} else {
					name += "/first index"
				}
				t.Run(name+"/"+stage, func(t *testing.T) {
					dir := cancelAfterResolveFixture(t)
					entry := config.RepoEntry{Path: dir, Name: "repo"}
					cm := newTestConfigManager(t)
					cm.Global().ReplaceRepos([]config.RepoEntry{entry})
					store := openCancelAfterResolveStore(t)
					if tracked {
						workTestSeed(t, store, cm)
						writeFile(t, filepath.Join(dir, "b.go"), "package m\n\nfunc second() string { return hello() }\n")
					}
					clean := openCancelAfterResolveStore(t)
					workTestSeed(t, clean, cm)

					t.Setenv("GORTEX_SHADOW_MAX_FILES", "1")
					if streaming {
						t.Setenv("GORTEX_STREAMING_FLUSH", "1")
					}
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					core, logs := observer.New(zap.InfoLevel)
					idx := New(store, newTestRegistry(), config.Default().Index, zap.New(core))
					idx.SetRepoPrefix("repo")
					t.Cleanup(idx.Close)
					_, err := idx.IndexCtx(progress.WithReporter(ctx, &cancelAtStageReporter{stage: stage, cancel: cancel}), dir)
					require.ErrorIs(t, err, context.Canceled)
					decision := logs.FilterMessage("indexer: shadow-swap decision").All()
					require.Len(t, decision, 1)
					require.Equal(t, false, decision[0].ContextMap()["shadow_taken"])
					require.Equal(t, streaming, logs.FilterMessage("indexer: streaming-flush parse").Len() == 1)
					require.NotZero(t, store.NodeCount(), "control: the build wrote into the live store")

					row, held := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
					require.True(t, held, "a cancelled build dropped the record its partial rows depend on")
					assert.Equal(t, graph.RetrackPhaseReplace, row.Phase, "the restart would resume and skip the passes still owed")

					restartReconcile(t, store, cm, entry, store.LoadFileMtimes("repo"))
					assert.Equal(t, nodeSet(clean), nodeSet(store), "nodes differ from a clean index after the restart")
					assert.Equal(t, edgeSet(clean), edgeSet(store), "edges differ from a clean index after the restart")
					assert.Empty(t, store.RepoWork("repo"), "a completed recovery left its record")
				})
			}
		}
	}
}

func TestDirectBuildRecordsReplaceOnceItsParseReturns(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, tracked := range []bool{false, true} {
			name := "direct"
			if streaming {
				name = "streaming"
			}
			if tracked {
				name += "/re-index"
			} else {
				name += "/first index"
			}
			t.Run(name, func(t *testing.T) {
				dir := cancelAfterResolveFixture(t)
				store := openCancelAfterResolveStore(t)
				if tracked {
					_, err := newCancelAfterResolveIndexer(t, store, zap.NewNop()).IndexCtx(context.Background(), dir)
					require.NoError(t, err)
				}
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "1")
				if streaming {
					t.Setenv("GORTEX_STREAMING_FLUSH", "1")
				}

				mtimesAtReplace := -1
				setAfterRepoWorkBegun(t, func(_, phase string) {
					if phase == graph.RetrackPhaseReplace && mtimesAtReplace < 0 {
						mtimesAtReplace = len(store.LoadFileMtimes("repo"))
					}
				})
				phases := map[string]string{}
				core, logs := observer.New(zap.InfoLevel)
				logger := zap.New(core, zap.Hooks(func(e zapcore.Entry) error {
					switch e.Message {
					case "indexer: parse subphases", "resolver: pass start":
						if _, seen := phases[e.Message]; !seen {
							row, _ := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
							phases[e.Message] = row.Phase
						}
					}
					return nil
				}))
				idx := newCancelAfterResolveIndexer(t, store, logger)
				idx.SetResolverLogger(logger)
				_, err := idx.IndexCtx(context.Background(), dir)
				require.NoError(t, err)

				decision := logs.FilterMessage("indexer: shadow-swap decision").All()
				require.NotEmpty(t, decision)
				require.Equal(t, false, decision[len(decision)-1].ContextMap()["shadow_taken"])
				require.Equal(t, streaming, logs.FilterMessage("indexer: streaming-flush parse").Len() == 1)
				require.Len(t, phases, 2, "control: the post-parse steps and the resolve pass were not both observed")
				assert.Equal(t, graph.RetrackPhaseReplace, phases["indexer: parse subphases"], "a kill after the parse would resume and skip the passes still owed")
				assert.Equal(t, graph.RetrackPhaseReplace, phases["resolver: pass start"], "a kill during resolve would resume and skip the passes still owed")
				if !tracked {
					assert.Zero(t, mtimesAtReplace, "every mtime was recorded while the record still said first_index")
				}
				assert.NotZero(t, len(store.LoadFileMtimes("repo")))
				assert.Empty(t, store.RepoWork("repo"), "a published index left its record")
			})
		}
	}
}

func TestCancelledShadowReindexServesTheEarlierIndex(t *testing.T) {
	for _, stage := range []string{"inferring interfaces", "extracting contracts", "test edge pass", "framework dispatch synthesis"} {
		t.Run(stage, func(t *testing.T) {
			dir := cancelAfterResolveFixture(t)
			store := openCancelAfterResolveStore(t)
			_, err := newCancelAfterResolveIndexer(t, store, zap.NewNop()).IndexCtx(context.Background(), dir)
			require.NoError(t, err)
			nodes, edges, mtimes := nodeSet(store), edgeSet(store), store.LoadFileMtimes("repo")
			delete(mtimes, "go.mod")
			state, found, err := store.GetRepoIndexState("repo")
			require.NoError(t, err)
			require.True(t, found)

			writeFile(t, filepath.Join(dir, "b.go"), "package m\n\nfunc second() string { return hello() }\n")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			core, logs := observer.New(zap.InfoLevel)
			_, err = newCancelAfterResolveIndexer(t, store, zap.New(core)).IndexCtx(
				progress.WithReporter(ctx, &cancelAtStageReporter{stage: stage, cancel: cancel}), dir)
			require.ErrorIs(t, err, context.Canceled)
			decision := logs.FilterMessage("indexer: shadow-swap decision").All()
			require.Len(t, decision, 1)
			require.Equal(t, true, decision[0].ContextMap()["shadow_taken"])

			assert.Equal(t, nodes, nodeSet(store), "a cancelled re-index changed the served nodes")
			assert.Equal(t, edges, edgeSet(store), "a cancelled re-index changed the served edges")
			assert.Equal(t, mtimes, store.LoadFileMtimes("repo"), "only the manifest an unfinished index captured is rechecked")
			after, found, err := store.GetRepoIndexState("repo")
			require.NoError(t, err)
			require.True(t, found, "a cancelled re-index dropped the index state")
			assert.Equal(t, state, after)
			assert.Empty(t, store.RepoWork("repo"), "a re-index that changed nothing left a record")

			_, err = newCancelAfterResolveIndexer(t, store, zap.NewNop()).IndexCtx(context.Background(), dir)
			require.NoError(t, err)
			clean := openCancelAfterResolveStore(t)
			_, err = newCancelAfterResolveIndexer(t, clean, zap.NewNop()).IndexCtx(context.Background(), dir)
			require.NoError(t, err)
			assert.Equal(t, nodeSet(clean), nodeSet(store))
			assert.Equal(t, edgeSet(clean), edgeSet(store))
		})
	}
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

type cancelAtCheckCtx struct {
	context.Context
	cancel context.CancelFunc
	at     int64
	armed  atomic.Bool
	checks atomic.Int64
}

func newCancelAtCheckCtx(at int64) *cancelAtCheckCtx {
	ctx, cancel := context.WithCancel(context.Background())
	return &cancelAtCheckCtx{Context: ctx, cancel: cancel, at: at}
}

func (c *cancelAtCheckCtx) Err() error {
	if c.armed.Load() && c.checks.Add(1) == c.at {
		c.cancel()
	}
	return c.Context.Err()
}

type armAtStageReporter struct {
	stage string
	ctx   *cancelAtCheckCtx
}

func (r armAtStageReporter) Report(stage string, _, _ int) {
	if stage == r.stage {
		r.ctx.armed.Store(true)
	}
}

func TestPostResolvePassesStopBetweenBatches(t *testing.T) {
	const edges = 3 * dataflowRewriteBatchSize
	build := func() *graph.Graph {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "a.go::callee", Kind: graph.KindFunction, Name: "callee", FilePath: "a.go"})
		g.AddNode(&graph.Node{ID: "a.go::callee#param:x", Kind: graph.KindParam, Name: "x", FilePath: "a.go", Meta: map[string]any{"position": 0}})
		g.AddEdge(&graph.Edge{From: "a.go::callee#param:x", To: "a.go::callee", Kind: graph.EdgeParamOf, FilePath: "a.go"})
		for i := range edges {
			from := "a.go::f" + strconv.Itoa(i)
			g.AddNode(&graph.Node{ID: from, Kind: graph.KindFunction, Name: "f", FilePath: "a.go"})
			g.AddEdge(&graph.Edge{From: from, To: "a.go::callee", Kind: graph.EdgeArgOf, FilePath: "a.go", Line: i, Meta: map[string]any{"arg_position": 0}})
			g.AddEdge(&graph.Edge{From: from, To: "cfg::env::HOME", Kind: graph.EdgeReadsConfig, FilePath: "a.go", Line: i})
		}
		return g
	}
	lifted := func(g *graph.Graph) int {
		n := 0
		for e := range g.EdgesByKind(graph.EdgeArgOf) {
			if e.To == "a.go::callee#param:x" {
				n++
			}
		}
		return n
	}
	armed := func(at int64) *cancelAtCheckCtx {
		ctx := newCancelAtCheckCtx(at)
		ctx.armed.Store(true)
		t.Cleanup(ctx.cancel)
		return ctx
	}

	t.Run("dataflow", func(t *testing.T) {
		g := build()
		require.ErrorIs(t, materializeDataflowParamsLoggedContext(armed(2), g, zap.NewNop()), context.Canceled)
		assert.Equal(t, dataflowRewriteBatchSize, lifted(g), "the pass went on after the batch that saw the cancel")
		require.NoError(t, materializeDataflowParamsLoggedContext(context.Background(), g, zap.NewNop()))
		assert.Equal(t, edges, lifted(g))
	})
	t.Run("capability edges", func(t *testing.T) {
		g := build()
		_, _, _, err := synthesizeCapabilityEdgesContext(armed(1), g)
		require.ErrorIs(t, err, context.Canceled)
		for range g.EdgesByKind(graph.EdgeReadsEnv) {
			t.Fatal("a stopped pass wrote edges")
		}
		reads, _, _, err := synthesizeCapabilityEdgesContext(context.Background(), g)
		require.NoError(t, err)
		assert.Equal(t, edges, reads)
	})
	t.Run("framework synthesis", func(t *testing.T) {
		full, err := resolver.RunFrameworkSynthesizersWithSelectionContext(context.Background(), build(), resolver.AllFrameworkSynthesizers())
		require.NoError(t, err)
		stopped, err := resolver.RunFrameworkSynthesizersWithSelectionContext(armed(4), build(), resolver.AllFrameworkSynthesizers())
		require.ErrorIs(t, err, context.Canceled)
		assert.Len(t, stopped.Per, 3)
		assert.Greater(t, len(full.Per), 3)
	})
}

func TestIndexCancelledInsideAPostResolvePassIsRepairedByARestart(t *testing.T) {
	dir := cancelAfterResolveFixture(t)
	entry := config.RepoEntry{Path: dir, Name: "repo"}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	clean := openCancelAfterResolveStore(t)
	workTestSeed(t, clean, cm)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "1")

	run := func(t *testing.T, at int64) (*store_sqlite.Store, *cancelAtCheckCtx, error) {
		store := openCancelAfterResolveStore(t)
		idx := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
		idx.SetRepoPrefix("repo")
		t.Cleanup(idx.Close)
		ctx := newCancelAtCheckCtx(at)
		t.Cleanup(ctx.cancel)
		_, err := idx.IndexCtx(progress.WithReporter(ctx, armAtStageReporter{stage: "test edge pass", ctx: ctx}), dir)
		return store, ctx, err
	}
	_, counted, err := run(t, 0)
	require.NoError(t, err)
	total := counted.checks.Load()
	require.Greater(t, total, int64(len(resolver.FrameworkSynthesizerNames())/2), "control: the framework passes were not checked one by one")

	for at := int64(1); at <= total; at += max(total/12, 1) {
		t.Run(strconv.FormatInt(at, 10), func(t *testing.T) {
			store, _, err := run(t, at)
			if err == nil {
				require.Greater(t, at, int64(len(resolver.FrameworkSynthesizerNames())), "a cancel before the last pass was ignored")
				assert.Equal(t, edgeSet(clean), edgeSet(store))
				assert.Empty(t, store.RepoWork("repo"))
				return
			}
			require.ErrorIs(t, err, context.Canceled)
			row, held := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
			require.True(t, held)
			require.Equal(t, graph.RetrackPhaseReplace, row.Phase)
			restartReconcile(t, store, cm, entry, store.LoadFileMtimes("repo"))
			assert.Equal(t, nodeSet(clean), nodeSet(store))
			assert.Equal(t, edgeSet(clean), edgeSet(store))
			assert.Empty(t, store.RepoWork("repo"))
		})
	}
}
