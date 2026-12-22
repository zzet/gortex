package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// writerTempScratchRetainedBudget bounds what the writer's temp database may
// still hold after a batch commits. Each test batch stages about 19 MiB of
// metadata or types; without the clear and incremental vacuum all of it stays
// allocated on the temp freelist.
const writerTempScratchRetainedBudget = 64 << 10

// TestBatchUpdateMatchTablesReleaseScratchPages runs one bounded batch of large
// values through an edge writer and the semantic stamp writer, and checks that
// after commit the writer connection keeps neither the staged rows nor the
// pages they occupied.
func TestBatchUpdateMatchTablesReleaseScratchPages(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	const fromID = "repo/caller.go::Caller"
	nodes := []*graph.Node{{ID: fromID, Kind: graph.KindFunction, Name: "Caller", FilePath: "repo/caller.go", RepoPrefix: "repo"}}
	edges := make([]*graph.Edge, 0, edgeAttributeUpdateChunkSize)
	for i := 0; i < edgeAttributeUpdateChunkSize; i++ {
		toID := fmt.Sprintf("repo/target-%03d.go::Target", i)
		nodes = append(nodes, &graph.Node{ID: toID, Kind: graph.KindFunction, Name: "Target", FilePath: fmt.Sprintf("repo/target-%03d.go", i), RepoPrefix: "repo"})
		edges = append(edges, &graph.Edge{From: fromID, To: toID, Kind: graph.EdgeCalls, FilePath: "repo/caller.go", Line: i + 1})
	}
	store.AddBatch(nodes, edges)

	assertReleased := func(label, table string) {
		t.Helper()
		withReceiverPlanLockWriter(t, store, func(ctx context.Context, conn *sql.Conn) {
			var autoVacuum, pages, pageSize, rows int64
			require.NoError(t, conn.QueryRowContext(ctx, `PRAGMA temp.auto_vacuum`).Scan(&autoVacuum))
			require.NoError(t, conn.QueryRowContext(ctx, `PRAGMA temp.page_count`).Scan(&pages))
			require.NoError(t, conn.QueryRowContext(ctx, `PRAGMA temp.page_size`).Scan(&pageSize))
			require.NoError(t, conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM temp.`+table).Scan(&rows))
			require.EqualValues(t, 2, autoVacuum, "%s: the writer's temp database must use incremental auto-vacuum", label)
			require.Zero(t, rows, "%s: staged rows must not outlive their chunk", label)
			require.LessOrEqual(t, pages*pageSize, int64(writerTempScratchRetainedBudget),
				"%s: the writer's temp database still holds %d pages after commit", label, pages)
		})
	}

	// 75 edges x 256 KiB of metadata: one bounded chunk whose size the row
	// limit does not bound.
	blob := strings.Repeat("m", 256<<10)
	updates := make([]*graph.Edge, 0, len(edges))
	for _, edge := range edges {
		updates = append(updates, &graph.Edge{
			From: edge.From, To: edge.To, Kind: edge.Kind, FilePath: edge.FilePath, Line: edge.Line,
			Confidence: 0.5, Origin: "go-types", Meta: map[string]any{"blob": blob},
		})
	}
	_, err = store.persistEdgeAttributesBatch(updates)
	require.NoError(t, err)
	persisted := store.GetOutEdges(fromID)
	require.Len(t, persisted, len(edges))
	for _, edge := range persisted {
		require.Equal(t, blob, edge.Meta["blob"], "the batch must still apply its metadata")
	}
	assertReleased("edge attributes", "edge_update_matches")

	// 75 nodes x 256 KiB of semantic type: the same bound for the node table.
	semanticType := strings.Repeat("t", 256<<10)
	stamps := make([]graph.SemanticNodeStamp, 0, len(edges))
	for _, edge := range edges {
		stamps = append(stamps, graph.SemanticNodeStamp{NodeID: edge.To, SemanticType: semanticType, SemanticSource: "go-types"})
	}
	stats, err := store.persistSemanticNodeStamps(stamps)
	require.NoError(t, err)
	require.Equal(t, len(stamps), stats.changedRows)
	assertReleased("semantic node stamps", "semantic_node_stamp_matches")
}
