//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/query"
)

// TestFindUsages_SummaryJSON pins the completeness rollup on the plain
// JSON path: the split (refs / files / test refs) an agent needs to know
// the usage list already covers tests.
func TestFindUsages_SummaryJSON(t *testing.T) {
	srv, fooID, unusedID := usagesSummaryServer(t)

	var resp struct {
		UsageSummary *query.UsageSummary `json:"usage_summary"`
	}
	require.NoError(t, json.Unmarshal([]byte(findUsagesText(t, srv, map[string]any{"id": fooID})), &resp))
	require.NotNil(t, resp.UsageSummary, "usage_summary must be present for a referenced symbol")
	require.Equal(t, 4, resp.UsageSummary.NRefs, "n_refs")
	require.Equal(t, 3, resp.UsageSummary.NFiles, "n_files")
	require.Equal(t, 1, resp.UsageSummary.NTestRefs, "n_test_refs")

	// A symbol with no usages carries the zero-edge caveat, not an
	// all-zero summary — the summary must be omitted entirely.
	var empty map[string]any
	require.NoError(t, json.Unmarshal([]byte(findUsagesText(t, srv, map[string]any{"id": unusedID})), &empty))
	_, has := empty["usage_summary"]
	require.False(t, has, "usage_summary must be omitted for a symbol with no usages")
}

// TestFindUsages_SummaryGCX pins the rollup on the GCX wire path: the
// three counts ride in the response meta.
func TestFindUsages_SummaryGCX(t *testing.T) {
	srv, fooID, _ := usagesSummaryServer(t)
	out := findUsagesText(t, srv, map[string]any{"id": fooID, "format": "gcx"})
	require.Contains(t, out, "n_refs=4")
	require.Contains(t, out, "n_files=3")
	require.Contains(t, out, "n_test_refs=1")
}

// TestFindUsages_SummaryTOON pins the rollup on the TOON wire path.
func TestFindUsages_SummaryTOON(t *testing.T) {
	srv, fooID, _ := usagesSummaryServer(t)
	out := findUsagesText(t, srv, map[string]any{"id": fooID, "format": "toon"})
	require.Contains(t, out, "usage_summary")
	require.Contains(t, out, "n_refs")
	require.Contains(t, out, "n_test_refs")
	// The tabular edge section must still be present alongside the rollup.
	require.True(t, strings.Contains(out, "edges") || strings.Contains(out, "nodes"),
		"TOON must retain the subgraph body, not just the summary")
}
