package indexer

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Dataflow edges (arg_of, value_flow) are keyed from repository-prefixed
// placeholders such as "a/unresolved::*.A", which are never nodes. Removing
// the file or the repository that sited them must remove them too: no read
// can reach the site any more, and nothing collects them later.
func TestDataflowPlaceholderEdgesLeaveWithTheirSite(t *testing.T) {
	const src = "package caller\n" +
		"func use(v int) int { return v }\n" +
		"func Run(z *Unknown) int { return use(z.A) }\n"
	for _, mode := range []string{"evict", "reindex", "untrack"} {
		t.Run(mode, func(t *testing.T) {
			mi, g, repos := goModuleLifecycleFixture(t, "sqlite")
			store := g.(*store_sqlite.Store)
			path := filepath.Join(repos[0].Path, "flow.go")
			writeFile(t, path, src)
			_, err := mi.TrackRepoCtx(t.Context(), repos[0])
			require.NoError(t, err)

			db, err := sql.Open("sqlite", store.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			count := func(query string, args ...any) int {
				t.Helper()
				var n int
				require.NoError(t, db.QueryRowContext(t.Context(), query, args...).Scan(&n))
				return n
			}
			const placeholderSited = `SELECT count(*) FROM edges
				WHERE file_path = ? AND kind IN ('arg_of', 'value_flow')
				AND from_id >= 'a/unresolved::' AND from_id < 'a/unresolved:;'`
			require.Positive(t, count(placeholderSited, "a/flow.go"),
				"fixture must produce placeholder-sourced dataflow edges")

			switch mode {
			case "evict":
				require.NoError(t, os.Remove(path))
				_, _, err = mi.incrementalEvictRepoRaw("a", path)
			case "reindex":
				writeFile(t, path, "package caller\nfunc use(v int) int { return v }\n")
				_, err = mi.incrementalReindexRepoRaw("a", []string{path})
			case "untrack":
				_, _, err = mi.UntrackRepoChecked(t.Context(), "a")
			}
			require.NoError(t, err)

			assert.Zero(t, count(placeholderSited, "a/flow.go"),
				"placeholder-sourced dataflow edges outlived their site")
			if mode == "untrack" {
				assert.Zero(t, count(`SELECT count(*) FROM edges WHERE file_path >= 'a/' AND file_path < 'a0'`),
					"edges sited in a removed repository outlived it")
			}
		})
	}
}
