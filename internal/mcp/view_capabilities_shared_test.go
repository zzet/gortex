package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// declareProducer states one producer's contribution for an already published
// generation.
//
// Publishing seals the payload, so the store's own writer refuses the row —
// a real build declares its producers before it publishes. The completeness
// union reads the table directly, so a second connection is how a test says
// what a build declared without unsealing anything.
func (v *viewStack) declareProducer(
	t *testing.T,
	generation int64,
	id graphview.CapabilityID,
	state store_sqlite.ProducerState,
) {
	t.Helper()
	raw, err := sql.Open("sqlite", v.dbPath)
	if err != nil {
		t.Fatalf("open the store for a producer row: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec(
		`INSERT OR REPLACE INTO generation_producer_completeness (view_gen, producer, state, reason)
		 VALUES (?, ?, ?, '')`,
		generation, string(id), string(state)); err != nil {
		t.Fatalf("declare %s as %s: %v", id, state, err)
	}
}

// callHandler drives one request through the whole middleware into a real
// handler, so a leaf that reads its own arguments sees them.
func (v *viewStack) callHandler(
	t *testing.T,
	cwd, tool string,
	args map[string]any,
	handler func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error),
) (*mcplib.CallToolResult, error) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	req := mcplib.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = args
	ctx := WithSessionCWD(WithSessionID(context.Background(), viewTestSession), cwd)
	return v.srv.wrapToolHandler(handler)(ctx, req)
}

// stubLeaf is a handler that does nothing but answer, for the cases where the
// gate must refuse before any handler runs.
func stubLeaf(_ context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	return mcplib.NewToolResultText(`{"ok":true}`), nil
}

// impactRow runs the repo-wide impact ranking and returns the row it scored
// for id. The session names no working directory, so the ranking's candidate
// set is the whole reader and the two calls differ only in which reader
// answers: the base corpus, or the view the selector names.
func (v *viewStack) impactRow(t *testing.T, view map[string]any, id string) map[string]any {
	t.Helper()
	args := map[string]any{"refresh_cochange": false}
	if view != nil {
		args[viewArgName] = view
	}
	res, err := v.callHandler(t, "", "analyze", args, v.srv.handleAnalyzeImpactComposite)
	if err != nil {
		t.Fatalf("analyze impact: %v", err)
	}
	if res.IsError {
		t.Fatalf("analyze impact: %s", viewResultText(t, res))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(viewResultText(t, res)), &payload); err != nil {
		t.Fatalf("unmarshal the impact response: %v", err)
	}
	rows, _ := payload["symbols"].([]any)
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		if row["id"] == id {
			return row
		}
	}
	t.Fatalf("the ranking scored no row for %s: %s", id, viewResultText(t, res))
	return nil
}
