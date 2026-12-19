//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestIndexedRustLocalizationProjectsTypedAnchorThroughFinalEnvelope(t *testing.T) {
	const (
		maxSymbols = 10
		task       = "--multiline with --replace causes duplicate output when a match spans multiple lines and printer prints the same match multiple times"
	)
	server := newIndexedRustTypedAnchorLocalizationServer(t)
	const (
		memberID = "rust-fixture/src/util.rs::Replacer<M>.replace_all"
		ownerID  = "rust-fixture/src/util.rs::Replacer"
	)
	var memberOfTargets []string
	for _, edge := range server.graph.GetOutEdges(memberID) {
		if edge.Kind == graph.EdgeMemberOf {
			memberOfTargets = append(memberOfTargets, edge.To)
		}
	}
	require.Equal(t, []string{ownerID}, memberOfTargets)
	require.NotNil(t, server.graph.GetNode(ownerID), "generic impl member_of target must resolve to the bare declaration")

	envelope := callIndexedRustTypedAnchorLocalization(t, server, task, maxSymbols)

	require.LessOrEqual(t, len(envelope.Evidence), maxSymbols, "max_symbols must bound the packed evidence: %#v", envelope.Evidence)
	require.LessOrEqual(t, len(envelope.Symbols), maxSymbols, "max_symbols must bound the symbol projection: %#v", envelope.Symbols)

	found := false
	for _, evidence := range envelope.Evidence {
		if filepath.Base(evidence.File) != "util.rs" || evidence.Name != "replace_all" {
			continue
		}
		found = true
		require.Equal(t, localizationProvenanceTypedAnchorProjection, evidence.Provenance, "expected projected evidence, got %#v", envelope.Evidence)
		break
	}
	require.True(t, found, "expected typed-anchor projection to retain util.rs::replace_all, got %#v", envelope.Evidence)
}
