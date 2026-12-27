//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// find_usages binds every pending file of the checkout, so a new save of any
// of them can overtake its selection: while the files are being bound, or
// while the query runs. In both places nothing has been served, so an ordinary
// read starts once more from the original request and answers from the newer
// save, labelled pending. That holds too when the query outlasted the window
// for binding pending files, and when the graph took a file over instead. When
// the second attempt is overtaken too, the read ends with the typed retriable
// refusal and carries no usage.
func TestFindUsagesSelectsAgainWhenOvertaken(t *testing.T) {
	for _, place := range []string{"bind", "query"} {
		for _, surface := range []string{"raw", "facade"} {
			for _, saves := range []string{"once", "every_attempt"} {
				t.Run(place+"/"+surface+"/"+saves, func(t *testing.T) {
					f := newOvertakenUsagesFixture(t, surface)
					result := f.ask(t, place, saves == "every_attempt", nil)
					require.Equal(t, 2, f.calls, "one discarded attempt and one more: %s", resultText(result))
					if saves == "every_attempt" {
						require.NotContains(t, resultText(result), "main.go::Caller", "a refusal must not carry the refused usage")
						requireReadFreshnessContract(t, result, string(ErrCodeProjectionSuperseded))
						return
					}
					require.Equal(t, []string{"main.go::Caller"}, pendingUsageFroms(t, result))
					freshness, _ := extractTextResult(t, result)["freshness"].(map[string]any)
					require.Equal(t, "pending", freshness["graph_freshness"], "pending files must never be labelled fresh")
					require.Same(t, f.peerCurrent, liveEntry(pendingFileProjections, f.peerPath), "the answer was selected after the newer save")
				})
			}
		}
	}
	for _, event := range []string{"saved_again", "taken_over"} {
		t.Run("query/raw/window_spent/"+event, func(t *testing.T) {
			f := newOvertakenUsagesFixture(t, "raw")
			f.ctx = context.WithValue(f.ctx, projectedReadBudgetKey{}, 3*time.Second)
			f.outlastWindow, f.takeOver = true, event == "taken_over"
			result := f.ask(t, "query", false, nil)
			require.Equal(t, 2, f.calls, "one discarded attempt and one more: %s", resultText(result))
			require.Equal(t, []string{"main.go::Caller"}, pendingUsageFroms(t, result))
			// Only the pending content of the peer calls the target.
			require.EqualValues(t, 1, extractTextResult(t, result)["name_only_candidates"], "the second attempt must bind the pending peer")
		})
	}
	// A read with its own deadline keeps its single selection, and its refusal
	// stays typed in both places.
	for _, place := range []string{"bind", "query"} {
		t.Run(place+"/raw/wait_deadline", func(t *testing.T) {
			f := newOvertakenUsagesFixture(t, "raw")
			result := f.ask(t, place, false, map[string]any{waitDeadlineArgName: time.Now().Add(time.Minute).Format(time.RFC3339Nano)})
			require.Equal(t, 1, f.calls)
			requireReadFreshnessContract(t, result, string(ErrCodeProjectionSuperseded))
		})
	}
}

type overtakenUsagesFixture struct {
	s           *Server
	ctx         context.Context
	surface     string
	entry       *projectionEntry // main.go, which declares the target and its caller
	peerPath    string           // an unrelated file, bound before main.go
	peerCurrent *projectionEntry
	saved       int
	calls       int

	outlastWindow bool // the query ends after the window of its attempt
	takeOver      bool // the graph takes over main.go; the peer is not saved again
}

func newOvertakenUsagesFixture(t *testing.T, surface string) *overtakenUsagesFixture {
	t.Helper()
	selectedProjectionRegistry(t)
	s, store, path := canonicalPromotionReadFixture(t)
	source, err := os.ReadFile(path)
	require.NoError(t, err)
	source = append(source, []byte("\nfunc Caller() int { return Target() }\n")...)
	require.NoError(t, os.WriteFile(path, source, 0o600))
	require.NoError(t, s.indexer.IndexFile(path))
	peerPath := filepath.Join(filepath.Dir(path), "a_peer.go")
	require.NoError(t, os.WriteFile(peerPath, []byte("package probe\n\nfunc Peer() int { return 1 }\n"), 0o600))
	require.NoError(t, s.indexer.IndexFile(peerPath))
	require.NotNil(t, store.GetNode("a_peer.go::Peer"))
	_, _, entry, _ := acknowledgedCanonicalFileOnFixture(t, s, path)
	f := &overtakenUsagesFixture{s: s, surface: surface, entry: entry, peerPath: peerPath, saved: 1}
	f.savePeer(t)
	f.ctx = relationBarrierRegisteredSession(t, s, surface)
	// The saves run inside the read. Its window must outlast them on a slow
	// machine; the production window is not under test here.
	f.ctx = context.WithValue(f.ctx, projectedReadBudgetKey{}, 10*time.Second)
	return f
}

// savePeer commits different bytes to the peer file, as another agent's edit
// does. They call the target, which the indexed peer does not. The reindex
// stays held, so the file is pending again.
func (f *overtakenUsagesFixture) savePeer(t *testing.T) {
	t.Helper()
	f.saved++
	before := liveEntry(pendingFileProjections, f.peerPath)
	held, release, err := acquireMutationPath(t.Context(), f.peerPath)
	require.NoError(t, err)
	_, err = f.s.commitFileMutation(held, "write_file", "", "", "a_peer.go", f.peerPath, fmt.Appendf(nil, "package probe\n\nfunc Peer() int { return %d + Target() }\n", f.saved), 0o600)
	release()
	require.NoError(t, err)
	f.peerCurrent = liveEntry(pendingFileProjections, f.peerPath)
	require.NotNil(t, f.peerCurrent)
	require.NotSame(t, before, f.peerCurrent)
}

// takeMainOver publishes main.go to the graph, which then holds its pending
// bytes and drops the projection.
func (f *overtakenUsagesFixture) takeMainOver(t *testing.T) {
	t.Helper()
	require.NoError(t, f.s.indexer.IndexFile(f.entry.absPath))
	retirement := f.s.canonicalProjectionRetirement(f.entry.absPath)
	require.NotNil(t, retirement)
	retirement.run()
	require.Nil(t, liveEntry(pendingFileProjections, f.entry.absPath))
}

// ask sends one find_usages request. The peer is saved again at the named
// place: once main.go is being bound, after the peer was, or after the handler
// has assembled its answer.
func (f *overtakenUsagesFixture) ask(t *testing.T, place string, everyAttempt bool, extra map[string]any) *mcplib.CallToolResult {
	t.Helper()
	captured, found := f.s.facades.legacy("find_usages")
	require.True(t, found)
	var onOwner func(func()) bool
	overtakes := 0
	overtake := func() {
		onOwner(func() {
			if overtakes++; overtakes > 1 && !everyAttempt {
				return
			}
			if f.takeOver {
				f.takeMainOver(t)
			} else {
				f.savePeer(t)
			}
		})
	}
	observer := checkedProjectionReadObserver(func(_ context.Context, expected *projectionEntry) {
		if place == "bind" && expected == f.entry {
			overtake()
		}
	})
	f.s.addTool(captured.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		f.calls++
		result, err := captured.handler(context.WithValue(ctx, checkedProjectionReadObserverKey{}, observer), req)
		if place == "query" {
			overtake()
		}
		if deadline, ok := ctx.Value(projectedSourceDeadlineKey{}).(time.Time); f.outlastWindow && f.calls == 1 && ok {
			time.Sleep(time.Until(deadline) + time.Millisecond)
		}
		return result, err
	})
	tool, args := "find_usages", map[string]any{"id": "main.go::Target", "format": "json", "max_bytes": 0}
	if f.surface == "facade" {
		tool, args = "relations", map[string]any{
			"operation": "usages",
			"target":    map[string]any{"symbol": "main.go::Target"},
			"output":    map[string]any{"format": "json", "max_bytes": 0},
		}
	}
	for name, value := range extra {
		args[name] = value
	}
	result, err := canonicalReadWithOwner(t, func(dispatch func(func()) bool) (*mcplib.CallToolResult, error) {
		onOwner = dispatch
		return externalVersionRegisteredCall(f.s, f.ctx, 20, tool, args)
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Positive(t, overtakes, "the save must land inside the read")
	t.Logf("place=%s surface=%s calls=%d overtakes=%d result=%s", place, f.surface, f.calls, overtakes, resultText(result))
	return result
}
