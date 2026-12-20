package mcp

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// addSearchRowsRepo indexes repo's three Close methods, a caller of each and
// their symbol search tokens.
func addSearchRowsRepo(t *testing.T, store *store_sqlite.Store, repo string) {
	t.Helper()
	var nodes []*graph.Node
	var edges []*graph.Edge
	var items []graph.SymbolFTSItem
	for _, owner := range []string{"io/file.go::File", "net/conn.go::Conn", "db/pool.go::Pool"} {
		path, typeName, _ := strings.Cut(owner, "::")
		closeID := repo + "/" + owner + ".Close"
		caller := repo + "/" + path + "::shutdown" + typeName
		nodes = append(nodes,
			&graph.Node{ID: closeID, Name: "Close", Kind: graph.KindMethod, RepoPrefix: repo, FilePath: repo + "/" + path, Language: "go", StartLine: 10, EndLine: 14},
			&graph.Node{ID: caller, Name: "shutdown" + typeName, Kind: graph.KindFunction, RepoPrefix: repo, FilePath: repo + "/" + path, Language: "go", StartLine: 20, EndLine: 24},
		)
		edges = append(edges, &graph.Edge{From: caller, To: closeID, Kind: graph.EdgeCalls, FilePath: repo + "/" + path, Line: 22, Origin: graph.OriginASTResolved, Confidence: .9})
		items = append(items, graph.SymbolFTSItem{NodeID: closeID, Tokens: "close " + typeName})
	}
	require.NoError(t, store.AddBatchChecked(nodes, edges))
	require.NoError(t, store.BulkUpsertSymbolFTS(repo, items))
}
