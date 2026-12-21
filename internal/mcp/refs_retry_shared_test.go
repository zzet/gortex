package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/lspuri"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/lsp"
)

// Exercise the real provider and output authority without an installed language
// server. The first hierarchy response models an indexing server's empty answer.
func newReferenceRetryStack(t *testing.T, first string, beforeIncoming func()) (*viewStack, *graph.Node, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	stack := newViewStack(t)
	source := "fn target() {}\nfn caller() { target(); }\n"
	path := filepath.Join(stack.repoRoot, "retry.rs")
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	// A Windows drive must be in the URI path, never its authority.
	uri := lspuri.PathToURI(path)
	if got := lspuri.URIToAbsPath(uri); got != path {
		t.Fatalf("fixture URI %q resolves to %q, want %q", uri, got, path)
	}
	target := viewRepoNode("repo/retry.rs::target", "target", graph.KindFunction, "repo/retry.rs", 1)
	caller := viewRepoNode("repo/retry.rs::caller", "caller", graph.KindFunction, "repo/retry.rs", 2)
	target.Language, caller.Language = "rust", "rust"
	stack.store.AddBatch([]*graph.Node{target, caller}, []*graph.Edge{{
		From: caller.ID, To: target.ID, Kind: graph.EdgeCalls,
		FilePath: caller.FilePath, Line: 2, Origin: graph.OriginASTResolved,
	}})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	calls, connections := &atomic.Int32{}, &atomic.Int32{}
	done := make(chan struct{})
	var active net.Conn
	accepted := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			close(accepted)
			return
		}
		active = conn
		connections.Add(1)
		close(accepted)
		defer conn.Close()
		reader := bufio.NewReader(conn)
		for {
			size := 0
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				if line == "\r\n" {
					break
				}
				if strings.HasPrefix(line, "Content-Length:") {
					size, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "Content-Length:")))
				}
			}
			body := make([]byte, size)
			if _, err := io.ReadFull(reader, body); err != nil {
				return
			}
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(body, &req) != nil {
				return
			}
			if len(req.ID) == 0 {
				continue
			}
			var result any
			var rpcError any
			switch req.Method {
			case "initialize":
				result = map[string]any{"capabilities": map[string]any{"callHierarchyProvider": true}}
			case "textDocument/prepareCallHierarchy":
				attempt := calls.Add(1)
				if first == "error" && attempt == 1 {
					rpcError = map[string]any{"code": -32603, "message": "workspace loading"}
				}
				if first != "zero" && (attempt > 1 || first == "positive" || first == "incoming-error") {
					result = []lsp.CallHierarchyItem{{Name: "target", Kind: 12, URI: uri, Range: lsp.Range{Start: lsp.Position{Line: 0}, End: lsp.Position{Line: 0, Character: 14}}, SelectionRange: lsp.Range{Start: lsp.Position{Line: 0, Character: 3}, End: lsp.Position{Line: 0, Character: 9}}}}
				} else {
					result = []any{}
				}
			case "callHierarchy/incomingCalls":
				if first == "incoming-error" && calls.Load() == 1 {
					rpcError = map[string]any{"code": -32603, "message": "workspace loading"}
				}
				if beforeIncoming != nil {
					beforeIncoming()
				}
				result = []lsp.CallHierarchyIncomingCall{{From: lsp.CallHierarchyItem{Name: "caller", Kind: 12, URI: uri, Range: lsp.Range{Start: lsp.Position{Line: 1}, End: lsp.Position{Line: 1, Character: 25}}, SelectionRange: lsp.Range{Start: lsp.Position{Line: 1, Character: 3}, End: lsp.Position{Line: 1, Character: 9}}}, FromRanges: []lsp.Range{{Start: lsp.Position{Line: 1, Character: 14}, End: lsp.Position{Line: 1, Character: 20}}}}}
			}
			reply := map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}
			if rpcError != nil {
				delete(reply, "result")
				reply["error"] = rpcError
			}
			response, _ := json.Marshal(reply)
			if _, err := fmt.Fprintf(conn, "Content-Length: %d\r\n\r\n%s", len(response), response); err != nil {
				return
			}
		}
	}()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	provider := lsp.NewProviderFromSpec(&lsp.ServerSpec{
		Name: "reference-fixture", Command: executable, Languages: []string{"rust"},
		Daemon: true, NoHeavyRequests: first == "optout",
		Connect: &lsp.ConnectSpec{Network: "tcp", Address: ln.Addr().String()},
	}, zap.NewNop())
	stack.srv.semanticMgr = semantic.NewManager(semantic.Config{}, zap.NewNop())
	stack.srv.semanticMgr.RegisterProvider(provider)
	t.Cleanup(func() {
		_ = provider.Close()
		_ = ln.Close()
		<-accepted
		if active != nil {
			_ = active.Close()
		}
		<-done
	})
	return stack, target, calls, connections
}
