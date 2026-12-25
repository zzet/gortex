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
	"github.com/zzet/gortex/internal/graph/store_sqlite"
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

// A layer can claim a symbol's file and also mark the symbol, because an edge
// of it that another file records has changed. A reader then hides the older
// edge, so a fold that keeps it would be refused.
func TestFoldOfAMarkedSymbolAtAClaimedPathIsAccepted(t *testing.T) {
	f, c, _ := mcpChainFixture(t, builderTreeA(), false)
	layer := func(name, path, edgeTarget string) (int64, *store_sqlite.Store) {
		id, handle, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{
			OwnerKind: "ref_view", GraphID: "graph-fold", LayerID: name,
			GenerationKind: "commit", TreeOID: "tree-" + name, CreatedAt: 10,
		})
		require.NoError(t, err)
		if path == "" {
			return id, handle
		}
		require.NoError(t, handle.AddBatchChecked(
			[]*graph.Node{{ID: path + "::Symbol", Kind: graph.KindFunction, Name: "Symbol", FilePath: path, RepoPrefix: "repo", StartLine: 1, EndLine: 2}},
			[]*graph.Edge{{From: "repo/guard.go::Symbol", To: edgeTarget, Kind: graph.EdgeArgOf, FilePath: "repo/use.go", Line: 4}},
		))
		require.NoError(t, handle.SetFileMasks([]store_sqlite.FileMask{{RepoPrefix: "repo", FilePath: path, Mode: store_sqlite.OwnershipReplace}}))
		return id, handle
	}
	lower, _ := layer("lower", "repo/use.go", "unresolved::take")
	upper, handle := layer("upper", "repo/guard.go", "repo/core.go::Compute")
	require.NoError(t, handle.SetEdgeSourceMasks([]store_sqlite.EdgeSourceMask{{SourceID: "repo/guard.go::Symbol", Mode: store_sqlite.OwnershipReplace}}))

	folded, _ := layer("folded", "", "")
	chain := []int64{lower, upper}
	_, _, err := c.copyChainAtOnce(t.Context(), chain, folded)
	require.NoError(t, err)
	require.NoError(t, c.verifyFlattenedChain(t.Context(), f.route().CommitGenerationID, chain, folded))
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
