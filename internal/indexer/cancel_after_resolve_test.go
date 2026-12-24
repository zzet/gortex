//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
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
	mu     sync.Mutex
	byPass map[string][]int64
}

func newCancelAtCheckCtx(at int64) *cancelAtCheckCtx {
	ctx, cancel := context.WithCancel(context.Background())
	return &cancelAtCheckCtx{Context: ctx, cancel: cancel, at: at}
}

func (c *cancelAtCheckCtx) Err() error {
	if c.armed.Load() {
		n := c.checks.Add(1)
		if pc, _, _, ok := runtime.Caller(1); ok {
			name := runtime.FuncForPC(pc).Name()
			name = name[strings.LastIndex(name, "/")+1:]
			name, _, _ = strings.Cut(strings.TrimPrefix(name, "indexer."), ".func")
			c.mu.Lock()
			if c.byPass == nil {
				c.byPass = map[string][]int64{}
			}
			c.byPass[name] = append(c.byPass[name], n)
			c.mu.Unlock()
		}
		if n == c.at {
			c.cancel()
		}
	}
	return c.Context.Err()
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
		counted := armed(0)
		_, _, _, err := synthesizeCapabilityEdgesContext(counted, build())
		require.NoError(t, err)
		require.GreaterOrEqual(t, counted.checks.Load(), int64(3))
		for at := int64(1); at <= counted.checks.Load(); at++ {
			g := build()
			_, _, _, err := synthesizeCapabilityEdgesContext(armed(at), g)
			require.ErrorIs(t, err, context.Canceled, "check %d", at)
			for range g.EdgesByKind(graph.EdgeReadsEnv) {
				t.Fatalf("a pass stopped at check %d wrote edges", at)
			}
			reads, _, _, err := synthesizeCapabilityEdgesContext(context.Background(), g)
			require.NoError(t, err)
			assert.Equal(t, edges, reads)
		}
	})
	t.Run("test edges", func(t *testing.T) {
		buildTests := func(store graph.Store) graph.Store {
			nodes := []*graph.Node{
				{ID: "a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "a.go", Language: "go"},
				{ID: "a_test.go", Kind: graph.KindFile, Name: "a_test.go", FilePath: "a_test.go", Language: "go"},
				{ID: "a.go::subject", Kind: graph.KindFunction, Name: "subject", FilePath: "a.go", Language: "go"},
				{ID: "a.go::checked", Kind: graph.KindFunction, Name: "checked", FilePath: "a.go", Language: "rust"},
				{ID: "annotation::rust::test", Kind: graph.KindType, Name: "test", Language: "rust"},
				{ID: "a_test.go::TestSubject", Kind: graph.KindFunction, Name: "TestSubject", FilePath: "a_test.go", Language: "go"},
			}
			store.AddBatch(nodes, []*graph.Edge{
				{From: "a.go::checked", To: "annotation::rust::test", Kind: graph.EdgeAnnotated, FilePath: "a.go", Line: 1},
				{From: "a_test.go::TestSubject", To: "a.go::subject", Kind: graph.EdgeCalls, FilePath: "a_test.go", Line: 3},
			})
			return store
		}
		for name, open := range map[string]func() graph.Store{
			"memory": func() graph.Store { return graph.New() },
			"sqlite": func() graph.Store { return openCancelAfterResolveStore(t) },
		} {
			t.Run(name, func(t *testing.T) {
				counted := armed(0)
				marked, emitted, err := markTestSymbolsAndEmitEdgesContext(counted, buildTests(open()))
				require.NoError(t, err)
				require.Equal(t, 2, marked)
				require.Equal(t, 1, emitted)
				require.GreaterOrEqual(t, counted.checks.Load(), int64(5))
				for at := int64(1); at <= counted.checks.Load(); at++ {
					store := buildTests(open())
					_, _, err := markTestSymbolsAndEmitEdgesContext(armed(at), store)
					require.ErrorIs(t, err, context.Canceled, "check %d", at)
					for range store.EdgesByKind(graph.EdgeTests) {
						t.Fatalf("a pass stopped at check %d wrote edges", at)
					}
					if name == "sqlite" {
						for _, n := range store.AllNodes() {
							assert.Empty(t, n.Meta, "a pass stopped at check %d wrote %s", at, n.ID)
						}
					}
					marked, emitted, err := markTestSymbolsAndEmitEdgesContext(context.Background(), store)
					require.NoError(t, err)
					assert.Equal(t, 2, marked)
					assert.Equal(t, 1, emitted)
				}
			})
		}
	})
	t.Run("framework synthesis", func(t *testing.T) {
		full, err := resolver.RunFrameworkSynthesizersWithSelectionContext(context.Background(), build(), resolver.AllFrameworkSynthesizers())
		require.NoError(t, err)
		stopped, err := resolver.RunFrameworkSynthesizersWithSelectionContext(armed(4), build(), resolver.AllFrameworkSynthesizers())
		require.ErrorIs(t, err, context.Canceled)
		assert.Len(t, stopped.Per, 3)
		assert.Greater(t, len(full.Per), 3)
	})
	t.Run("framework synthesis keeps later passes from writing", func(t *testing.T) {
		const topic = "event::pubsub::eventemitter::order.created"
		buildFramework := func() *graph.Graph {
			g := graph.New()
			g.AddBatch([]*graph.Node{
				{ID: "pub.ts::place", Kind: graph.KindFunction, Name: "place", FilePath: "pub.ts", Language: "typescript"},
				{ID: "sub.ts::onOrder", Kind: graph.KindFunction, Name: "onOrder", FilePath: "sub.ts", Language: "typescript"},
				{ID: topic, Kind: graph.KindEvent, Name: "order.created", Meta: map[string]any{"transport": "eventemitter", "event_kind": "pubsub"}},
				{ID: "p.razor::Page", Kind: graph.KindType, Name: "Page", FilePath: "p.razor", Language: "razor"},
				{ID: "c.ts::Counter", Kind: graph.KindType, Name: "Counter", FilePath: "c.ts", Language: "typescript"},
				{ID: "m.py::ModelIterable.__iter__", Kind: graph.KindMethod, Name: "__iter__", FilePath: "m.py", Language: "python", Meta: map[string]any{"receiver": "ModelIterable"}},
				{ID: "m.py::QuerySet", Kind: graph.KindType, Name: "QuerySet", FilePath: "m.py", Language: "python"},
				{ID: "m.py::QuerySet.iterator", Kind: graph.KindMethod, Name: "iterator", FilePath: "m.py", Language: "python", Meta: map[string]any{"receiver": "QuerySet"}},
			}, []*graph.Edge{
				{From: "pub.ts::place", To: topic, Kind: graph.EdgeEmits, FilePath: "pub.ts", Line: 1, Meta: map[string]any{"transport": "eventemitter"}},
				{From: "sub.ts::onOrder", To: topic, Kind: graph.EdgeListensOn, FilePath: "sub.ts", Line: 1, Meta: map[string]any{"transport": "eventemitter"}},
				{From: "p.razor::Page", To: "c.ts::Counter", Kind: graph.EdgeReferences, FilePath: "p.razor", Line: 1, Meta: map[string]any{resolver.MetaSynthesizedBy: resolver.SynthRustScope}},
				{From: "m.py::QuerySet.iterator", To: "unresolved::*._iterable_class", Kind: graph.EdgeCalls, FilePath: "m.py", Line: 1},
			})
			return g
		}
		type written struct{ synthesized, gated, claimed bool }
		state := func(g *graph.Graph) written {
			has := func(from, to string) bool {
				return slices.ContainsFunc(g.GetOutEdges(from), func(e *graph.Edge) bool { return e.To == to })
			}
			return written{
				synthesized: has("pub.ts::place", "sub.ts::onOrder"),
				gated:       !has("p.razor::Page", "c.ts::Counter"),
				claimed:     has("m.py::QuerySet.iterator", "m.py::ModelIterable.__iter__"),
			}
		}
		names := resolver.FrameworkSynthesizerNames()
		channel := int64(slices.Index(names, resolver.SynthEventChannel) + 1)
		require.Positive(t, channel)
		counted := armed(0)
		g := buildFramework()
		_, err := resolver.RunFrameworkSynthesizersWithSelectionContext(counted, g, resolver.AllFrameworkSynthesizers())
		require.NoError(t, err)
		require.Equal(t, written{true, true, true}, state(g))
		last := counted.checks.Load()
		for _, tc := range []struct {
			name string
			at   int64
			want written
		}{
			{"before the synthesizer", channel, written{}},
			{"after the synthesizer", channel + 1, written{synthesized: true}},
			{"before the family gate", last - 2, written{synthesized: true}},
			{"before the claimers", last - 1, written{synthesized: true, gated: true}},
			{"after the claimers", last, written{true, true, true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := buildFramework()
				_, err := resolver.RunFrameworkSynthesizersWithSelectionContext(armed(tc.at), g, resolver.AllFrameworkSynthesizers())
				require.ErrorIs(t, err, context.Canceled)
				assert.Equal(t, tc.want, state(g))
			})
		}
	})
}

func TestIndexCancelledInsideAPostResolvePassIsRepairedByARestart(t *testing.T) {
	dir := cancelAfterResolveFixture(t)
	var many strings.Builder
	many.WriteString("package m\n\nfunc take(v int) int { return v }\n")
	for i := range dataflowRewriteBatchSize + 100 {
		n := strconv.Itoa(i)
		many.WriteString("\nfunc f" + n + "(v int) int { return take(v) }\n")
	}
	writeFile(t, filepath.Join(dir, "many.go"), many.String())
	entry := config.RepoEntry{Path: dir, Name: "repo"}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	clean := openCancelAfterResolveStore(t)
	workTestSeed(t, clean, cm)
	args := 0
	for range clean.EdgesByKind(graph.EdgeArgOf) {
		args++
	}
	require.Greater(t, args, dataflowRewriteBatchSize, "control: the dataflow pass needs more than one batch")
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "1")

	run := func(t *testing.T, at int64) (*store_sqlite.Store, *cancelAtCheckCtx, error) {
		store := openCancelAfterResolveStore(t)
		ctx := newCancelAtCheckCtx(at)
		t.Cleanup(ctx.cancel)
		core := zapcore.NewCore(zapcore.NewJSONEncoder(zapcore.EncoderConfig{}), zapcore.AddSync(discardWriter{}), zap.InfoLevel)
		idx := New(store, newTestRegistry(), config.Default().Index, zap.New(core, zap.Hooks(func(e zapcore.Entry) error {
			if e.Message == "indexer: resolve pass" {
				ctx.armed.Store(true)
			}
			return nil
		})))
		idx.SetRepoPrefix("repo")
		t.Cleanup(idx.Close)
		_, err := idx.IndexCtx(ctx, dir)
		return store, ctx, err
	}
	_, counted, err := run(t, 0)
	require.NoError(t, err)
	const dataflow = "materializeDataflowParamsLoggedContext"
	lifted := func(store graph.Store) int {
		n := 0
		for e := range store.EdgesByKind(graph.EdgeArgOf) {
			if strings.Contains(e.To, "#param:") {
				n++
			}
		}
		return n
	}

	for _, pass := range []string{
		dataflow,
		"markTestSymbolsProjectedLocked",
		"emitTestEdgesAndPersistLockedContext",
		"synthesizeCapabilityEdgesScopedContext",
		"resolver.runFrameworkSynthesizersScoped",
	} {
		t.Run(pass, func(t *testing.T) {
			checks := counted.byPass[pass]
			require.Greater(t, len(checks), 1, "control: the pass was not checked while it ran")
			at := checks[1]
			store, _, err := run(t, at)
			require.ErrorIs(t, err, context.Canceled)
			row, held := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
			require.True(t, held)
			require.Equal(t, graph.RetrackPhaseReplace, row.Phase)
			if pass == dataflow {
				assert.Equal(t, dataflowRewriteBatchSize, lifted(store), "the cancel did not land between two dataflow batches")
			}
			restartReconcile(t, store, cm, entry, store.LoadFileMtimes("repo"))
			assert.Equal(t, nodeSet(clean), nodeSet(store))
			assert.Equal(t, edgeSet(clean), edgeSet(store))
			assert.Empty(t, store.RepoWork("repo"))
		})
	}
}
