package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
)

// A real point publication is parked in extraction so the repository lane is
// held while two registered edit_file calls enqueue. Their own timers see the
// parked publication and coalesce; this fixture never substitutes a synthetic
// queue or a fabricated watcher result for that admission.
type cohortParityGateExtractor struct {
	parser.Extractor
	gate      string
	active    atomic.Bool
	entered   chan struct{}
	enteredOK sync.Once
	release   chan struct{}
}

func (g *cohortParityGateExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	if g.active.Load() && filepath.Base(path) == filepath.Base(g.gate) {
		g.enteredOK.Do(func() { close(g.entered) })
		<-g.release
	}
	return g.Extractor.Extract(path, src)
}

type cohortParityEdit struct {
	file, before, after string
	oldName, newName    string
}

func cohortParityEdits() []cohortParityEdit {
	return []cohortParityEdit{
		{
			file:    "alpha.go",
			before:  "package parity\n\nfunc alphaBefore() int { return 1 }\n",
			after:   "package parity\n\nfunc alphaAfter() int { return 11 }\n",
			oldName: "alphaBefore",
			newName: "alphaAfter",
		},
		{
			file:    "beta.go",
			before:  "package parity\n\nfunc betaBefore() int { return 2 }\n",
			after:   "package parity\n\nfunc betaAfter() int { return 12 }\n",
			oldName: "betaBefore",
			newName: "betaAfter",
		},
	}
}

const cohortParityGateBefore = "package parity\n\nfunc gateBefore() int { return 3 }\n"
const cohortParityGateAfter = "package parity\n\nfunc gateAfter() int { return 13 }\n"

type cohortParityFixture struct {
	server        *Server
	indexer       *indexer.Indexer
	watcher       *indexer.Watcher
	gate          *cohortParityGateExtractor
	root          string
	ctx           context.Context
	sessionPrefix string
	requestID     atomic.Int64
	release       sync.Once
}

func newCohortParityFixture(t *testing.T, label string) *cohortParityFixture {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(root, 0o755))
	oldTime := time.Now().Add(-time.Hour).Truncate(time.Second)
	writeFixture := func(name, body string) {
		path := filepath.Join(root, name)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		require.NoError(t, os.Chtimes(path, oldTime, oldTime))
	}
	for _, edit := range cohortParityEdits() {
		writeFixture(edit.file, edit.before)
	}
	writeFixture("gate.go", cohortParityGateBefore)

	store, err := store_sqlite.Open(filepath.Join(base, "graph.sqlite"))
	require.NoError(t, err)
	gate := &cohortParityGateExtractor{
		Extractor: languages.NewGoExtractor(),
		gate:      filepath.Join(root, "gate.go"),
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
	}
	registry := parser.NewRegistry()
	registry.Register(gate)
	idx := indexer.New(store, registry, config.Default().Index, zap.NewNop())
	_, err = idx.Index(root)
	require.NoError(t, err)

	srv := NewServer(query.NewEngine(store), store, idx, nil, zap.NewNop(), nil)
	srv.editAckMode = config.EditAckFull
	srv.ToolCallTimeout = 2 * time.Minute
	srv.mutationReindexWait = 15 * time.Second
	watcher, err := indexer.NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 5}, zap.NewNop())
	require.NoError(t, err)
	// The native frontend watches an idle owned directory. The explicit tool
	// admissions below own the edited paths, so no filesystem echo can race
	// the cohort this test observes.
	require.NoError(t, watcher.Start([]string{t.TempDir()}))
	srv.SetWatcher(watcher)

	sessionPrefix := fmt.Sprintf("cohort-parity-%s-%d", label, time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	fixture := &cohortParityFixture{server: srv, indexer: idx, watcher: watcher, gate: gate, root: root, ctx: ctx, sessionPrefix: sessionPrefix}
	fixture.requestID.Store(100)
	t.Cleanup(func() {
		fixture.release.Do(func() { close(gate.release) })
		cancel()
		require.NoError(t, watcher.Stop())
		srv.DrainBackground()
		idx.Close()
		require.NoError(t, store.Close())
	})
	return fixture
}

// newEditorSession gives each concurrent editor its own connected, initialized
// MCP session. Sharing one request context would make two in-flight edits
// indistinguishable to the transport and the server's session bookkeeping.
func (f *cohortParityFixture) newEditorSession(t *testing.T, label string) context.Context {
	t.Helper()
	sessionID := f.sessionPrefix + "-" + label
	require.NoError(t, f.server.ConnectSession(sessionID, func([]byte) error { return nil }))
	t.Cleanup(func() { f.server.DisconnectSession(sessionID) })
	f.server.NoteSessionToolPolicy(sessionID, "full", "hide")
	ctx := f.server.WithClientSession(WithSessionID(f.ctx, sessionID), sessionID)
	initialize := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"` + sessionID + `","version":"1"}}}`)
	require.NotNil(t, f.server.MCPServer().HandleMessage(ctx, initialize), "initialize %s", sessionID)
	f.server.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	return ctx
}

func (f *cohortParityFixture) nextRequestID() int64 { return f.requestID.Add(1) }

func (f *cohortParityFixture) editArgs(edit cohortParityEdit) map[string]any {
	return map[string]any{
		"path":        filepath.Join(f.root, edit.file),
		"old_string":  edit.before,
		"new_string":  edit.after,
		"mutation_id": "parity-" + strings.TrimSuffix(edit.file, ".go"),
		"format":      "json",
		"max_bytes":   0,
	}
}

// registeredCall drives the same registered MCP dispatch frame a daemon client
// uses; it does not call the tool handler directly.
func cohortParityRegisteredCall(s *Server, ctx context.Context, id int64, tool string, args map[string]any) (*mcplib.CallToolResult, error) {
	s.EnsureToolPromotedForSession(ctx, tool)
	ctx = WithAuthorizedToolCall(ctx, tool)
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params":  map[string]any{"name": tool, "arguments": args},
	})
	if err != nil {
		return nil, err
	}
	reply := s.MCPServer().HandleMessage(ctx, json.RawMessage(frame))
	if reply == nil {
		return nil, fmt.Errorf("%s returned no JSON-RPC reply", tool)
	}
	encoded, err := json.Marshal(reply)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Error  any                    `json:"error"`
		Result *mcplib.CallToolResult `json:"result"`
	}
	if err := json.Unmarshal(encoded, &envelope); err != nil {
		return nil, err
	}
	if envelope.Error != nil {
		return nil, fmt.Errorf("%s JSON-RPC error: %v", tool, envelope.Error)
	}
	if envelope.Result == nil {
		return nil, fmt.Errorf("%s returned no result", tool)
	}
	return envelope.Result, nil
}

func cohortParityTyped[T any](t *testing.T, payload map[string]any, key string) T {
	t.Helper()
	raw, err := json.Marshal(payload[key])
	require.NoError(t, err)
	var out T
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func cohortParityPayload(t *testing.T, result *mcplib.CallToolResult) map[string]any {
	t.Helper()
	require.NotNil(t, result)
	require.False(t, result.IsError, "%v", result.Content)
	require.NotEmpty(t, result.Content)
	text, ok := result.Content[0].(mcplib.TextContent)
	require.True(t, ok, "primary content is %T", result.Content[0])
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(text.Text), &payload))
	return payload
}

// waitQueued is the cohort admission witness itself: the member's own retained
// publication must report the exact "coalesced_tool_publication" refusal, which
// the watcher stamps only on the queued branch of admitToolPublication.
func (f *cohortParityFixture) waitQueued(t *testing.T, path string) *mutationReceipt {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var found *mutationReceipt
		f.server.mutationReceipts.Range(func(_, value any) bool {
			receipt, ok := value.(*mutationReceipt)
			if !ok || receipt.ticket == nil || receipt.ticket.PublicationRecord == nil {
				return true
			}
			if filepath.Clean(receipt.path) != filepath.Clean(path) {
				return true
			}
			_, unavailable := receipt.ticket.PublicationRecord.CoalescedPublicationEvidence()
			if unavailable == nil || unavailable.Reason != "coalesced_tool_publication" {
				return true
			}
			found = receipt
			return false
		})
		if found != nil {
			return found
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("edit %q never entered the accepted tool-publication cohort", filepath.Base(path))
	return nil
}

func (f *cohortParityFixture) statusFor(t *testing.T, ctx context.Context, ack map[string]any) map[string]any {
	t.Helper()
	receipt, ok := ack["mutation_receipt"].(string)
	require.True(t, ok, "edit ACK must carry a mutation receipt: %v", ack)
	result, err := cohortParityRegisteredCall(f.server, ctx, f.nextRequestID(), "mutation_status", map[string]any{
		"receipt": receipt, "format": "json", "max_bytes": 0,
	})
	require.NoError(t, err)
	status := cohortParityPayload(t, result)
	require.Equal(t, receipt, status["receipt"])

	mutationID, ok := ack["mutation_id"].(string)
	require.True(t, ok, "edit ACK must echo the caller mutation id: %v", ack)
	byID, err := cohortParityRegisteredCall(f.server, ctx, f.nextRequestID(), "mutation_status", map[string]any{
		"mutation_id": mutationID, "format": "json", "max_bytes": 0,
	})
	require.NoError(t, err)
	byIDStatus := cohortParityPayload(t, byID)
	require.Equal(t, receipt, byIDStatus["receipt"], "mutation_id must resolve to the same physical receipt")
	require.Equal(t, status["graph_status"], byIDStatus["graph_status"])
	require.Equal(t, status["graph_status_terminal"], byIDStatus["graph_status_terminal"])
	return status
}

type cohortParityReply struct {
	result *mcplib.CallToolResult
	err    error
}

func (f *cohortParityFixture) startEdit(ctx context.Context, edit cohortParityEdit) <-chan cohortParityReply {
	replies := make(chan cohortParityReply, 1)
	requestID := f.nextRequestID()
	go func() {
		result, err := cohortParityRegisteredCall(f.server, ctx, requestID, "edit_file", f.editArgs(edit))
		replies <- cohortParityReply{result: result, err: err}
	}()
	return replies
}

func awaitCohortParityReply(t *testing.T, replies <-chan cohortParityReply, what string) *mcplib.CallToolResult {
	t.Helper()
	select {
	case reply := <-replies:
		require.NoError(t, reply.err, "%s", what)
		require.NotNil(t, reply.result, "%s", what)
		return reply.result
	case <-time.After(20 * time.Second):
		t.Fatalf("%s did not complete", what)
		return nil
	}
}

func awaitCohortParityTicket(t *testing.T, ticket *indexer.MutationTicket, what string) indexer.MutationResult {
	t.Helper()
	select {
	case result, ok := <-ticket.Done:
		require.True(t, ok, "%s ticket closed without a result", what)
		require.NoError(t, result.Err, "%s", what)
		require.True(t, result.Reindexed, "%s", what)
		require.Equal(t, ticket.Generation, result.RequestedGeneration, "%s", what)
		return result
	case <-time.After(20 * time.Second):
		t.Fatalf("%s ticket did not complete", what)
		return indexer.MutationResult{}
	}
}

func TestEditFileFullACKCohortReceiptParity(t *testing.T) {
	selectedProjectionRegistry(t)
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "1")
	cohort := newCohortParityFixture(t, "cohort")
	point := newCohortParityFixture(t, "point")
	edits := cohortParityEdits()

	// Park a real point publication in extraction. The lane is then held
	// across both registered edits' admissions, so each one is forced through
	// the queueing branch rather than merely racing for execution.
	gatePath := filepath.Join(cohort.root, "gate.go")
	require.NoError(t, os.WriteFile(gatePath, []byte(cohortParityGateAfter), 0o600))
	cohort.gate.active.Store(true)
	gateTicket, err := cohort.watcher.EnqueueToolMutation(cohort.ctx, gatePath)
	require.NoError(t, err)
	require.NotNil(t, gateTicket)
	select {
	case <-cohort.gate.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("gate point publication did not enter extraction")
	}

	replies := make(map[string]<-chan cohortParityReply, len(edits))
	queued := make(map[string]*mutationReceipt, len(edits))
	editorCtx := make(map[string]context.Context, len(edits))
	for _, edit := range edits {
		editorCtx[edit.file] = cohort.newEditorSession(t, strings.TrimSuffix(edit.file, ".go"))
		replies[edit.file] = cohort.startEdit(editorCtx[edit.file], edit)
		queued[edit.file] = cohort.waitQueued(t, filepath.Join(cohort.root, edit.file))
	}
	require.NotEqual(t, queued[edits[0].file].generation, queued[edits[1].file].generation,
		"each queued edit retains its own accepted generation")

	cohort.release.Do(func() { close(cohort.gate.release) })
	awaitCohortParityTicket(t, gateTicket, "gate")
	cohortAcks := make(map[string]map[string]any, len(edits))
	cohortStatuses := make(map[string]map[string]any, len(edits))
	for _, edit := range edits {
		result := awaitCohortParityReply(t, replies[edit.file], edit.file)
		ack := cohortParityPayload(t, result)
		require.Equal(t, "applied", ack["status"])
		require.Equal(t, "full", ack["ack_mode"])
		require.Equal(t, "fresh", ack["graph_status"])
		require.Equal(t, true, ack["reindexed"])
		cohortAcks[edit.file] = ack
		cohortStatuses[edit.file] = cohort.statusFor(t, editorCtx[edit.file], ack)
	}

	// Sequential point controls on an identical fresh graph: each edit owns
	// its own point publication, so its timing window must be per-point.
	pointAcks := make(map[string]map[string]any, len(edits))
	pointStatuses := make(map[string]map[string]any, len(edits))
	for _, edit := range edits {
		ctx := point.newEditorSession(t, strings.TrimSuffix(edit.file, ".go"))
		result := awaitCohortParityReply(t, point.startEdit(ctx, edit), "point "+edit.file)
		ack := cohortParityPayload(t, result)
		require.Equal(t, "applied", ack["status"])
		require.Equal(t, "full", ack["ack_mode"])
		require.Equal(t, "fresh", ack["graph_status"])
		require.Equal(t, true, ack["reindexed"])
		pointAcks[edit.file] = ack
		pointStatuses[edit.file] = point.statusFor(t, ctx, ack)
	}

	var memberGenerations []uint64
	for _, edit := range edits {
		cohortAck, pointAck := cohortAcks[edit.file], pointAcks[edit.file]
		cohortStatus, pointStatus := cohortStatuses[edit.file], pointStatuses[edit.file]

		// Caller-visible ACK outcome is identical. Receipts, generations and
		// timestamps cannot numerically agree across separate admitted edits,
		// so they are deliberately not in this assertion.
		for _, key := range []string{"status", "path", "replacements", "bytes_written", "new_sha", "graph_status", "ack_mode", "reindexed", "syntax_health", "derived_fanout"} {
			require.Equal(t, pointAck[key], cohortAck[key], "cohort %s ACK %s", edit.file, key)
		}
		for _, key := range []string{"found", "tool", "path", "disk_status", "graph_status", "graph_status_terminal", "ack_mode", "content_sha256", "new_sha", "bytes_written", "retry_safe", "guidance"} {
			require.Equal(t, pointStatus[key], cohortStatus[key], "cohort %s status %s", edit.file, key)
		}

		// Exactness: both forms report the bytes that actually reached disk.
		disk, readErr := os.ReadFile(filepath.Join(cohort.root, edit.file))
		require.NoError(t, readErr)
		require.Equal(t, edit.after, string(disk))
		sum := sha256.Sum256(disk)
		require.Equal(t, hex.EncodeToString(sum[:]), cohortStatus["content_sha256"], edit.file)
		require.Equal(t, gitBlobSHA(disk), cohortAck["new_sha"], edit.file)
		require.Equal(t, gitBlobSHA(disk), cohortStatus["new_sha"], edit.file)
		require.Equal(t, float64(len(disk)), cohortAck["bytes_written"], edit.file)
		require.Equal(t, float64(len(disk)), cohortStatus["bytes_written"], edit.file)
		pointDisk, readErr := os.ReadFile(filepath.Join(point.root, edit.file))
		require.NoError(t, readErr)
		require.Equal(t, disk, pointDisk, edit.file)

		// Caller-visible graph state is the same post-image.
		for _, fixture := range []*cohortParityFixture{cohort, point} {
			nodes := fixture.indexer.Graph().FindNodesByName(edit.newName)
			require.NotEmpty(t, nodes, "%s: %s", fixture.sessionPrefix, edit.newName)
			require.Equal(t, edit.file, filepath.Base(nodes[0].FilePath))
			require.Empty(t, fixture.indexer.Graph().FindNodesByName(edit.oldName), "%s: %s", fixture.sessionPrefix, edit.oldName)
		}

		// The shared executor is real: both members name the same executor
		// size, their distinct generations, and no per-point patch window.
		window := cohortParityTyped[indexer.EditTimingWindow](t, cohortStatus, "phase_timing")
		require.NotNil(t, window.SharedSetExecution, "cohort %s must publish the shared executor", edit.file)
		require.True(t, window.SharedSetExecution.NonadditiveAcrossMembers)
		require.Equal(t, 2, window.SharedSetExecution.ExecutorFiles)
		require.Equal(t, 2, window.SharedSetExecution.ObservedMembers)
		require.Nil(t, window.PatchWallMS, "shared work is not a point P window")
		require.Nil(t, window.PatchAccounting, "shared work is not a point accounting partition")
		require.NotNil(t, window.SharedSetExecution.Accounting)
		require.Equal(t, "shared_mutation_set_executor", window.SharedSetExecution.Accounting.Scope)
		require.Zero(t, window.SharedSetExecution.Accounting.AttemptTicket)
		phases := cohortParityTyped[indexer.PublicationPhaseSnapshot](t, cohortStatus, "publication_phases")
		require.Equal(t, phases.Ticket, window.SharedSetExecution.MemberGeneration)
		memberGenerations = append(memberGenerations, window.SharedSetExecution.MemberGeneration)
		unavailable := cohortParityTyped[indexer.RequestedBackgroundUnavailable](t, cohortStatus, "requested_background_unavailable")
		require.Equal(t, "coalesced_tool_publication", unavailable.Reason, "cohort %s must retain the queue refusal", edit.file)

		// The same caller-visible status in the point control is a real
		// per-point observation, not a copied shared span.
		pointWindow := cohortParityTyped[indexer.EditTimingWindow](t, pointStatus, "phase_timing")
		require.Nil(t, pointWindow.SharedSetExecution, "a sequential point edit is not a cohort member")
		require.NotNil(t, pointWindow.PatchWallMS, "point edit must publish its own patch wall")
		require.NotNil(t, pointWindow.PatchAccounting, "point edit must publish its own patch accounting")
	}
	require.NotEqual(t, memberGenerations[0], memberGenerations[1], "both members must be distinct executor rows")
}
