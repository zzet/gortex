package indexer

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

// Compare stable identities and the full FTS mapping, not merely counts.
func diskBulkSnapshot(t *testing.T, db *sql.DB) [][]string {
	t.Helper()
	var snapshot [][]string
	for _, query := range []string{
		"SELECT id || '|' || kind || '|' || name || '|' || file_path FROM nodes ORDER BY id",
		"SELECT from_id || '|' || to_id || '|' || kind || '|' || file_path || '|' || line FROM edges ORDER BY from_id,to_id,kind,file_path,line",
		"SELECT m.node_id || '|' || f.tokens FROM symbol_fts_rowid m JOIN symbol_fts f ON f.rowid=m.fts_rowid ORDER BY m.node_id",
	} {
		rows, err := db.Query(query)
		require.NoError(t, err)
		var values []string
		for rows.Next() {
			var value string
			require.NoError(t, rows.Scan(&value))
			values = append(values, value)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		snapshot = append(snapshot, values)
	}
	return snapshot
}

func TestFirstIndexDiskTargetLanguageEquivalence(t *testing.T) {
	for _, lang := range []string{"go", "python"} {
		t.Run(lang, func(t *testing.T) {
			root := t.TempDir()
			if lang == "go" {
				writeFile(t, filepath.Join(root, "types.go"), "package sample\ntype Server struct{}\n")
				writeFile(t, filepath.Join(root, "methods.go"), "package sample\nfunc (s *Server) Run() int { return work() }\nfunc work() int { return 1 }\n")
				writeFile(t, filepath.Join(root, "methods_test.go"), "package sample\nimport \"testing\"\nfunc TestRun(t *testing.T) { s := Server{}; s.Run() }\n")
			} else {
				writeFile(t, filepath.Join(root, "app.py"), "class Server:\n    def run(self):\n        return work()\ndef work():\n    return 1\n")
				writeFile(t, filepath.Join(root, "test_app.py"), "from app import work\ndef test_work():\n    assert work() == 1\n")
			}
			var baseline [][]string
			for _, mode := range []string{"nonbulk", "direct", "coordinated", "streaming"} {
				t.Run(mode, func(t *testing.T) {
					store, db := newFirstIndexStore(t)
					t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
					if mode == "nonbulk" {
						require.NoError(t, store.BulkSetFileMtimes("other", map[string]int64{"prior.py": 1}))
					}
					if mode == "streaming" {
						t.Setenv("GORTEX_STREAMING_FLUSH", "1")
						t.Setenv("GORTEX_STREAMING_CHUNK_SIZE", "1")
					}
					if mode == "coordinated" {
						require.True(t, store.BeginCoordinatedBulkLoad())
						t.Cleanup(func() { require.NoError(t, store.EndCoordinatedBulkLoad()) })
					}
					var sawParse bool
					t.Cleanup(store.SetBatchWriteHookForTest(func(int, int) error {
						if !sawParse {
							sawParse = true
							if firstIndexBulkActive(t, store) != (mode != "nonbulk") {
								t.Error("unexpected bulk-window engagement")
							}
						}
						return nil
					}))
					reg := parser.NewRegistry()
					if lang == "go" {
						reg.Register(languages.NewGoExtractor())
					} else {
						reg.Register(languages.NewPythonExtractor())
					}
					cfg := config.Default().Index
					cfg.Workers = 2
					idx := New(store, reg, cfg, zap.NewNop())
					idx.SetRepoPrefix("repo")
					t.Cleanup(idx.Close)
					result, err := idx.IndexCtx(t.Context(), root)
					require.NoError(t, err)
					require.Positive(t, result.NodeCount)
					require.Positive(t, result.EdgeCount)
					require.True(t, sawParse)
					if mode == "coordinated" {
						require.Equal(t, "coordinated_noop", store.BulkLoadWindow())
						require.NoError(t, store.EndCoordinatedBulkLoad())
					}
					got := diskBulkSnapshot(t, db)
					if baseline == nil {
						baseline = got
					} else {
						require.Equal(t, baseline, got)
					}
				})
			}
		})
	}
}
