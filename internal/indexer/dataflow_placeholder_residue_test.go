//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Dataflow edges (arg_of, value_flow) are keyed from repository-prefixed
// placeholders such as "a/unresolved::*.A", which are never nodes. Removing
// the file or the repository that sited them must remove them too: no read
// can reach the site any more, and nothing collects them later.
func TestDataflowPlaceholderEdgesLeaveWithTheirSite(t *testing.T) {
	const src = "package caller\n" +
		"func use(v int) int { return v }\n" +
		"func Run(z *Unknown) int { v := z.A; use(z.A); return v }\n"
	const fileID = "a/flow.go"
	const siblingID = "a/sibling.go"
	const calleeParam = fileID + "::use#param:v"
	const foreignTarget = "b/lib.go::Hello"
	for _, mode := range []string{"evict", "reindex", "untrack"} {
		t.Run(mode, func(t *testing.T) {
			mi, g, repos := goModuleLifecycleFixture(t, "sqlite")
			store := g.(*store_sqlite.Store)
			path := filepath.Join(repos[0].Path, "flow.go")
			writeFile(t, path, src)
			if mode == "reindex" {
				writeFile(t, filepath.Join(repos[0].Path, "sibling.go"), "package caller\nfunc Keep(z *Unknown) { use(z.A) }\n")
			}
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
			const placeholderSited = `SELECT count(*) FROM edges_text
				WHERE file_path = ? AND kind = ?
				AND from_id >= 'a/unresolved::' AND from_id < 'a/unresolved:;'`
			kinds := []graph.EdgeKind{graph.EdgeArgOf, graph.EdgeValueFlow}
			for _, kind := range kinds {
				require.Positive(t, count(placeholderSited, fileID, kind), "fixture must produce %s from a placeholder", kind)
			}
			require.NotNil(t, g.GetNode(fileID+"::Run"))

			switch mode {
			case "evict":
				require.NoError(t, os.Remove(path))
				nodes, _ := mi.GetIndexer("a").EvictFile(path)
				require.Positive(t, nodes, "the public eviction must reach the indexed file")
			case "reindex":
				const siblingArgument = placeholderSited + " AND to_id = ?"
				require.Equal(t, 1, count(siblingArgument, siblingID, graph.EdgeArgOf, calleeParam), "fixture must produce a surviving caller's edge")
				writeFile(t, path, "package caller\nfunc use(v int) int { return v }\n")
				_, err := mi.IncrementalReindexRepo("a", []string{path})
				require.NoError(t, err)
				assert.Equal(t, 1, count(siblingArgument, siblingID, graph.EdgeArgOf, calleeParam), "the unchanged caller's edge must survive")
			case "untrack":
				_, err := mi.TrackRepoCtx(t.Context(), repos[1])
				require.NoError(t, err)
				require.NotNil(t, g.GetNode(foreignTarget))
				g.AddEdge(&graph.Edge{
					From: "a/unresolved::*.A", To: foreignTarget, Kind: graph.EdgeArgOf,
					FilePath: fileID, Line: 3,
				})
				require.Equal(t, 1, count(`SELECT count(*) FROM edges_text WHERE file_path = ? AND to_id = ?`, fileID, foreignTarget))
				_, _, err = mi.UntrackRepoChecked(t.Context(), "a")
				require.NoError(t, err)
				require.NotNil(t, g.GetNode(foreignTarget), "the foreign target must survive untrack")
			}
			require.Nil(t, g.GetNode(fileID+"::Run"), "the stale owner must have been evicted")

			for _, kind := range kinds {
				assert.Zero(t, count(placeholderSited, fileID, kind), "%s edges outlived their site", kind)
			}
			if mode == "untrack" {
				assert.Zero(t, count(`SELECT count(*) FROM edges_text WHERE file_path >= 'a/' AND file_path < 'a0'`),
					"edges sited in a removed repository outlived it")
			}
		})
	}
}
