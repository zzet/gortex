//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
)

const (
	dependentsAPIBefore = "package sample\n\ntype A struct{}\n\nfunc (A) Do() {}\n\nfunc Make(n int) A { return A{} }\n"
	dependentsAPIAfter  = "package sample\n\ntype B struct{}\n\nfunc (B) Do() {}\n\nfunc Make(m, n int) B { return B{} }\n"
	dependentsTSBefore  = "export function make(n: number) { return n; }\n"
	dependentsTSAfter   = "export function make(m: string, n: number) { return n; }\nexport function added() {}\n"
)

func dependentsFiles() map[string]string {
	return map[string]string{
		"go.mod":   "module example.test/a\n",
		"api.go":   dependentsAPIBefore,
		"a.go":     "package sample\n\nimport \"example.org/ext\"\n\nfunc UseA(v int) { x := Make(v); x.Do(); ext.Run(v); Late() }\n",
		"b.go":     "package sample\n\nimport \"example.org/ext\"\n\nfunc UseB(v int) { UseA(v); Make(v).Do(); ext.Run(v) }\n",
		"help.go":  "package sample\n\nfunc Help() {}\n",
		"api.ts":   dependentsTSBefore,
		"index.ts": "import { make } from './api';\nexport * from './api';\nexport function wrap(v: number) { return make(v); }\n",
		"use.ts":   "import { make, wrap } from './index';\nexport function use(v: number) { return wrap(make(v)); }\n",
	}
}

// refusingStore refuses the first write that binds a call of file.
type refusingStore struct {
	*store_sqlite.Store
	file    string
	refused bool
}

func (s *refusingStore) ReindexEdges(batch []graph.EdgeReindex) { s.ReindexEdgesApplied(batch) }

func (s *refusingStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	return s.ReindexEdgesTryApplied(batch, 0)
}

func (s *refusingStore) ReindexEdgesTryApplied(batch []graph.EdgeReindex, wait time.Duration) bool {
	for _, move := range batch {
		if !s.refused && move.Edge.FilePath == s.file && move.Edge.Kind == graph.EdgeCalls {
			s.refused = true
			return false
		}
	}
	return s.Store.ReindexEdgesTryApplied(batch, wait)
}

// affectedPasses records the dependent files of every affected-by pass.
func affectedPasses(idx *Indexer) *[][]string {
	passes := &[][]string{}
	idx.incrementalCatchupHook = func(kind string, files []string) {
		if kind == "affected_by" {
			*passes = append(*passes, files)
		}
	}
	return passes
}

func storedFacts(t *testing.T, store *store_sqlite.Store) (out []string) {
	t.Helper()
	rows, err := store.LoadRefFactsByFiles("repo", nil)
	require.NoError(t, err)
	for _, row := range rows {
		out = append(out, fmt.Sprintf("%+v", row))
	}
	require.NotEmpty(t, out)
	slices.Sort(out)
	return out
}

// Dependent Go files are resolved one per hold, and those of other languages
// together. Both leave the edges and facts that resolving all of them in one
// pass leaves, also when a newer save arrives between two of the holds or a
// write is refused there.
func TestDependentFilesResolveInTheirOwnHolds(t *testing.T) {
	type save struct{ name, content string }
	for name, tc := range map[string]struct {
		first   save
		between []save
		refuse  string
		passes  [][]string
	}{
		"go":         {first: save{"api.go", dependentsAPIAfter}, passes: [][]string{{"repo/a.go"}, {"repo/b.go"}}},
		"typescript": {first: save{"api.ts", dependentsTSAfter}, passes: [][]string{{"repo/index.ts", "repo/use.ts"}}},
		"declaration saved between": {
			first:   save{"api.go", dependentsAPIAfter},
			between: []save{{"api.go", dependentsAPIBefore + "\nfunc Late() {}\n"}},
		},
		"open dependent saved between": {
			first:   save{"api.go", dependentsAPIAfter},
			between: []save{{"b.go", "package sample\n\nfunc UseB(v int) { Make(v, v).Do() }\n"}},
		},
		"finished dependent saved between": {
			first:   save{"api.go", dependentsAPIAfter},
			between: []save{{"a.go", "package sample\n\nfunc UseA(v int) { Make(v, v).Do() }\n"}},
		},
		"first file refused":  {first: save{"api.go", dependentsAPIAfter}, refuse: "repo/a.go"},
		"second file refused": {first: save{"api.go", dependentsAPIAfter}, refuse: "repo/b.go"},
	} {
		t.Run(name, func(t *testing.T) {
			run := func(split bool) (*interleaveRig, [][]string) {
				r := newInterleaveRig(t, split, dependentsFiles(), map[string]string{"go.mod": "module b.test/b\n"})
				// Calls only the dependent files' own passes can bind.
				for _, from := range []string{"repo/a.go::UseA", "repo/b.go::UseB"} {
					file := from[:len("repo/a.go")]
					added := []*graph.Edge{{From: from, To: "unresolved::Help", Kind: graph.EdgeCalls, FilePath: file, Line: 99}}
					if tc.refuse == "" { // a refused pass writes no module link for it, split or not
						added = append(added, &graph.Edge{From: from, To: "dep::example.org/ext::Late", Kind: graph.EdgeCalls, FilePath: file, Line: 98})
					}
					r.store.AddBatch(nil, added)
				}
				refusing := &refusingStore{Store: r.store, file: tc.refuse}
				if split && tc.refuse != "" {
					r.idx.resolver.SetGraph(refusing)
				}
				passes := affectedPasses(r.idx)
				r.edit(tc.first.name, tc.first.content)
				require.Equal(t, split, r.parks == 1)
				if split {
					for parked := true; parked && (len(*passes) == 0 || tc.between == nil); {
						before := len(*passes)
						var err error
						parked, err = r.idx.resumeCatchup(r.hold(""))
						if refusing.refused {
							require.ErrorIs(t, err, resolver.ErrReindexWriteRefused)
							require.False(t, parked, "a refused catch-up must finish in its hold")
						} else {
							require.NoError(t, err)
						}
						require.LessOrEqual(t, len(*passes)-before, 1, "one hold resolved several dependent files: %v", *passes)
					}
				}
				for _, next := range tc.between {
					r.edit(next.name, next.content)
				}
				r.finish()
				if tc.refuse != "" {
					require.Equal(t, split, refusing.refused)
					require.Equal(t, split, r.idx.hasPendingResolutionRetry())
					r.idx.resolver.SetGraph(r.store)
					r.edit(tc.first.name, tc.first.content+"\n// again\n") // takes the retry
					r.finish()
					require.False(t, r.idx.hasPendingResolutionRetry())
				}
				return r, *passes
			}
			together, joint := run(false)
			apart, passes := run(true)
			require.NotEmpty(t, joint)
			if tc.passes != nil {
				require.Equal(t, tc.passes, passes)
			}
			require.Equal(t, allEdges(together.store), allEdges(apart.store))
			require.Equal(t, storedFacts(t, together.store), storedFacts(t, apart.store))
			if tc.between == nil && tc.first.name == "api.go" {
				for _, from := range []string{"repo/a.go::UseA", "repo/b.go::UseB"} {
					require.Contains(t, catchupEdges(apart.store), from+" -calls-> repo/help.go::Help @99")
				}
			}
		})
	}
}

// The resolver of a tracked repository logs its passes only for a daemon that
// logs at debug level.
func TestRepositoryResolverLogsAtDebugLevel(t *testing.T) {
	for _, level := range []struct {
		name string
		core func() (*zap.Logger, *observer.ObservedLogs)
		want int
	}{
		{"debug", func() (*zap.Logger, *observer.ObservedLogs) {
			c, l := observer.New(zap.DebugLevel)
			return zap.New(c), l
		}, 1},
		{"info", func() (*zap.Logger, *observer.ObservedLogs) {
			c, l := observer.New(zap.InfoLevel)
			return zap.New(c), l
		}, 0},
	} {
		t.Run(level.name, func(t *testing.T) {
			logger, logs := level.core()
			mi := NewMultiIndexer(graph.New(), newTestRegistry(), search.NewNull(), newTestConfigManager(t), logger)
			idx := mi.newPerRepoIndexerGuardedWithMode(config.IndexConfig{}, multiIndexerBatchMode{})
			idx.executeAffectedByPlan(affectedByBatchPlan{files: []string{"repo/a.go"}})
			require.Equal(t, level.want, logs.FilterMessage("resolver: outgoing files phases").Len())
			require.Equal(t, level.want, logs.FilterMessage("indexer: external calls of dependent files").Len())
		})
	}
}
