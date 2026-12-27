//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// Enough files for three chunks.
const stoppedPassFiles = 2*incrementalBatchFiles + 8

// stoppedPassCases are passes over many files. Only the "edited" ones change
// the files themselves.
var stoppedPassCases = []struct {
	name          string
	before, after func(i int) string
	config        [2]string // a tsconfig.json before and after
	ext           string
	deletes       bool // the change also deletes gone.go, which user.go uses
}{
	{name: "config changed", ext: ".ts", config: [2]string{aliasConfig("one"), aliasConfig("two")}, deletes: true,
		before: func(i int) string {
			return fmt.Sprintf("import { helper } from \"@lib/helper\";\nexport function f%d() { return helper(); }\n", i)
		}},
	{name: "edited beside a config", ext: ".ts", config: [2]string{aliasConfig("one"), ""},
		before: func(i int) string {
			return fmt.Sprintf("import { helper } from \"@lib/helper\";\nexport function f%d() { return helper(); }\n", i)
		},
		after: func(i int) string {
			return fmt.Sprintf("import { helper } from \"@lib/helper\";\nexport function f%d() { return g%d() + helper(); }\nfunction g%d() { return 1; }\n", i, i, i)
		}},
	{name: "edited", ext: ".go", deletes: true,
		before: func(i int) string { return fmt.Sprintf("package p\n\nfunc F%d() {}\n", i) },
		after: func(i int) string {
			return fmt.Sprintf("package p\n\nfunc F%d() { G%d() }\n\nfunc G%d() {}\n", i, (i+1)%stoppedPassFiles, i)
		}},
	{name: "touched", ext: ".go",
		before: func(i int) string {
			return fmt.Sprintf("package p\n\nfunc F%d() { F%d() }\n", i, (i+1)%stoppedPassFiles)
		}},
}

func aliasConfig(dir string) string {
	return `{"compilerOptions": {"baseUrl": ".", "paths": {"@lib/*": ["` + dir + `/*"]}}}`
}

func stoppedPassRegistry() *parser.Registry {
	reg := newTestRegistry()
	reg.Register(languages.NewTypeScriptExtractor())
	return reg
}

// newStoppedPass indexes a case, leaves its change on disk and returns the
// paths a watcher batch would name.
func newStoppedPass(t *testing.T, at int) (*MultiIndexer, []string, *observer.ObservedLogs) {
	t.Helper()
	tc := stoppedPassCases[at]
	root := t.TempDir()
	write := func(name, content string) {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	if tc.config[0] != "" {
		write("tsconfig.json", tc.config[0])
		write("one/helper.ts", "export function helper() { return 1; }\n")
		write("two/helper.ts", "export function helper() { return 2; }\n")
	}
	if tc.deletes {
		write("gone.go", "package p\n\nfunc Gone() {}\n")
		write("user.go", "package p\n\nfunc User() { Gone() }\n")
	}
	name := func(i int) string { return fmt.Sprintf("f%03d%s", i, tc.ext) }
	for i := range stoppedPassFiles {
		write(name(i), tc.before(i))
	}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
	core, logs := observer.New(zap.InfoLevel)
	mi := NewMultiIndexer(openTestSqlite(t), stoppedPassRegistry(), search.NewNull(), cm, zap.New(core))
	mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
	_, err := mi.IndexAll()
	require.NoError(t, err)
	var paths []string
	if tc.deletes {
		paths = append(paths, filepath.Join(root, "gone.go"))
		require.NoError(t, os.Remove(paths[0]))
	}
	if tc.config[1] != "" {
		write("tsconfig.json", tc.config[1])
		return mi, append(paths, filepath.Join(root, "tsconfig.json")), logs
	}
	saved := time.Now().Add(2 * time.Second)
	for i := range stoppedPassFiles {
		if tc.after != nil {
			write(name(i), tc.after(i))
		}
		path := filepath.Join(root, name(i))
		require.NoError(t, os.Chtimes(path, saved, saved))
		paths = append(paths, path)
	}
	return mi, paths, logs
}

// A pass that ends partway says so once. It has nothing to report about the
// files it never reached.
func TestStoppedPassIsReportedOnce(t *testing.T) {
	for i, tc := range stoppedPassCases {
		t.Run(tc.name, func(t *testing.T) {
			mi, paths, logs := newStoppedPass(t, i)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := runStoppedPass(ctx, mi, paths, cancel)
			require.ErrorIs(t, err, context.Canceled)
			require.Empty(t, logs.FilterMessage("incremental reindex: file failed after retry").All())
			stops := logs.FilterMessage("incremental reindex: pass stopped, the remaining files stay stale").All()
			require.Len(t, stops, 1)
			require.Equal(t, context.Canceled.Error(), stops[0].ContextMap()["error"])
			require.EqualValues(t, incrementalBatchFiles, stops[0].ContextMap()["finished_files"])
			require.Empty(t, LoadFileIndexFailures(mi.graph, "repo"), "nothing is wrong with these files")
		})
	}
}

// runStoppedPass runs the pass a watcher batch asks for. A non-nil stop is
// called when the second chunk is about to start.
func runStoppedPass(ctx context.Context, mi *MultiIndexer, paths []string, stop func()) error {
	idx := mi.GetIndexer("repo")
	chunks := 0
	idx.warmupWriteBoundary = func() error {
		if chunks++; chunks == 2 && stop != nil {
			stop()
		}
		return nil
	}
	defer func() { idx.warmupWriteBoundary = nil }()
	return idx.coordinateRepositoryMutation(ctx, OutputEntryWatcherPatchGraph, func() error {
		_, err := mi.incrementalReindexRepoRawMode("repo", paths, incrementalPathMode{detectDeletions: true, returnResolutionRefusal: true})
		return err
	})
}

// A pass that is stopped twice still ends with the relations a new index has,
// the ones of the files finished before a stop included. A changed config
// changes back after the first stop. In Merkle mode the hashes of all changed
// files are stored before the first one is read.
func TestStoppedPassRelationsCatchUp(t *testing.T) {
	for _, merkle := range []bool{false, true} {
		for i, tc := range stoppedPassCases {
			name := tc.name
			if merkle {
				if tc.name == "touched" {
					continue // nothing to read, the content is the same
				}
				name += " in Merkle mode"
			}
			t.Run(name, func(t *testing.T) {
				t.Setenv("GORTEX_MERKLE", fmt.Sprint(merkle))
				mi, paths, _ := newStoppedPass(t, i)
				for stop := range 2 {
					if stop == 1 && tc.config[1] != "" {
						require.NoError(t, os.WriteFile(paths[len(paths)-1], []byte(tc.config[0]), 0o600))
					}
					ctx, cancel := context.WithCancel(t.Context())
					require.ErrorIs(t, runStoppedPass(ctx, mi, paths, cancel), context.Canceled)
					cancel()
				}
				require.NoError(t, runStoppedPass(t.Context(), mi, paths, nil))
				require.Equal(t, newIndexRelations(t, mi), storedRelations(mi))
			})
		}
	}
}

// The next pass reads no file again that the stopped one finished, and an
// edited file waits for its own pass. Without a word from the stopped pass,
// nobody would read the file that used the deleted one, nor apply the changed
// config to the rest.
func TestStoppedPassLeavesOnlyTheRest(t *testing.T) {
	for i, tc := range stoppedPassCases {
		t.Run(tc.name, func(t *testing.T) {
			mi, paths, _ := newStoppedPass(t, i)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			require.ErrorIs(t, runStoppedPass(ctx, mi, paths, cancel), context.Canceled)
			want := 1
			if tc.config[1] != "" {
				want = stoppedPassFiles + 2 - incrementalBatchFiles // the two helpers included
			}
			if tc.deletes {
				want++
			}
			var next *IndexResult
			require.NoError(t, mi.GetIndexer("repo").coordinateRepositoryMutation(t.Context(), OutputEntryWatcherPatchGraph, func() (err error) {
				next, err = mi.incrementalReindexRepoRawMode("repo", paths[len(paths)-1:], incrementalPathMode{detectDeletions: true, returnResolutionRefusal: true})
				return err
			}))
			require.Equal(t, want, next.StaleFileCount)
		})
	}
}

func newIndexRelations(t *testing.T, mi *MultiIndexer) []string {
	t.Helper()
	fresh := NewMultiIndexer(openTestSqlite(t), stoppedPassRegistry(), search.NewNull(), mi.configMgr, zap.NewNop())
	_, err := fresh.IndexAll()
	require.NoError(t, err)
	relations := storedRelations(fresh)
	require.NotEmpty(t, relations)
	return relations
}

func storedRelations(mi *MultiIndexer) []string {
	var out []string
	for _, edge := range mi.graph.AllEdges() {
		if edge.Kind == graph.EdgeCalls || edge.Kind == graph.EdgeImports {
			out = append(out, fmt.Sprintf("%s %s -> %s", edge.Kind, edge.From, edge.To))
		}
	}
	slices.Sort(out)
	return out
}
