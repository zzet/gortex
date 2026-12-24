//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

// A type that a route takes or returns carries its fields as a pointer
// (Meta["shape"]). The fold has to compare the fields, not the address.
func TestFoldOfAChainWithAContractShapeIsAccepted(t *testing.T) {
	api := func(field string) string {
		return `package fixture

import (
	"encoding/json"
	"net/http"
)

type itemRequest struct {
	` + field + ` string ` + "`json:\"pattern\"`" + `
}

func register(mux *http.ServeMux) { mux.HandleFunc("POST /v1/items", serveItem) }

func serveItem(w http.ResponseWriter, r *http.Request) {
	var req itemRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
}
`
	}
	tree := builderTreeA()
	tree["api.go"] = api("Pattern")
	f, c, l := mcpChainFixture(t, tree, false)
	var top CheckoutCycle
	for i := range 3 {
		top = mcpEdit(t, l, f, func() {
			require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "api.go"), []byte(api(fmt.Sprintf("Pattern%d", i))), 0o600))
		})
	}
	require.Greater(t, top.DirtyChainDepth, 1)
	require.NotNil(t, f.store.AtGeneration(top.DirtyGenerationID).GetNode("repo/api.go::itemRequest").Meta["shape"])
	commit, found, err := f.catalog.GetViewGeneration(t.Context(), f.route().CommitGenerationID)
	require.NoError(t, err)
	require.True(t, found)
	_, err = c.flattenDirtyChain(t.Context(), commit, top.DirtyGenerationID)
	require.NoError(t, err)
}

func TestFoldComparisonSeesAChangedShape(t *testing.T) {
	node := func(field string) *graph.Node {
		shape := &contracts.Shape{Kind: "struct", Fields: []contracts.ShapeField{{Name: field, Type: "string"}}}
		return &graph.Node{ID: "repo/api.go::itemRequest", Meta: map[string]any{
			"shape": shape, "contract_meta": map[string]any{"request_shape": shape},
		}}
	}
	require.Equal(t, renderFoldNode(node("Pattern")), renderFoldNode(node("Pattern")))
	require.NotEqual(t, renderFoldNode(node("Pattern")), renderFoldNode(node("Query")))
}

func TestFoldComparisonSeesChangedEdgeMetadata(t *testing.T) {
	edge := func(field string) *graph.Edge {
		return &graph.Edge{From: "repo/api.go::register", To: "repo/api.go::itemRequest", Meta: map[string]any{
			"shape": &contracts.Shape{Kind: "struct", Fields: []contracts.ShapeField{{Name: field, Type: "string"}}},
		}}
	}
	require.Equal(t, renderFoldEdge(edge("Pattern")), renderFoldEdge(edge("Pattern")))
	require.NotEqual(t, renderFoldEdge(edge("Pattern")), renderFoldEdge(edge("Query")))
}
