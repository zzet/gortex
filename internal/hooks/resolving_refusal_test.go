package hooks

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// toolErrorFrame is a daemon tools/call response whose result is a structured
// tool error with code.
func toolErrorFrame(t *testing.T, tool, code string) []byte {
	t.Helper()
	refusal, err := json.Marshal(map[string]any{
		"error_code": code,
		"message":    tool + " follows calls or references, which the daemon is still resolving after a restart",
		"retriable":  true,
		"data":       map[string]any{"phase": "parallel_parse_done", "percent": 55, "readiness": "searchable", "tool": tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1,
		"result": map[string]any{
			"isError": true,
			"content": []any{map[string]any{"type": "text", "text": string(refusal)}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

// stubHookDaemon routes callServerTool's socket path through fn and restores
// the seam and the hook CWD afterwards.
func stubHookDaemon(t *testing.T, fn func(name string) string) {
	t.Helper()
	old := callServerToolDaemonFn
	callServerToolDaemonFn = func(_, name string, _ map[string]any) string { return fn(name) }
	setHookCWD("/repo")
	t.Cleanup(func() {
		callServerToolDaemonFn = old
		setHookCWD("")
	})
}

// A resolving refusal is the daemon answering, not a dead bridge: the hook gets
// "" (so nothing is rendered), records it, and does not retry over HTTP. Any
// other tool error keeps today's fallback.
func TestResolvingRefusalIsQuietAndNotRetriedOverHTTP(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	_, portText, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}

	code := toolErrorResolving
	stubHookDaemon(t, func(name string) string { return daemonToolCallText(name, toolErrorFrame(t, name, code)) })

	if got := callServerTool(port, "smart_context", nil); got != "" {
		t.Fatalf("a resolving refusal must render nothing, got %q", got)
	}
	if !toolRefusedResolving("smart_context") {
		t.Fatal("the refusal must be recorded as resolving")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("a resolving refusal must not be retried over HTTP, got %d requests", n)
	}

	code = "symbol_not_found"
	if got := callServerTool(port, "smart_context", nil); got != "" {
		t.Fatalf("a tool error renders nothing, got %q", got)
	}
	if toolRefusedResolving("smart_context") {
		t.Fatal("a later non-resolving answer clears the record")
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("other tool errors keep the HTTP fallback, got %d requests", n)
	}
}

// After an edit in the searchable window, detect_changes answers resolving. The
// mutation and Stop briefings stay quiet instead of claiming the daemon "did
// not answer", even when the refusal arrives after the wait deadline.
func TestDetectChangesResolvingIsQuiet(t *testing.T) {
	stubHookDaemon(t, func(name string) string {
		if name != "detect_changes" {
			return ""
		}
		time.Sleep(detectChangesWait + 20*time.Millisecond)
		return daemonToolCallText(name, toolErrorFrame(t, name, toolErrorResolving))
	})
	changes, answered := detectChangeSet(0)
	if changes != nil || !answered {
		t.Fatalf("detectChangeSet = (%v, %v), want (nil, true) for a resolving refusal", changes, answered)
	}
	if got := buildMutationBriefing(0, sessionScope{}); got != "" {
		t.Fatalf("the mutation briefing must stay quiet while references resolve, got:\n%s", got)
	}
	if got := buildPostTaskReport(0, sessionScope{}); got.Body != "" {
		t.Fatalf("the Stop report must stay quiet while references resolve, got:\n%s", got.Body)
	}
}

// A subagent briefing whose task context is refused as resolving says the
// graph is still resolving, which tools answer now, and shows no error text.
func TestSubagentBriefingSaysStillResolving(t *testing.T) {
	stubHookDaemon(t, func(name string) string {
		switch name {
		case "graph_stats":
			return `{"total_nodes":3,"total_edges":1,"by_language":{"go":3}}`
		case "smart_context":
			return daemonToolCallText(name, toolErrorFrame(t, name, toolErrorResolving))
		}
		return ""
	})
	got := enrichTask(map[string]any{"description": "fix the parser", "prompt": "the tokenizer drops tabs"}, 0).context
	if !strings.Contains(got, "Subagent briefing") {
		t.Fatalf("the briefing must still be produced, got:\n%s", got)
	}
	if !strings.Contains(got, "still resolving references") {
		t.Fatalf("the briefing must say the graph is still resolving, got:\n%s", got)
	}
	for _, leaked := range []string{"error_code", "retriable", "follows calls or references"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("the refusal must not reach the agent as an error (%q), got:\n%s", leaked, got)
		}
	}
}
