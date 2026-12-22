//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
)

func newIncrementalContentFTSWitness(t *testing.T) (*Indexer, *store_sqlite.Store, *sql.DB) {
	t.Helper()
	store := newFTSStore(t)
	db, err := sql.Open("sqlite", store.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	idx := &Indexer{graph: store, repoPrefix: "fixture", logger: zap.NewNop()}
	return idx, store, db
}

func TestContentFTSReplacesOnlyChangedSections(t *testing.T) {
	const (
		left      = "fixture/left.txt"
		right     = "fixture/right.txt"
		edited    = left + "::0"
		unchanged = left + "::1"
		sibling   = right + "::0"
	)
	for _, route := range []string{"batch", "single_file"} {
		t.Run(route, func(t *testing.T) {
			idx, store, db := newIncrementalContentFTSWitness(t)
			preamble := strings.Repeat("ordinary prose ", contentSnippetCap)
			prior := preamble + "formerneedle"
			next := preamble + "currentneedle"
			steady := preamble + "steadyneedle"
			separate := preamble + "siblingneedle"

			// Seed through the cold writer. The test only constrains the
			// online replacement below, which reads the actual SQLite rows.
			require.NoError(t, store.ReplaceContentFiles("fixture", []graph.ContentFTSFileReplacement{
				{FilePath: left, Items: []graph.ContentFTSItem{
					{NodeID: edited, Body: prior},
					{NodeID: unchanged, Ordinal: 1, Body: steady},
				}},
				{FilePath: right, Items: []graph.ContentFTSItem{{NodeID: sibling, Body: separate}}},
			}))
			require.NoError(t, store.ReplaceContentFiles("other", []graph.ContentFTSFileReplacement{
				{FilePath: left, Items: []graph.ContentFTSItem{{NodeID: edited, Body: "foreignneedle"}}},
			}))
			rowid := func(repo, id, body string) int64 {
				t.Helper()
				var got int64
				require.NoError(t, db.QueryRow(`SELECT m.fts_rowid
FROM content_fts_rowid m JOIN content_fts f ON f.rowid=m.fts_rowid
WHERE m.repo_prefix=? AND m.file_path=f.file_path AND m.repo_prefix=f.repo_prefix AND f.node_id=? AND f.body=?`,
					repo, id, body).Scan(&got))
				return got
			}
			steadyBefore := rowid("fixture", unchanged, steady)
			siblingBefore := rowid("fixture", sibling, separate)
			foreignBefore := rowid("other", edited, "foreignneedle")

			editNode := testContentNode(edited, left, next)
			steadyNode := testContentNode(unchanged, left, steady)
			steadyNode.Meta["ordinal"] = 1
			leftNodes := []*graph.Node{editNode, steadyNode}
			mark := store_sqlite.WriteMark()
			if route == "batch" {
				idx.replaceIncrementalContentBatch([]*incrementalBatchStage{
					{graphPath: left, result: &parser.ExtractionResult{Nodes: leftNodes}},
					{graphPath: right, result: &parser.ExtractionResult{Nodes: []*graph.Node{testContentNode(sibling, right, separate)}}},
				})
			} else {
				require.True(t, idx.replaceContentSections(left, leftNodes, false))
			}
			writes := store_sqlite.WriteMark().Since(mark).Rows.ContentFTS

			require.Equal(t, true, editNode.Meta["content_indexed"])
			require.Equal(t, safeTruncate(next, contentSnippetCap), contentBody(editNode))
			rowid("fixture", edited, next)
			assert.Equal(t, steadyBefore, rowid("fixture", unchanged, steady))
			assert.Equal(t, siblingBefore, rowid("fixture", sibling, separate))
			require.Equal(t, foreignBefore, rowid("other", edited, "foreignneedle"))

			for term, id := range map[string]string{
				"currentneedle": edited, "steadyneedle": unchanged, "siblingneedle": sibling,
			} {
				hits, err := store.SearchContent(term, "fixture", 10)
				require.NoError(t, err)
				require.Len(t, hits, 1)
				require.Equal(t, id, hits[0].NodeID)
			}
			hits, err := store.SearchContent("formerneedle", "fixture", 10)
			require.NoError(t, err)
			require.Empty(t, hits, "the changed tail shares the old graph snippet but must lose its old search match")
			assert.Equal(t, int64(1), writes, "only the changed section needs a direct FTS row mutation")
		})
	}
}

func TestIncrementalContentFTSAbortedOwnerWriteRollsBack(t *testing.T) {
	idx, store, db := newIncrementalContentFTSWitness(t)
	const (
		file    = "fixture/owner.txt"
		old     = file + "::0"
		added   = file + "::1"
		oldTerm = "solepriorneedle"
	)
	require.NoError(t, store.ReplaceContentFiles("fixture", []graph.ContentFTSFileReplacement{
		{FilePath: file, Items: []graph.ContentFTSItem{{NodeID: old, Body: oldTerm}}},
	}))
	var priorRowID int64
	require.NoError(t, db.QueryRow(`SELECT fts_rowid FROM content_fts_rowid WHERE repo_prefix='fixture'`).Scan(&priorRowID))
	_, err := db.Exec(`CREATE TRIGGER abort_content_owner_insert
BEFORE INSERT ON content_fts_rowid
WHEN NEW.repo_prefix='fixture'
BEGIN SELECT RAISE(ABORT, 'content owner write aborted'); END`)
	require.NoError(t, err)

	full := strings.Repeat("ordinary prose ", contentSnippetCap) + "abortedneedle"
	incoming := testContentNode(added, file, full)
	mark := store_sqlite.WriteMark()
	require.False(t, idx.replaceContentSections(file, []*graph.Node{incoming}, false))
	require.Positive(t, store_sqlite.WriteMark().Since(mark).Rows.ContentFTS, "the transaction reached virtual-table DML before aborting")
	require.Equal(t, full, contentBody(incoming), "a failed replacement retains the full extraction")
	require.NotContains(t, incoming.Meta, "content_indexed")

	var rowID int64
	require.NoError(t, db.QueryRow(`SELECT fts_rowid FROM content_fts_rowid WHERE repo_prefix='fixture'`).Scan(&rowID))
	require.Equal(t, priorRowID, rowID)
	var docs, owners int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM content_fts`).Scan(&docs))
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM content_fts_rowid`).Scan(&owners))
	require.Equal(t, 1, docs)
	require.Equal(t, 1, owners)
	hits, err := store.SearchContent(oldTerm, "fixture", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, old, hits[0].NodeID)
	hits, err = store.SearchContent("abortedneedle", "fixture", 10)
	require.NoError(t, err)
	require.Empty(t, hits)
}
