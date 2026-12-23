//go:build !gortex_indexer_sharded || gortex_indexer_shard1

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
	"go.uber.org/zap/zaptest/observer"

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
