//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestSymbolFTSNoopStructuralPath(t *testing.T) {
	for _, path := range []string{"batch", "single_file_fallback"} {
		t.Run(path, func(t *testing.T) {
			root := t.TempDir()
			left := filepath.Join(root, "left.go")
			right := filepath.Join(root, "right.go")
			writeFile(t, left, `package fixture

func Keystone() int { return 1 }
func Deprecated() int { return 2 }
func Migratory() int { return 3 }
`)
			writeFile(t, right, `package fixture

func Sentinel() int { return 4 }
`)
			store := newFTSStore(t)
			idx := newTestIndexer(store)
			idx.SetRepoPrefix("fixture")
			t.Cleanup(idx.Close)
			indexed, err := idx.Index(root)
			require.NoError(t, err)
			require.Empty(t, indexed.FailedFiles)
			db, err := sql.Open("sqlite", store.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })

			symbolID := func(file, name string) string {
				t.Helper()
				for _, node := range store.GetFileNodes(idx.prefixPath(file)) {
					if node.Kind == graph.KindFunction && node.Name == name {
						return node.ID
					}
				}
				t.Fatalf("no function %s in %s", name, file)
				return ""
			}
			type document struct {
				rowid  int64
				tokens string
			}
			readDocument := func(id string) document {
				t.Helper()
				var got document
				require.NoError(t, db.QueryRow(`SELECT m.fts_rowid,f.tokens
FROM symbol_fts_rowid m JOIN symbol_fts f ON f.rowid=m.fts_rowid
WHERE m.repo_prefix='fixture' AND m.node_id=? AND f.node_id=m.node_id AND f.repo_prefix=m.repo_prefix`, id).
					Scan(&got.rowid, &got.tokens), "document and owner for %s", id)
				return got
			}
			requireNoOwner := func(id string) {
				t.Helper()
				var count int
				require.NoError(t, db.QueryRow(`SELECT count(*) FROM symbol_fts_rowid WHERE repo_prefix='fixture' AND node_id=?`, id).Scan(&count))
				require.Zero(t, count, "stale owner for %s", id)
				require.NoError(t, db.QueryRow(`SELECT count(*) FROM symbol_fts WHERE repo_prefix='fixture' AND node_id=?`, id).Scan(&count))
				require.Zero(t, count, "stale document for %s", id)
			}
			requireHit := func(query, id string) {
				t.Helper()
				hits, err := store.SearchSymbols(query, 10)
				require.NoError(t, err)
				require.Len(t, hits, 1, "search for %s", query)
				require.Equal(t, id, hits[0].NodeID)
			}

			leftAnchor := symbolID("left.go", "Keystone")
			rightAnchor := symbolID("right.go", "Sentinel")
			deprecated := symbolID("left.go", "Deprecated")
			oldMigratory := symbolID("left.go", "Migratory")
			leftBefore := readDocument(leftAnchor)
			rightBefore := readDocument(rightAnchor)
			readDocument(deprecated)
			readDocument(oldMigratory)
			requireHit("keystone", leftAnchor)
			requireHit("sentinel", rightAnchor)
			requireHit("deprecated", deprecated)
			requireHit("migratory", oldMigratory)

			writeFile(t, left, `package fixture

func Keystone() int { return 11 }
`)
			writeFile(t, right, `package fixture

func Sentinel() int { return 4 }
func Migratory() int { return 3 }
`)
			core, observed := observer.New(zap.InfoLevel)
			idx.logger = zap.New(core)
			before := store_sqlite.WriteMark()
			if path == "batch" {
				result, err := idx.incrementalReindexPathsMode(root, []string{left, right}, incrementalPathMode{forceExplicitFiles: true})
				require.NoError(t, err)
				require.Empty(t, result.FailedFiles)
				require.Equal(t, 2, result.StaleFileCount)
				require.Zero(t, result.DerivedInvalidation.MetadataOnlyFiles)
			} else {
				// Invoke the real serial fallback executor explicitly. A normal
				// Go file passed to IndexFile is eligible for the batch executor.
				require.NoError(t, idx.indexFile(left, true))
				require.NoError(t, idx.indexFile(right, true))
			}
			writes := store_sqlite.WriteMark().Since(before).Rows.SymbolFTS
			applies := observed.FilterMessage("indexer: graph apply steps").All()
			if path == "batch" {
				require.Len(t, applies, 1)
				fields := applies[0].ContextMap()
				require.EqualValues(t, 2, fields["staged_files"])
				require.Contains(t, fields, "structural_prepare_ms")
			} else {
				require.Empty(t, applies)
			}

			newMigratory := symbolID("right.go", "Migratory")
			require.NotEqual(t, oldMigratory, newMigratory)
			requireNoOwner(deprecated)
			requireNoOwner(oldMigratory)
			readDocument(newMigratory)
			requireHit("keystone", leftAnchor)
			requireHit("sentinel", rightAnchor)
			requireHit("migratory", newMigratory)
			hits, err := store.SearchSymbols("deprecated", 10)
			require.NoError(t, err)
			require.Empty(t, hits)

			// A SQLite allocator can reuse a rowid after all the old rows
			// disappear. Row identity alone cannot prove zero rewrite.
			wantWrites := int64(3) // obsolete declaration, old move ID, new move ID
			assert.Equal(t, leftBefore, readDocument(leftAnchor), "left survivor")
			assert.Equal(t, rightBefore, readDocument(rightAnchor), "right survivor")
			assert.Equal(t, wantWrites, writes, "only the removed and moved documents should be written")
		})
	}
}
