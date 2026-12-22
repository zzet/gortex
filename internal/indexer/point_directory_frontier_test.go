//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

type pointDirectoryVisit struct {
	at  time.Time
	row graph.FileNodeIdentity
}

// Keep all shared store capabilities and count only identities actually
// yielded by the real SQLite projection.
type pointDirectoryProjection struct {
	*store_sqlite.Store
	mu     sync.Mutex
	visits []pointDirectoryVisit
}

func (s *pointDirectoryProjection) FileNodeIdentitiesSeq(prefixes []string) iter.Seq[graph.FileNodeIdentity] {
	return func(yield func(graph.FileNodeIdentity) bool) {
		for row := range s.Store.FileNodeIdentitiesSeq(prefixes) {
			s.mu.Lock()
			s.visits = append(s.visits, pointDirectoryVisit{at: time.Now(), row: row})
			s.mu.Unlock()
			if !yield(row) {
				return
			}
		}
	}
}

func (s *pointDirectoryProjection) takeVisits() []pointDirectoryVisit {
	s.mu.Lock()
	defer s.mu.Unlock()
	visits := s.visits
	s.visits = nil
	return visits
}

func TestWatcherPointDirectoryProjectionIgnoresUnrelatedFiles(t *testing.T) {
	type sample struct {
		docs, sibling int
		pending       []int64
	}
	var samples []sample
	for _, cell := range []struct {
		name                 string
		docsExtra, sideExtra int
	}{
		{name: "four_same_root", docsExtra: 4, sideExtra: 4},
		{name: "sixty_four_same_root", docsExtra: 64, sideExtra: 4},
		{name: "sixty_four_sibling", docsExtra: 4, sideExtra: 64},
	} {
		t.Run(cell.name, func(t *testing.T) {
			docs, sibling := t.TempDir(), t.TempDir()
			const before = "def kept_1739():\n    return 1\n\ndef caller_1739():\n    return 0\n"
			const after = "def kept_1739():\n    return 1\n\ndef caller_1739():\n    return kept_1739() + missing_1739()\n"
			const docBefore = "# Stable heading\n\nOriginal text.\n"
			const docAfter = "# Stable heading\n\nRevised plain text.\n"
			target := filepath.Join(docs, "target.py")
			markdown := filepath.Join(docs, "note.md")
			writeTestFile(t, target, before)
			writeTestFile(t, markdown, docBefore)
			for _, repo := range []struct {
				path  string
				count int
			}{
				{path: docs, count: cell.docsExtra},
				{path: sibling, count: cell.sideExtra},
			} {
				writeTestFile(t, filepath.Join(repo.path, ".gortex.yaml"),
					"index:\n  framework_synthesizers: []\n  synthesize_external_calls: false\nsemantic:\n  enabled: false\n")
				for i := range repo.count {
					writeTestFile(t, filepath.Join(repo.path, fmt.Sprintf("extra-%02d.md", i)),
						fmt.Sprintf("# Other document %d\n\nPlain text.\n", i))
				}
			}

			real, err := store_sqlite.Open(filepath.Join(t.TempDir(), "point.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, real.Close()) })
			projection := &pointDirectoryProjection{Store: real}
			core, logs := observer.New(zap.InfoLevel)
			logger := zap.New(core)
			registry := parser.NewRegistry()
			registry.Register(languages.NewPythonExtractor())
			registry.Register(languages.NewMarkdownExtractor())
			configuration := &config.GlobalConfig{Repos: []config.RepoEntry{
				{Name: "docs", Path: docs}, {Name: "sibling", Path: sibling},
			}}
			configPath := filepath.Join(t.TempDir(), "gortex.yaml")
			configuration.SetConfigPath(configPath)
			require.NoError(t, configuration.Save())
			manager, err := config.NewConfigManager(configPath)
			require.NoError(t, err)
			mi := NewMultiIndexer(projection, registry, search.NewNull(), manager, logger)
			// The shared master resolver sees the projection tap. The actual
			// per-repo indexer retains the concrete SQLite point receipt,
			// writer intent and write counter bindings installed by New.
			mi.newIndexer = func(_ graph.Store, reg *parser.Registry, cfg config.IndexConfig, log *zap.Logger) *Indexer {
				return New(real, reg, cfg, log)
			}
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			indexed, err := mi.IndexAll()
			require.NoError(t, err)
			require.Contains(t, indexed, "docs")
			require.Contains(t, indexed, "sibling")
			require.Empty(t, indexed["docs"].FailedFiles)
			require.Empty(t, indexed["sibling"].FailedFiles)
			require.False(t, mi.externalCallSynthesisEnabled())

			for prefix, expected := range map[string]int{"docs": cell.docsExtra, "sibling": cell.sideExtra} {
				var files int
				for row := range real.FileNodeIdentitiesSeq([]string{prefix}) {
					if strings.HasPrefix(row.FilePath, prefix+"/extra-") {
						files++
					}
				}
				require.Equal(t, expected, files, "fixture census for %s", prefix)
			}

			// Construct the ordinary daemon watcher wiring without starting a
			// filesystem event loop. Drive its actual point handler directly.
			watchers, err := NewMultiWatcher(mi, map[string]config.WatchConfig{
				"docs": {Paths: []string{docs}},
			}, logger)
			require.NoError(t, err)
			watcher := watchers.watchers["docs"]
			require.NotNil(t, watcher)
			require.Nil(t, watcher.pointReindexRaw)

			apply := func(path, source string) {
				t.Helper()
				projection.takeVisits()
				logs.TakeAll()
				require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
				require.NoError(t, watcher.patchGraph(path, ChangeModified))
				entry := logs.FilterMessage("graph patch complete").All()
				require.Len(t, entry, 1)
				require.Equal(t, path, entry[0].ContextMap()["file"])
				graphPath := "docs/" + filepath.Base(path)
				files, err := real.FileMetasByPaths("docs", []string{graphPath})
				require.NoError(t, err)
				require.Equal(t, contentHashForSource([]byte(source)), files[graphPath].ContentHash)
				for _, lane := range mi.RepositoryLanes() {
					if lane.Repo == "docs" {
						require.NotNil(t, lane.Last)
						require.Equal(t, string(OutputEntryWatcherPatchGraph), lane.Last.Kind)
						require.Nil(t, lane.Holder)
						return
					}
				}
				t.Fatal("docs point mutation has no stable repository lane")
			}

			apply(markdown, docAfter)
			require.Empty(t, logs.FilterMessage("resolver: incremental phase complete").
				FilterField(zap.String("phase", "build_indexes")).All(), "plain prose edit must have no pending resolver build")
			require.Empty(t, projection.takeVisits(), "plain prose edit must not enumerate directory identities")

			apply(target, after)
			callers := real.FindNodesByNameInRepo("caller_1739", "docs")
			kept := real.FindNodesByNameInRepo("kept_1739", "docs")
			require.Len(t, callers, 1)
			require.Len(t, kept, 1)
			var callees []string
			for _, edge := range real.GetOutEdges(callers[0].ID) {
				if edge.Kind == graph.EdgeCalls {
					require.Equal(t, "docs/target.py", edge.FilePath)
					callees = append(callees, edge.To)
				}
			}
			require.ElementsMatch(t, []string{kept[0].ID, graph.UnresolvedMarker + "missing_1739"}, callees)

			starts := logs.FilterMessage("resolver: incremental phase starting").FilterField(zap.String("phase", "build_indexes")).All()
			ends := logs.FilterMessage("resolver: incremental phase complete").FilterField(zap.String("phase", "build_indexes")).All()
			require.NotEmpty(t, ends, "the admitted Python point must reach the pending resolver preparation")
			require.Len(t, starts, len(ends))
			var result sample
			seenDocs, seenSibling := map[string]bool{}, map[string]bool{}
			visits := projection.takeVisits()
			var pointDocs, pointSibling int
			for _, visit := range visits {
				switch {
				case strings.HasPrefix(visit.row.FilePath, "docs/extra-"):
					pointDocs++
				case visit.row.RepoPrefix == "sibling":
					pointSibling++
				}
			}
			for i, entry := range ends {
				fields := entry.ContextMap()
				require.EqualValues(t, 1, fields["input_files"])
				pending, ok := fields["pending"].(int64)
				require.True(t, ok)
				require.Positive(t, pending)
				require.EqualValues(t, 0, fields["carried"], "fixture must have no carried bindings")
				result.pending = append(result.pending, pending)
				for _, visit := range visits {
					if visit.at.Before(starts[i].Time) || visit.at.After(entry.Time) {
						continue
					}
					switch {
					case strings.HasPrefix(visit.row.FilePath, "docs/extra-"):
						seenDocs[visit.row.ID] = true
					case visit.row.RepoPrefix == "sibling":
						seenSibling[visit.row.ID] = true
					}
				}
			}
			result.docs, result.sibling = len(seenDocs), len(seenSibling)
			t.Logf("one-file resolver build pending=%v, unrelated SQLite file identities: same-root=%d sibling=%d",
				result.pending, result.docs, result.sibling)
			t.Logf("whole Python point, unrelated SQLite file identities: same-root=%d sibling=%d", pointDocs, pointSibling)
			require.Zero(t, pointDocs, "the Python point must not enumerate unrelated files in any phase")
			require.Zero(t, pointSibling, "the Python point must not enumerate sibling identities in any phase")
			samples = append(samples, result)
		})
	}
	require.Len(t, samples, 3, "all owned point and no-pending controls must complete")
	require.Equal(t, samples[0].pending, samples[1].pending)
	require.Equal(t, samples[0].pending, samples[2].pending)
	for _, got := range samples {
		require.Zero(t, got.sibling, "unrelated sibling identities must remain out of the resolver")
	}
	require.Equal(t, samples[0].docs, samples[2].docs, "adding only sibling docs must not change point work")
	require.Equal(t, samples[0].docs, samples[1].docs,
		"adding unrelated Markdown files in the same root must not increase the fixed one-file resolver build")
}
