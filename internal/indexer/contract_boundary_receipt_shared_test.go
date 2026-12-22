package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// The graph is intentionally absent. Collection must remain a pure accepted
// parse operation even with unresolved constants and nonempty real routes.
func boundaryTestReceipt(t *testing.T, source string) contractBoundaryReceipt {
	t.Helper()
	idx := newTestIndexer(graph.New())
	idx.graph = nil
	idx.SetRepoPrefix("fixture")
	t.Cleanup(idx.Close)
	parsed, err := languages.NewGoExtractor().Extract("fixture/routes.go", []byte(source))
	require.NoError(t, err)
	if parsed.Tree != nil {
		defer parsed.Tree.Release()
	}
	receipt, err := idx.collectContractBoundaryReceipt(context.Background(), "fixture/routes.go", "go", []byte(source), parsed)
	require.NoError(t, err)
	return receipt
}

const receiptHandlerSource = `package fixture
import "net/http"
func register(r Router) { r.GET("/users", users) }
func users(w http.ResponseWriter,r *http.Request) {
 calculation := 1
 _ = calculation
 WriteJSON(w,200,map[string]any{"name":"Ada"})
}
`
