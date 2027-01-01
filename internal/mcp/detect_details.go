package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"
)

// A changeset_id names immutable evidence, never a recipe for repeating a
// diff. Keep only encoded values, not the graph reader or a checkout lease.
type detectSnapshot struct {
	Root, Repo                     string
	Checks                         detectInclude
	Access, Ceiling, View, Overlay string
	Checkout, Incarnation          string
	Revision                       uint64
	RevisionKnown                  bool
}

func (s *Server) detectSnapshot(ctx context.Context, target detectTarget) detectSnapshot {
	snap := detectSnapshot{Root: target.root, Repo: target.prefix, Checks: target.include,
		Access: s.changeScope(ctx), Ceiling: detectSessionIdentity(s.sessionRepoCeiling(ctx)), View: requestOverlayViewCacheKey(ctx)}
	if control := checkoutControlFromContext(ctx); control != nil && control.CheckoutScoped {
		snap.Checkout, snap.Incarnation = control.Checkout.CheckoutID, control.Checkout.Incarnation
	}
	if overlay, ok := overlayRequestSnapshotFromContext(ctx); ok {
		snap.Overlay = hashOverlayFiles(overlay.files)
	}
	snap.Revision, snap.RevisionKnown = readerSearchMutationRevision(s.readerFor(ctx))
	return snap
}

func (snapshot detectSnapshot) current(ctx context.Context, s *Server) bool {
	return !requestViewFromContext(ctx).baseCorpusChanged() &&
		snapshot == s.detectSnapshot(ctx, detectTarget{root: snapshot.Root, prefix: snapshot.Repo, include: snapshot.Checks})
}

type detectSaved[T any] struct {
	Snapshot detectSnapshot
	Complete bool
	Evidence map[string]T
}

func (s *Server) detectSummaryWithDetails(ctx context.Context, req mcp.CallToolRequest, snapshot detectSnapshot, result, detail map[string]any) (*mcp.CallToolResult, error) {
	if len(detail) == 0 {
		return detectSummaryJSON(ctx, req, result)
	}
	unavailable := func(reason string) (*mcp.CallToolResult, error) {
		delete(result, "changeset_id")
		delete(result, "next_cursor")
		result["detail_unavailable"] = reason
		return detectSummaryJSON(ctx, req, result)
	}
	owner, err := changeOwner(ctx)
	if err != nil {
		return unavailable("session_required")
	}
	raw, err := json.Marshal(detectSaved[any]{snapshot, result["complete"] == true, detail})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(raw)+changeRecordOverhead > changeSessionMaxBytes {
		return unavailable("changeset_too_large")
	}
	rec, err := newChangeRecord()
	if err != nil {
		return unavailable("snapshot_store_unavailable")
	}
	rec.state = raw
	result["changeset_id"] = rec.id
	result["next_cursor"] = encodeResumeCursor(0, rec.id)
	res, err := detectSummaryJSON(ctx, req, result)
	if err != nil || res.IsError {
		return res, err
	}
	if err := s.detectPages.saveClosed(ctx, owner, rec); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return unavailable("snapshot_store_unavailable")
	}
	return res, nil
}

func detectDetailRequested(req mcp.CallToolRequest) bool {
	_, id := req.GetArguments()["changeset_id"]
	_, cursor := req.GetArguments()["cursor"]
	return id || cursor
}

func staleDetectCursor() *mcp.CallToolResult {
	return NewStructuredErrorResult(StructuredError{ErrorCode: ErrorCode(changeStaleCursor),
		Message: "This cursor does not name saved detection details in this session and graph view. Repeat change.detect with include."})
}

func (s *Server) detectDetailPage(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, cursor := req.GetString("changeset_id", ""), req.GetString("cursor", "")
	if id == "" || cursor == "" {
		return invalidDetectArgument("saved detection details need both changeset_id and cursor"), nil
	}
	args := req.GetArguments()
	if args["scope"] != nil || args["base_ref"] != nil || args["path"] != nil || args["include"] != nil || args["offset"] != nil {
		return invalidDetectArgument("saved detection details do not take diff selectors, include or offset; omit changeset_id and cursor to run a new detection"), nil
	}
	fresh := takeRequestFreshness(&req)
	if args["answer_deadline"] != nil || detectPublicationRequested(req) || fresh.requireFresh || fresh.hasDeadline || fresh.scope != "" || fresh.err != nil {
		return invalidDetectArgument("saved detection details do not take freshness or publication waits; request these on the initial detection"), nil
	}
	start, tag := decodeTaggedCursor(cursor)
	owner, err := changeOwner(ctx)
	if err != nil || tag != id || cursor != encodeResumeCursor(start, tag) {
		return staleDetectCursor(), nil
	}
	record, err := s.detectPages.read(owner, id)
	if err != nil {
		return staleDetectCursor(), nil
	}
	var saved detectSaved[[]json.RawMessage]
	if err := json.Unmarshal(record.state, &saved); err != nil {
		return nil, err
	}
	snap := saved.Snapshot
	if refusal := s.detectCheckPolicy(ctx, snap.Checks); refusal != nil {
		return refusal, nil
	}
	root, repo, err := s.resolveDetectRoot(ctx, req.GetString("repo", snap.Repo))
	if err != nil || root != snap.Root || repo != snap.Repo || !snap.current(ctx, s) {
		return staleDetectCursor(), nil
	}
	return renderDetectPage(ctx, req, id, start, saved)
}

// The middleware takes this snapshot before dispatch and attaches the same
// envelope afterward. Reserve its encoded size before committing a cursor.
type detectWarmupKey struct{}

func detectRiderReserve(ctx context.Context) int {
	reserve := changeRiderReserve(ctx, false)
	if env, ok := ctx.Value(detectWarmupKey{}).(warmupEnvelope); ok {
		encoded, _ := json.Marshal(env)
		reserve += len(`,"warming":`) + len(encoded)
	}
	return reserve
}

// Page one stable ordering of the saved sections. The byte cost of every
// raw JSON row is known; never cut a command, lose a row to generic response
// trimming, or issue a cursor which repeats the same offset.
func renderDetectPage(ctx context.Context, req mcp.CallToolRequest, id string, start int, saved detectSaved[[]json.RawMessage]) (*mcp.CallToolResult, error) {
	rows := make(map[string][]json.RawMessage)
	page := map[string]any{"changeset_id": id, "saved": true, "complete": saved.Complete, "evidence": rows}
	budget, limit := effectiveBudget(req), req.GetInt("limit", 0)
	if budget > 0 {
		budget = max(1, budget-detectRiderReserve(ctx))
	}
	page["next_cursor"] = encodeResumeCursor(changeSessionMaxBytes, id)
	head, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	used, skip, count := len(head), start, 0
	// Put the requested evidence before the inventory. Long lists of
	// declaration IDs should not force another page just to see the tests.
	first := []string{"reasons", "verification_command", "test_targets", "run_commands", "inferred_candidates", "inferred_run_commands", "unresolved", "uncovered"}
	remaining := slices.DeleteFunc(slices.Sorted(maps.Keys(saved.Evidence)), func(key string) bool { return slices.Contains(first, key) })
	for _, key := range append(first, remaining...) {
		section := saved.Evidence[key]
		if skip >= len(section) {
			skip -= len(section)
			continue
		}
		section = section[skip:]
		skip = 0
		used += len(key) + len(`"":[],`)
		for i, row := range section {
			used += len(row) + 1
			if (budget > 0 && used > budget) || (limit > 0 && count >= limit) {
				if count == 0 {
					return responseBudgetError(used+detectRiderReserve(ctx), effectiveBudget(req)), nil
				}
				page["next_cursor"] = encodeResumeCursor(start+count, id)
				return mcp.NewToolResultJSON(page)
			}
			count++
			rows[key] = section[:i+1]
		}
	}
	if count == 0 {
		return staleDetectCursor(), nil
	}
	delete(page, "next_cursor")
	return mcp.NewToolResultJSON(page)
}

func detectSummaryJSON(ctx context.Context, req mcp.CallToolRequest, result map[string]any) (*mcp.CallToolResult, error) {
	res, err := mcp.NewToolResultJSON(result)
	if budget := effectiveBudget(req); err == nil && budget > 0 {
		if needed := len(toolResultText(res)) + detectRiderReserve(ctx); needed > budget {
			return responseBudgetError(needed, budget), nil
		}
	}
	return res, err
}
