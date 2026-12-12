package mcp

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/savings"
)

// TestReadFamilyToolsRecordSavings pins the savings recording surface on a
// single-repo server (the issue-67 shape: one tracked repo, unprefixed
// nodes). Every read-family tool — read_file, get_file_summary,
// get_editing_context, get_symbol_source, batch_symbols, smart_context —
// must book an observation on a transferring call, and must book nothing
// when if_none_match hits. Before the lone-repo resolution fix none of
// the original four could, because the record sites sit behind
// resolveNodePath/resolveFilePath.
func TestReadFamilyToolsRecordSavings(t *testing.T) {
	srv, _, _ := newSingleRepoServer(t)
	ctx := context.Background()

	store, err := savings.Open("")
	require.NoError(t, err)
	srv.InitSavings(store, "")

	calls := func() int64 {
		return srv.tokenStats.snapshot()["calls_counted"].(int64)
	}
	require.Equal(t, int64(0), calls())

	etagOf := func(raw string) string {
		var parsed struct {
			ETag string `json:"etag"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &parsed))
		require.NotEmpty(t, parsed.ETag)
		return parsed.ETag
	}

	recordThenWarmPoll := func(name string, args map[string]any) {
		t.Helper()
		before := calls()
		res := callToolByName(t, srv, ctx, name, args)
		require.False(t, res.IsError, "%s must succeed: %s", name, textOfResult(t, res))
		afterTransfer := calls()
		require.Greater(t, afterTransfer, before, "%s must record a savings observation", name)

		replay := make(map[string]any, len(args)+1)
		for k, v := range args {
			replay[k] = v
		}
		replay["if_none_match"] = etagOf(textOfResult(t, res))
		res = callToolByName(t, srv, ctx, name, replay)
		require.False(t, res.IsError, "not-modified %s must succeed: %s", name, textOfResult(t, res))
		require.Equal(t, afterTransfer, calls(), "not-modified %s must not record", name)
	}

	recordThenWarmPoll("read_file", map[string]any{"path": "main.go"})
	recordThenWarmPoll("get_file_summary", map[string]any{"path": "main.go"})

	res := callToolByName(t, srv, ctx, "get_editing_context", map[string]any{"path": "main.go"})
	require.False(t, res.IsError)
	require.Equal(t, int64(3), calls(), "get_editing_context must record a savings observation")

	recordThenWarmPoll("get_symbol_source", map[string]any{"id": "main.go::Hello"})

	batchArgs := map[string]any{
		"ids":            []any{"myrepo/main.go::Hello"},
		"include_source": true,
	}
	// batch_symbols walks callers/callees with Detail:"brief", which
	// ends in query.stripMeta. On graph.New() that nils Meta on the
	// stored nodes, so the first payload includes Hello's signature and
	// the next does not. SQLite GetNode returns a copy, so a production
	// daemon is unaffected. Prime once so the baseline ETag is stable.
	prime := callToolByName(t, srv, ctx, "batch_symbols", batchArgs)
	require.False(t, prime.IsError, "batch_symbols prime must succeed: %s", textOfResult(t, prime))
	recordThenWarmPoll("batch_symbols", batchArgs)
	recordThenWarmPoll("smart_context", map[string]any{"task": "Hello"})

	snap := srv.tokenStats.snapshot()
	require.Greater(t, snap["tokens_returned"].(int64), int64(0))

	// Single-repo events attribute to the lone repo's prefix — the same
	// bucket key multi-repo mode would use — for every recording tool.
	ledger, lerr := store.Snapshot()
	require.NoError(t, lerr)
	require.NotNil(t, ledger.PerRepo["myrepo"], "events must land in the lone repo's per-repo bucket, got %v", ledger.PerRepo)
	require.Equal(t, calls(), ledger.PerRepo["myrepo"].CallsCounted)
}

// textOfResult extracts the first text content of a tool result.
func textOfResult(t *testing.T, res *mcplib.CallToolResult) string {
	t.Helper()
	for _, c := range res.Content {
		if tc, ok := c.(mcplib.TextContent); ok {
			return tc.Text
		}
	}
	t.Fatal("tool result has no text content")
	return ""
}

// TestExportContextSavingsBookedUnderExportContext pins the per-tool
// attribution of a delegating handler: export_context retrieves through
// smart_context, but the ledger row must carry the tool the caller invoked.
func TestExportContextSavingsBookedUnderExportContext(t *testing.T) {
	srv, _, _ := newSingleRepoServer(t)
	ctx := context.Background()

	store, err := savings.Open("")
	require.NoError(t, err)
	srv.InitSavings(store, "")

	res := callToolByName(t, srv, ctx, "export_context", map[string]any{"task": "Hello"})
	require.False(t, res.IsError, "export_context must succeed: %s", textOfResult(t, res))

	events, err := store.EventsSince(time.Time{})
	require.NoError(t, err)
	require.NotEmpty(t, events, "export_context must record a savings observation")
	for _, ev := range events {
		require.Equal(t, "export_context", ev.Tool)
	}
}

// TestGradedSmartContextRecordsSavings verifies that graded smart_context books
// token savings for every manifest entry that embeds source, skips booking on
// dry-run estimates and if_none_match hits, and never double-books (#713).
func TestGradedSmartContextRecordsSavings(t *testing.T) {
	srv, _, _ := newSingleRepoServer(t)
	ctx := context.Background()

	store, err := savings.Open("")
	require.NoError(t, err)
	srv.InitSavings(store, "")

	calls := func() int64 {
		return srv.tokenStats.snapshot()["calls_counted"].(int64)
	}

	// Dry-run estimate must not book any savings.
	est := callToolByName(t, srv, ctx, "smart_context", map[string]any{
		"task":     "Hello",
		"fidelity": "graded",
		"estimate": true,
	})
	require.False(t, est.IsError, "graded estimate must succeed: %s", textOfResult(t, est))
	require.Equal(t, int64(0), calls(), "estimate=true must not record savings")

	// Transferring graded smart_context must book once per manifest entry that
	// ships source (and nothing from the !graded flat branch).
	res := callToolByName(t, srv, ctx, "smart_context", map[string]any{
		"task":     "Hello",
		"fidelity": "graded",
	})
	require.False(t, res.IsError, "graded smart_context must succeed: %s", textOfResult(t, res))

	var payload struct {
		ETag            string `json:"etag"`
		ContextManifest struct {
			Entries []struct {
				Source string `json:"source"`
			} `json:"entries"`
		} `json:"context_manifest"`
	}
	require.NoError(t, json.Unmarshal([]byte(textOfResult(t, res)), &payload))
	require.NotEmpty(t, payload.ETag)

	var embedded int64
	for _, e := range payload.ContextManifest.Entries {
		if e.Source != "" {
			embedded++
		}
	}
	require.Greater(t, embedded, int64(0), "graded manifest must embed at least one symbol source")
	require.Equal(t, embedded, calls(), "graded smart_context must record one savings observation per embedded entry")

	snap := srv.tokenStats.snapshot()
	require.Greater(t, snap["tokens_returned"].(int64), int64(0))
	require.GreaterOrEqual(t, snap["tokens_saved"].(int64), int64(0))

	events, err := store.EventsSince(time.Time{})
	require.NoError(t, err)
	require.Len(t, events, int(embedded))
	for _, ev := range events {
		require.Equal(t, "smart_context", ev.Tool)
	}

	// A warm if_none_match poll must not record again.
	warm := callToolByName(t, srv, ctx, "smart_context", map[string]any{
		"task":          "Hello",
		"fidelity":      "graded",
		"if_none_match": payload.ETag,
	})
	require.False(t, warm.IsError, "not-modified graded smart_context must succeed: %s", textOfResult(t, warm))
	require.Equal(t, embedded, calls(), "not-modified graded smart_context must not record")
}
