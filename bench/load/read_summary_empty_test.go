package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// An edit cell's editors read get_file_summary between edits. Under write
// load the product can answer with an empty, pending summary (no nodes while
// the store is busy). Each such answer is marked on its attempt and counted
// per tool, so a run JSON shows how many empty summaries it served.
func TestEmptyFileSummaryCountedInRunReport(t *testing.T) {
	const pending = `"freshness":{"graph_freshness":"pending","complete":false,"reason":"store_busy"}`
	for _, tc := range []struct {
		name, body, operation, role string
		strict, want                bool
	}{
		{name: "empty_pending", body: `{"nodes":[],"edges":[],"total_nodes":0,"total_edges":0,` + pending + `}`, want: true},
		{name: "null_nodes", body: `{"nodes":null,"edges":null,"total_nodes":0,` + pending + `}`, want: true},
		{name: "empty_without_freshness", body: `{"nodes":[],"total_nodes":0}`, want: true},
		{name: "populated", body: `{"nodes":[{"id":"main.go::Run"}],"total_nodes":1,` + pending + `}`},
		{name: "no_nodes_field", body: `{"total_nodes":0}`},
		{name: "not_json", body: "nodes: none"},
		{name: "editing_context", body: `{"nodes":[],` + pending + `}`, operation: "editing_context"},
		{name: "strict_probe", body: `{"nodes":[],` + pending + `}`, role: "probe", strict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operation, role := tc.operation, tc.role
			if operation == "" {
				operation = "summary"
			}
			if role == "" {
				role = "workload"
			}
			peer := &readFreshnessPolicyPeer{data: partialMetadataWire(t, tc.body)}
			args := map[string]any{"operation": operation}
			r := request{Tool: "read", Operation: operation, Arguments: args}
			var rows []Attempt
			var err error
			if tc.strict {
				_, rows, err = callEditProbeTool(context.Background(), peer, r, args, role, 0, 0, 0, time.Second, waitContext)
			} else {
				_, rows, err = callTool(context.Background(), peer, r, args, role, 0, 0, 0, time.Second, waitContext)
			}
			require.NoError(t, err, "an empty summary stays an RPC success")
			require.Len(t, rows, 1)
			require.Equal(t, 1, peer.calls, "observation cannot authorize another RPC")
			require.Equal(t, "success", rows[0].Outcome)
			marked, observed := partialMetadataFields(t, rows[0])["read_summary_empty"]
			if tc.want {
				require.Equal(t, true, marked)
			} else {
				require.False(t, observed, "only an explicit empty get_file_summary answer is marked")
			}
		})
	}

	// The count lives on read.summary's tool row: one per empty answer,
	// zero (not absent) when summaries were read and none was empty.
	var attempts []Attempt
	for _, body := range []string{
		`{"nodes":[],"total_nodes":0,` + pending + `}`,
		`{"nodes":[{"id":"main.go::Run"}],"total_nodes":1}`,
		`{"nodes":null,"total_nodes":0,` + pending + `}`,
	} {
		args := map[string]any{"operation": "summary"}
		r := request{Tool: "read", Operation: "summary", Arguments: args}
		_, rows, err := callTool(context.Background(), &readFreshnessPolicyPeer{data: partialMetadataWire(t, body)}, r, args, "workload", 0, 0, 0, time.Second, waitContext)
		require.NoError(t, err)
		attempts = append(attempts, rows...)
	}
	metrics := summarize(attempts, 1, "workload")
	require.Equal(t, float64(2), partialMetadataFields(t, metrics["read.summary"])["empty_summaries"])

	none := summarize(attempts[1:2], 1, "workload")
	require.Equal(t, float64(0), partialMetadataFields(t, none["read.summary"])["empty_summaries"], "summaries read, none empty")

	other := summarize([]Attempt{{Tool: "read.editing_context", Role: "workload", Outcome: "success"}}, 1, "workload")
	require.NotContains(t, partialMetadataFields(t, other["read.editing_context"]), "empty_summaries", "only get_file_summary carries the count")
	require.NotContains(t, partialMetadataFields(t, ToolMetrics{}), "empty_summaries", "historical rows stay unobserved")
}
