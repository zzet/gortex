//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

func TestContractProjectedConsumerPublishesTheMixedAcceptedAttachment(t *testing.T) {
	testContractProjectedConsumerPublishesMixedAcceptedAttachment(t, time.Minute, true)
}

func TestContractProjectedConsumerProofPreservesSelectedEvidence(t *testing.T) {
	idx, store := newSQLiteIndexer(t)
	idx.SetRepoPrefix("fixture")
	src := generatedParserTestSource("\nTS_PUBLIC const TSLanguage *tree_sitter_demo(void) { return &language; }\n")
	result, recognized := generatedTreeSitterParserProjection("src/parser.c", "c", src)
	require.True(t, recognized)
	idx.applyRepoPrefix(result.Nodes, result.Edges)
	// Real persisted numeric metadata is decoded as JSON numbers. Keep the
	// selected enrichment and resolved external include, rather than deleting
	// these fields to make a raw-extraction differential pass.
	result.Nodes[1].Meta["selected_enrichment"] = "preserved"
	result.Edges[0].To = "external::tree_sitter/parser.h"
	result.Edges[0].Origin = graph.OriginASTResolved
	require.NoError(t, store.AddBatchChecked(result.Nodes, result.Edges))
	file := ContractFollowupFile{RepoPrefix: "fixture", Path: "fixture/src/parser.c", Language: "c"}
	projection, err := store.LayerContractFileProjectionContext(t.Context(), "fixture", []string{file.Path})
	require.NoError(t, err)
	nodes := projection.FileNodes[file.Path]
	var ids []string
	for _, node := range nodes {
		ids = append(ids, node.ID)
	}
	outgoing, truncated, err := graph.GetOutEdgesByNodeIDsWithMetadataContext(t.Context(), store, ids, graph.ContractProjectionRowLimit)
	require.NoError(t, err)
	require.False(t, truncated)
	var edges []*graph.Edge
	for _, id := range ids {
		edges = append(edges, outgoing[id]...)
	}
	require.True(t, idx.contractGeneratedCoreProof(t.Context(), file, src, nodes, edges, store))
	for _, node := range nodes {
		if node.Kind == graph.KindFunction {
			require.Equal(t, "preserved", node.Meta["selected_enrichment"])
		}
	}
	// The ordinary hash remains byte-for-byte identical to the pre-projection
	// policy, while the projected hash travels through the existing Policy field.
	ordinary, err := contractFollowupPolicy(idx, "c")
	require.NoError(t, err)
	oldJSON, err := json.Marshal(struct {
		Config                                    any
		EventBus                                  any
		Parser, PostExtraction                    int
		ContractPolicy, RecordPolicy, MatchPolicy string
	}{contractExtractionSettings(idx.config), idx.eventBusBoundaries(), extractorVersionForLang("c"), postExtractionPolicyVersion, contractExtractionPolicyVersion, contracts.RecordFingerprintVersion, contracts.MatchDependencyKeyVersion})
	require.NoError(t, err)
	require.Equal(t, contractInputHash(oldJSON), ordinary)
	projected, err := contractBoundaryPolicy(idx, "c", generatedParserProjectionPolicyVersion)
	require.NoError(t, err)
	mode, err := idx.contractFollowupPolicyMode("c", projected)
	require.NoError(t, err)
	require.True(t, mode)
	mode, err = idx.contractFollowupPolicyMode("c", ordinary)
	require.NoError(t, err)
	require.False(t, mode)
	_, err = idx.contractFollowupPolicyMode("c", "unrecognized-policy")
	require.ErrorIs(t, err, graph.ErrContractProjectionStale)
	for _, mode := range []string{"missing_public", "extra_public", "wrong_public", "wrong_span", "stale_version", "missing_marker", "wrong_signature", "missing_include", "wrong_include", "malformed_source", "full_parser_config"} {
		t.Run(mode, func(t *testing.T) {
			encoded, err := json.Marshal(nodes)
			require.NoError(t, err)
			var selected []*graph.Node
			require.NoError(t, json.Unmarshal(encoded, &selected))
			encoded, err = json.Marshal(edges)
			require.NoError(t, err)
			var selectedEdges []*graph.Edge
			require.NoError(t, json.Unmarshal(encoded, &selectedEdges))
			candidateSource := src
			var public *graph.Node
			for _, node := range selected {
				if node.Kind == graph.KindFunction {
					public = node
				}
			}
			require.NotNil(t, public)
			switch mode {
			case "missing_public":
				for i, node := range selected {
					if node.Kind == graph.KindFunction {
						selected = append(selected[:i], selected[i+1:]...)
						break
					}
				}
			case "extra_public":
				selected = append(selected, &graph.Node{ID: "fixture/src/parser.c::extra", Kind: graph.KindFunction, Name: "extra"})
			case "wrong_public":
				public.Name = "different"
			case "wrong_span":
				public.EndLine++
			case "stale_version":
				public.Meta[generatedParserProjectionVersionMetaKey] = generatedParserProjectionPolicyVersion - 1
			case "missing_marker":
				delete(public.Meta, generatedParserProjectionMetaKey)
			case "wrong_signature":
				public.Meta["signature"] = "different"
			case "missing_include":
				for i, edge := range selectedEdges {
					if edge.Kind == graph.EdgeImports {
						selectedEdges = append(selectedEdges[:i], selectedEdges[i+1:]...)
						break
					}
				}
			case "wrong_include":
				for _, edge := range selectedEdges {
					if edge.Kind == graph.EdgeImports {
						edge.To = "external::wrong.h"
					}
				}
			case "malformed_source":
				candidateSource = []byte(strings.ReplaceAll(string(src), "#define STATE_COUNT", "#define MISSING_MARKER"))
			case "full_parser_config":
				idx.config.IndexGeneratedParsers = true
				defer func() { idx.config.IndexGeneratedParsers = false }()
			}
			require.False(t, idx.contractGeneratedCoreProof(t.Context(), file, candidateSource, selected, selectedEdges, store), "unproved selected evidence cannot certify a projection")
		})
	}
}
