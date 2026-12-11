package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// A caller read binds every pending file of the checkout. A peer can commit
// different bytes to an unrelated pending file after this read retained it
// and while the callee's own file is still being projected. Nothing has been
// served yet, so the whole read restarts once and answers from the peer's
// newer commit, labelled pending; it never returns the untyped refusal or the
// retained older layer. When the peer commits again during the second attempt,
// the spent allowance ends the read with the typed retriable refusal.
func TestRegisteredCallersRebindsPeerCommitDuringPendingBind(t *testing.T) {
	for _, surface := range []string{"raw", "facade"} {
		for _, peer := range []string{"once", "every_attempt"} {
			t.Run(surface+"/"+peer, func(t *testing.T) {
				selectedProjectionRegistry(t)
				s, store, path := canonicalPromotionReadFixture(t)
				before, err := os.ReadFile(path)
				require.NoError(t, err)
				before = append(before, []byte("\nfunc Caller() int { return Target() }\n")...)
				require.NoError(t, os.WriteFile(path, before, 0600))
				require.NoError(t, s.indexer.IndexFile(path))
				// Sorts before main.go, so the bind retains it first.
				peerPath := filepath.Join(filepath.Dir(path), "a_peer.go")
				require.NoError(t, os.WriteFile(peerPath, []byte("package probe\n\nfunc Peer() int { return 1 }\n"), 0600))
				require.NoError(t, s.indexer.IndexFile(peerPath))
				require.NotNil(t, store.GetNode("a_peer.go::Peer"))
				_, _, entry, _ := acknowledgedCanonicalFileOnFixture(t, s, path)
				commitPeer := func(body string) *projectionEntry {
					held, release, lockErr := acquireMutationPath(t.Context(), peerPath)
					require.NoError(t, lockErr)
					_, commitErr := s.commitFileMutation(held, "write_file", "", "", "a_peer.go", peerPath, []byte(body), 0600)
					release()
					require.NoError(t, commitErr)
					current := liveEntry(pendingFileProjections, peerPath)
					require.NotNil(t, current)
					require.Positive(t, current.commitSeq)
					return current
				}
				peerSelected := commitPeer("package probe\n\nfunc Peer() int { return 2 }\n")

				const session = "caller-bind-peer-commit"
				require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
				t.Cleanup(func() { s.DisconnectSession(session) })
				base := s.WithClientSession(WithSessionID(t.Context(), session), session)
				s.NoteSessionToolPolicy(session, "all", "defer")
				if surface == "facade" {
					s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
				}
				require.NotNil(t, s.MCPServer().HandleMessage(base, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"caller-bind-peer-commit","version":"1"}}}`)))
				captured, found := s.facades.legacy("get_callers")
				require.True(t, found)

				var onOwner func(func()) bool
				var peerCurrent *projectionEntry
				calls, observations := 0, 0
				observer := checkedProjectionReadObserver(func(_ context.Context, expected *projectionEntry) {
					if expected != entry {
						return
					}
					onOwner(func() {
						observations++
						if observations != 1 && peer == "once" {
							return
						}
						// The unrelated file is already retained by this attempt.
						retained := liveEntry(pendingFileProjections, peerPath)
						if observations == 1 {
							require.Same(t, peerSelected, retained)
						}
						peerCurrent = commitPeer(fmt.Sprintf("package probe\n\nfunc Peer() int { return %d }\n", 2+observations))
						require.NotSame(t, retained, peerCurrent)
						require.Greater(t, peerCurrent.sourceCommitSeq, retained.sourceCommitSeq)
						require.NotEqual(t, retained.rawHash, peerCurrent.rawHash)
					})
				})
				s.addTool(captured.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
					calls++
					return captured.handler(context.WithValue(ctx, checkedProjectionReadObserverKey{}, observer), req)
				})
				tool := "get_callers"
				args := map[string]any{"id": "main.go::Target", "format": "json", "max_bytes": 0}
				if surface == "facade" {
					tool = "relations"
					args = map[string]any{"operation": "callers", "target": map[string]any{"symbol": "main.go::Target"}, "output": map[string]any{"format": "json", "max_bytes": 0}}
				}
				// The peer's real commit runs inside this request, so the shared
				// allowance is widened as other lifecycle tests do.
				allowance := &projectedSourceAllowance{tool: "get_callers"}
				ctx := context.WithValue(base, projectedSourceDeadlineKey{}, time.Now().Add(canonicalLifecycleFixtureBudget))
				ctx = context.WithValue(ctx, projectedSourceAllowanceKey{}, allowance)
				result, err := canonicalReadWithOwner(t, func(dispatch func(func()) bool) (*mcplib.CallToolResult, error) {
					onOwner = dispatch
					return externalVersionRegisteredCall(s, ctx, 20, tool, args)
				})
				require.NoError(t, err)
				require.NotNil(t, result)
				t.Logf("surface=%s leaf_calls=%d attempts=%d result=%s", surface, calls, allowance.attempts.Load(), resultText(result))
				require.NotNil(t, peerCurrent, "the peer commit must land while the callee's file is projected")
				require.Equal(t, 2, calls, "one discarded attempt and one more")
				require.EqualValues(t, 2, allowance.attempts.Load())
				if peer == "every_attempt" {
					require.Equal(t, 2, observations)
					require.NotContains(t, resultText(result), "main.go::Caller", "refusal must not leak the refused edge")
					requireReadFreshnessContract(t, result, string(ErrCodeProjectionSuperseded))
					return
				}
				require.False(t, result.IsError, "a peer commit to an unrelated retained file must restart the read, not refuse it: %s", resultText(result))
				var body struct {
					Edges []struct {
						From string `json:"from"`
						To   string `json:"to"`
						Kind string `json:"kind"`
					} `json:"edges"`
					Freshness map[string]any `json:"freshness"`
				}
				require.NoError(t, json.Unmarshal([]byte(resultText(result)), &body))
				answered := false
				for _, edge := range body.Edges {
					if edge.From == "main.go::Caller" && edge.To == "main.go::Target" && edge.Kind == "calls" {
						answered = true
					}
				}
				require.True(t, answered, "the callee's caller edge must be answered: %s", resultText(result))
				require.Equal(t, "pending", body.Freshness["graph_freshness"], "pending files must never be labelled fresh")
				require.False(t, strings.Contains(resultText(result), "projection not published"), resultText(result))
				require.Same(t, peerCurrent, liveEntry(pendingFileProjections, peerPath), "the answer selected the peer's newer commit")
			})
		}
	}
}
