package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/mcp/streamable"
	"github.com/zzet/gortex/internal/query"
)

// TestStreamableSessionReceivesServerPushes is the end-to-end trace for
// server-initiated notifications over Streamable HTTP: a session minted
// by POST initialize, with its GET stream open, must receive a push the
// MCP server sends to its clients. Before the fix HTTP sessions were
// never registered as mcp-go client sessions, nothing called
// Transport.Push, and the GET stream only ever carried keepalives.
func TestStreamableSessionReceivesServerPushes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "1")

	g := graph.New()
	srv := gortexmcp.NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
	dispatcher := newMCPDispatcher(srv, nil, zap.NewNop())
	mount := buildDaemonStreamableHandler(dispatcher, daemon.NewSessionRegistry(), nil, zap.NewNop(), nil)
	httpServer := httptest.NewServer(mount)
	t.Cleanup(httpServer.Close)
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	t.Cleanup(client.CloseIdleConnections)

	post := func(session, frame string) string {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, httpServer.URL+"/mcp", bytes.NewBufferString(frame))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if session != "" {
			req.Header.Set(streamable.HeaderSessionID, session)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 300 {
			t.Fatalf("POST %s: status %d: %s", frame, resp.StatusCode, body)
		}
		return resp.Header.Get(streamable.HeaderSessionID)
	}

	sid := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"push-test","version":"0"}}}`)
	if sid == "" {
		t.Fatal("initialize minted no session")
	}
	post(sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	getReq, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+"/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	getReq.Header.Set(streamable.HeaderSessionID, sid)
	getReq.Header.Set("Accept", "text/event-stream")
	stream, err := client.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Body.Close() })
	if stream.StatusCode != http.StatusOK {
		t.Fatalf("GET status %d", stream.StatusCode)
	}

	methods := make(chan string, 8)
	go func() {
		scanner := bufio.NewScanner(stream.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			var n struct {
				Method string `json:"method"`
			}
			if json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &n) == nil {
				methods <- n.Method
			}
		}
	}()

	// The GET handler attaches its stream asynchronously; resend until
	// one push lands rather than racing a single send.
	deadline := time.After(3 * time.Second)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		srv.MCPServer().SendNotificationToAllClients("notifications/tools/list_changed", nil)
		select {
		case method := <-methods:
			if method != "notifications/tools/list_changed" {
				t.Fatalf("pushed method = %q", method)
			}
			return
		case <-tick.C:
		case <-deadline:
			t.Fatal("no server push reached the session's GET stream")
		}
	}
}
