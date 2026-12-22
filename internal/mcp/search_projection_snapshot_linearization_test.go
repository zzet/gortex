//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// #1015 requires one immutable pending snapshot per request. This test first
// proves a real authorized selection after its own ACK, then makes an actual
// independent publication while that already assembled response is held.
// It does not assert historical membership in the retained Linux failure.
func TestRegisteredSearchCompletesItsCapturedAuthorizedVersion(t *testing.T) {
	for _, transition := range []string{"same_file_distinct_symbol", "sibling_file_distinct_symbol", "checked_same_bytes_COW", "caller_cancellation"} {
		t.Run(transition, func(t *testing.T) {
			s, backend, base, path, original := snapshotFacadeFixture(t)
			peer := path
			if transition == "sibling_file_distinct_symbol" {
				peer = filepath.Join(filepath.Dir(path), "peer.go")
				ack := snapshotRegisteredCall(t, s, base, 12, "edit", map[string]any{"operation": "write", "target": map[string]any{"file": peer}, "content": "package probe\n\nfunc NeighborBefore() int { return 2 }\n", "output": map[string]any{"format": "json"}})
				require.False(t, ack.IsError, resultText(ack))
				require.Equal(t, true, extractTextResult(t, ack)["readback_exact"])
			}
			caller, cancel := context.WithCancel(base)
			defer cancel()
			captured, ok := s.facades.legacy("search_symbols")
			require.True(t, ok)
			type selection struct {
				ctx    context.Context
				result *mcplib.CallToolResult
				err    error
			}
			selected := make(chan selection, 1)
			released := make(chan struct{})
			release := sync.OnceFunc(func() { close(released) })
			leafDone := make(chan struct{})
			s.facades.capture(captured.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
				defer close(leafDone)
				result, err := captured.handler(ctx, req)
				selected <- selection{ctx: ctx, result: result, err: err}
				<-released
				return result, err
			})
			type answer struct {
				result *mcplib.CallToolResult
				err    error
			}
			answered := make(chan answer, 1)
			var worker sync.WaitGroup
			worker.Add(1)
			t.Cleanup(func() { release(); worker.Wait() })
			go func() {
				defer worker.Done()
				result, err := externalVersionRegisteredCall(s, caller, 20, "search", snapshotSearchArgs())
				answered <- answer{result: result, err: err}
			}()
			var owned selection
			select {
			case owned = <-selected:
			case early := <-answered:
				raw, marshalErr := json.Marshal(early.result)
				t.Fatalf("registered search returned before its capture barrier: result_json=%s marshal_error=%v protocol_error=%v", raw, marshalErr, early.err)
			case <-time.After(3 * time.Second):
				t.Fatal("actual registered search did not reach its completed leaf")
			}
			leafJSON, leafJSONErr := json.Marshal(owned.result)
			t.Logf("captured_leaf_json=%s marshal_error=%v leaf_error=%v", leafJSON, leafJSONErr, owned.err)
			require.NoError(t, leafJSONErr)
			require.NoError(t, owned.err)
			rows := snapshotTargetRows(t, owned.result)
			require.NoError(t, validateRequestProjections(owned.ctx), "the actual selected file owners were current at bind/leaf")
			before := snapshotPhysicalTarget(t, path)
			facts := owned.ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
			facts.mu.RLock()
			borrowedCount := len(facts.entries)
			facts.mu.RUnlock()
			if transition == "sibling_file_distinct_symbol" {
				require.Equal(t, 2, borrowedCount, "prove the query also borrowed the sibling's pending version")
			}
			switch transition {
			case "caller_cancellation":
				cancel()
			case "checked_same_bytes_COW":
				pendingFileProjections.markSuspect(path)
				current := snapshotRegisteredCall(t, s, base, 30, "read", map[string]any{"operation": "source", "target": map[string]any{"symbol": "main.go::Target"}, "context": map[string]any{"context_lines": 0}, "output": map[string]any{"format": "json"}})
				require.False(t, current.IsError, resultText(current))
				latest := liveEntry(pendingFileProjections, path)
				require.NotSame(t, original, latest)
				require.Zero(t, latest.commitSeq)
				require.Same(t, original.layer, latest.layer)
				require.True(t, latest.readVersionChecked)
			default:
				ack := snapshotRegisteredCall(t, s, base, 30, "edit", snapshotEditArgs(peer, "NeighborBefore", "Neighbor"))
				require.False(t, ack.IsError, resultText(ack))
				fields := extractTextResult(t, ack)
				require.Equal(t, true, fields["readback_exact"])
				t.Logf("actual peer ACK: %v", fields)
			}
			after := snapshotPhysicalTarget(t, path)
			if transition == "same_file_distinct_symbol" {
				require.NotEqual(t, before, after, "the peer physically changed this file, preserving Target")
			} else {
				require.Equal(t, before, after, "the query target's physical bytes remain unchanged")
			}
			if transition != "caller_cancellation" {
				require.ErrorIs(t, validateRequestProjections(owned.ctx), projectionSuperseded, "shared old facts remain invalid; snapshot semantics must be search-specific")
			}
			require.Nil(t, backend.GetNode("main.go::Target"), "the response must use its selected layer, not newly published canonical rows")
			release()
			worker.Wait()
			<-leafDone
			response := <-answered
			finalJSON, finalJSONErr := json.Marshal(response.result)
			t.Logf("transition=%s borrowed=%d before_sha=%x after_sha=%x captured_leaf_json=%s final_json=%s marshal_error=%v protocol_error=%v", transition, borrowedCount, before, after, leafJSON, finalJSON, finalJSONErr, response.err)
			require.NoError(t, finalJSONErr)
			if transition == "caller_cancellation" {
				require.ErrorIs(t, caller.Err(), context.Canceled)
				if response.result != nil {
					require.True(t, response.result.IsError)
				} else {
					require.Error(t, response.err)
				}
				return
			}
			require.NoError(t, response.err)
			require.Equal(t, rows, snapshotTargetRows(t, response.result), "the answer must retain its one authorized immutable selection")
			fields := extractTextResult(t, response.result)
			freshness, ok := fields["freshness"].(map[string]any)
			require.True(t, ok, "retain the existing honest canonical-index drift rider")
			require.Equal(t, []any{map[string]any{"file": "main.go"}}, freshness["stale_files"])
			require.NotEmpty(t, freshness["stale_hint"])
			require.Len(t, freshness, 2)
			for _, key := range []string{"state", "file_view", "readback_exact", "not_modified", "current", "latest"} {
				require.NotContains(t, freshness, key, "snapshot completion cannot claim latest-at-response credit")
				require.NotContains(t, fields, key)
			}
			delete(fields, "freshness")
			require.Equal(t, extractTextResult(t, owned.result), fields, "the semantic answer must stay exactly the selected capture")
			require.NotNil(t, response.result.Meta)
			for key, value := range owned.result.Meta.AdditionalFields {
				require.Equal(t, value, response.result.Meta.AdditionalFields[key], "selected scope metadata must survive: %s", key)
			}
			require.Equal(t, map[string]any{"canonical_tool": "search_symbols", "facade": "search", "operation": "symbols", "surface_version": "facade-v1"}, response.result.Meta.AdditionalFields["gortex_facade"])
			require.ErrorIs(t, validateRequestProjections(context.WithoutCancel(owned.ctx)), projectionSuperseded, "a successful captured answer must not revive old shared facts")
		})
	}
}

func TestSearchCallerOwnedOldFactsCannotHideANewerOwnACK(t *testing.T) {
	s, _, base, path, _ := snapshotFacadeFixture(t)
	leaf, ok := s.facades.legacy("search_symbols")
	require.True(t, ok)
	selected := make(chan context.Context, 2)
	s.facades.capture(leaf.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		result, err := leaf.handler(ctx, req)
		selected <- ctx
		return result, err
	})
	first := snapshotRegisteredCall(t, s, base, 20, "search", snapshotSearchArgs())
	snapshotTargetRows(t, first)
	old := context.WithoutCancel(<-selected) // Remove normal SDK-return cancellation only, retaining the actual sealed slot and old facts.
	capture, _ := old.Value(pendingSymbolCaptureKey{}).(*pendingSymbolCapture)
	require.NotNil(t, capture)
	require.NotEmpty(t, capture.entries, "the first real dispatch must have sealed a capture")
	ack := snapshotRegisteredCall(t, s, base, 30, "edit", snapshotEditArgs(path, "func Target()", "func TargetLater()"))
	require.False(t, ack.IsError, resultText(ack))
	require.Equal(t, true, extractTextResult(t, ack)["readback_exact"])
	args := snapshotSearchArgs()
	args["query"] = "TargetLater"
	result := snapshotRegisteredCall(t, s, old, 40, "search", args)
	require.True(t, result.IsError, "a context captured before the newer own ACK cannot be reused as a fresh request: %s", resultText(result))
	require.Contains(t, resultText(result), "superseded")
	require.NotContains(t, resultText(result), fmt.Sprintf(`"id":%q`, "main.go::TargetLater"))
	text := snapshotRegisteredCall(t, s, old, 41, "search", map[string]any{"operation": "text", "query": "TargetLater", "output": map[string]any{"format": "json", "max_bytes": 0}})
	require.True(t, text.IsError, "a symbol capture cannot exempt a later text scan: %s", resultText(text))
	require.Contains(t, resultText(text), "superseded")
}

func TestSymbolCaptureDoesNotExemptLiteralContentFallback(t *testing.T) {
	s, _, base, path, _ := snapshotFacadeFixture(t)
	ack := snapshotRegisteredCall(t, s, base, 12, "edit", snapshotEditArgs(path, "return 2", "return 2 /* SnapshotLiteralOnly */"))
	require.False(t, ack.IsError, resultText(ack))
	require.Equal(t, true, extractTextResult(t, ack)["readback_exact"])
	leaf, ok := s.facades.legacy("search_symbols")
	require.True(t, ok)
	type answer struct {
		ctx    context.Context
		result *mcplib.CallToolResult
		err    error
	}
	selected, answered := make(chan answer, 1), make(chan answer, 1)
	released := make(chan struct{})
	release := sync.OnceFunc(func() { close(released) })
	s.facades.capture(leaf.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		result, err := leaf.handler(ctx, req)
		selected <- answer{ctx, result, err}
		<-released
		return result, err
	})
	args := snapshotSearchArgs()
	args["query"] = "SnapshotLiteralOnly"
	var worker sync.WaitGroup
	worker.Add(1)
	t.Cleanup(func() { release(); worker.Wait() })
	go func() {
		defer worker.Done()
		result, err := externalVersionRegisteredCall(s, base, 20, "search", args)
		answered <- answer{result: result, err: err}
	}()
	var owned answer
	select {
	case owned = <-selected:
	case early := <-answered:
		t.Fatalf("registered literal fallback returned before leaf: result=%v error=%v", early.result, early.err)
	case <-time.After(3 * time.Second):
		t.Fatal("registered symbol miss did not reach its real literal fallback")
	}
	leafJSON, marshalErr := json.Marshal(owned.result)
	t.Logf("literal_leaf_json=%s marshal_error=%v leaf_error=%v", leafJSON, marshalErr, owned.err)
	require.NoError(t, marshalErr)
	require.NoError(t, owned.err)
	require.False(t, owned.result.IsError, resultText(owned.result))
	fields := extractTextResult(t, owned.result)
	if rows, ok := fields["results"].([]any); ok {
		for _, raw := range rows {
			row, ok := raw.(map[string]any)
			require.True(t, ok)
			require.NotEqual(t, "SnapshotLiteralOnly", row["name"], "decomposition may return other symbols, but the physical comment is never a symbol identity")
		}
	}
	content, ok := fields["content_matches"].(map[string]any)
	require.True(t, ok, "prove actual physical literal-content fallback, not a fabricated result")
	count, ok := content["count"].(float64)
	require.True(t, ok)
	require.Positive(t, count)
	require.NoError(t, validateRequestProjections(owned.ctx))
	peer := snapshotRegisteredCall(t, s, base, 30, "edit", snapshotEditArgs(path, "NeighborBefore", "Neighbor"))
	require.False(t, peer.IsError, resultText(peer))
	require.Equal(t, true, extractTextResult(t, peer)["readback_exact"])
	require.ErrorIs(t, validateRequestProjections(owned.ctx), projectionSuperseded)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(raw), "SnapshotLiteralOnly")
	release()
	worker.Wait()
	final := <-answered
	finalJSON, finalMarshalErr := json.Marshal(final.result)
	t.Logf("literal_final_json=%s marshal_error=%v protocol_error=%v physical_sha=%x", finalJSON, finalMarshalErr, final.err, sha256.Sum256(raw))
	require.NoError(t, finalMarshalErr)
	require.NoError(t, final.err)
	require.True(t, final.result.IsError, "a pending-symbol capture cannot certify later literal-byte work: %s", resultText(final.result))
	require.Contains(t, resultText(final.result), "superseded")
}

func TestDeepVerifyBodyReadKeepsStrictProjectionValidation(t *testing.T) {
	s, _, base, path, entry := snapshotFacadeFixture(t)
	selected, err := s.bindPendingSearch(withPendingSymbolCapture(base, "search_symbols"))
	require.NoError(t, err)
	node := entry.layer.NodeByID("main.go::Target")
	require.NotNil(t, node)
	body := extractBodyForVerify(selected, s, node)
	require.Contains(t, body, "func Target()", "exercise the existing real physical body helper without an LLM campaign")
	peer := snapshotRegisteredCall(t, s, base, 30, "edit", snapshotEditArgs(path, "NeighborBefore", "Neighbor"))
	require.False(t, peer.IsError, resultText(peer))
	require.Equal(t, true, extractTextResult(t, peer)["readback_exact"])
	require.ErrorIs(t, validateRequestProjections(selected), projectionSuperseded)
	err = validateSymbolResponseProjections(selected, "search_symbols")
	t.Logf("real_body=%q later_ack=%s final_validation=%v", body, resultText(peer), err)
	require.ErrorIs(t, err, projectionSuperseded, "physical deep-assist body work must revoke immutable symbol-only capture credit")
}
