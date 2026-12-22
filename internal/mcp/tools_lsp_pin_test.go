//go:build !gortex_mcp_sharded || gortex_mcp_shard2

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
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/lsp"
)

// routerLSPPeer is a router-held language server for the LSP tools: a framed
// TCP peer that answers every request with an empty result. When hold names a
// method, the first request for it parks until resume, so a test can run an
// eviction while a tool is mid-request.
type routerLSPPeer struct {
	stack   *viewStack
	router  *lsp.Router
	node    *graph.Node
	path    string
	entered chan struct{}
	resume  func()
}

func newRouterLSPPeer(t *testing.T, hold string) *routerLSPPeer {
	t.Helper()
	stack := newViewStack(t)
	path := filepath.Join(stack.repoRoot, "pin.rs")
	if err := os.WriteFile(path, []byte("fn target() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	node := viewRepoNode("repo/pin.rs::target", "target", graph.KindFunction, "repo/pin.rs", 1)
	node.Language = "rust"
	stack.store.AddBatch([]*graph.Node{node}, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	resume := make(chan struct{})
	f := &routerLSPPeer{
		stack: stack, node: node, path: path,
		entered: make(chan struct{}), resume: sync.OnceFunc(func() { close(resume) }),
	}
	var conn net.Conn
	accepted, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		c, err := ln.Accept()
		conn = c
		close(accepted)
		if err != nil {
			return
		}
		defer c.Close()
		reader := bufio.NewReader(c)
		held := false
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
				if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
					size, _ = strconv.Atoi(strings.TrimSpace(v))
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
			if req.Method == hold && !held {
				held = true
				close(f.entered)
				<-resume
			}
			if len(req.ID) == 0 {
				continue
			}
			var result any
			if req.Method == "initialize" {
				result = map[string]any{"capabilities": map[string]any{
					"hoverProvider": true, "callHierarchyProvider": true, "codeActionProvider": true,
				}}
			}
			reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			if _, err := fmt.Fprintf(c, "Content-Length: %d\r\n\r\n%s", len(reply), reply); err != nil {
				return
			}
		}
	}()
	// The tools select the registry's spec for .rs files. A router entry of
	// the same name that dials the peer, started once here, is the provider
	// every later lookup for this workspace reuses.
	canonical := lsp.SpecForPath(path)
	if canonical == nil {
		t.Fatal("no registry spec for .rs")
	}
	spec := &lsp.ServerSpec{
		Name: canonical.Name, Languages: []string{"rust"}, Extensions: []string{".rs"},
		Connect: &lsp.ConnectSpec{Network: "tcp", Address: ln.Addr().String()},
	}
	f.router = lsp.NewRouter(stack.repoRoot, zap.NewNop())
	f.router.RegisterSpec(spec)
	stack.srv.semanticMgr = semantic.NewManager(semantic.Config{}, zap.NewNop())
	stack.srv.semanticMgr.SetLSPRouter(f.router)
	t.Cleanup(func() {
		f.resume()
		_ = f.router.Close()
		_ = ln.Close()
		<-accepted
		if conn != nil {
			_ = conn.Close()
		}
		<-done
	})
	if _, err := f.router.ForSpecWorkspace(spec, stack.repoRoot); err != nil {
		t.Fatalf("start peer provider: %v", err)
	}
	return f
}

// inUse reports the router's pin count for the peer's single provider.
func (f *routerLSPPeer) inUse(t *testing.T) int {
	t.Helper()
	stats := f.router.Stats()
	if len(stats) != 1 {
		t.Fatalf("router holds %d providers, want 1", len(stats))
	}
	return stats[0].InUse
}

// An LSP tool must hold its language server for the whole request: a
// checkout eviction that lands mid-request used to close the server under the
// tool, failing the request with a dead connection.
func TestLSPToolKeepsItsServerAcrossAnEviction(t *testing.T) {
	f := newRouterLSPPeer(t, "textDocument/codeAction")
	req := mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{"path": f.path}}}
	type answer struct {
		res *mcp.CallToolResult
		err error
	}
	answered := make(chan answer, 1)
	go func() {
		res, err := f.stack.srv.handleGetCodeActions(t.Context(), req)
		answered <- answer{res, err}
	}()
	select {
	case <-f.entered:
	case <-t.Context().Done():
		t.Fatal("get_code_actions never reached the language server")
	}
	if got := f.inUse(t); got != 1 {
		t.Errorf("in-flight request pins %d, want 1", got)
	}
	if n := f.router.CloseCheckoutWorkspace("rust", f.stack.repoRoot); n != 0 {
		t.Errorf("eviction closed %d in-use servers, want 0", n)
	}
	f.resume()
	got := <-answered
	if got.err != nil || got.res == nil || got.res.IsError {
		t.Fatalf("get_code_actions failed after the eviction: %v %+v", got.err, got.res)
	}
	if n := f.inUse(t); n != 0 {
		t.Fatalf("finished request left %d pins", n)
	}
}

// Every LSP-backed holder releases its pin on return, success or failure, so
// a finished request never keeps its server from being evicted.
func TestLSPToolsReleaseTheirServer(t *testing.T) {
	req := func(path string) mcp.CallToolRequest {
		return mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{
			"path": path, "index": 0, "max_iterations": 1, "diagnostic_timeout_ms": 1,
		}}}
	}
	holders := map[string]func(f *routerLSPPeer){
		"get_diagnostics": func(f *routerLSPPeer) { _, _ = f.stack.srv.handleGetDiagnostics(t.Context(), req(f.path)) },
		"get_code_actions": func(f *routerLSPPeer) {
			_, _ = f.stack.srv.handleGetCodeActions(t.Context(), req(f.path))
		},
		"apply_code_action": func(f *routerLSPPeer) {
			_, _ = f.stack.srv.handleApplyCodeAction(t.Context(), req(f.path))
		},
		"fix_all_in_file": func(f *routerLSPPeer) { _, _ = f.stack.srv.handleFixAllInFile(t.Context(), req(f.path)) },
		"enrich":          func(f *routerLSPPeer) { f.stack.srv.enrichNodeOnDemand(t.Context(), f.node) },
		"confirm_refs":    func(f *routerLSPPeer) { f.stack.srv.confirmSymbolRefsAt(t.Context(), f.node, time.Now()) },
		"simulate": func(f *routerLSPPeer) {
			sim := &simulation{snapshots: [][]daemon.OverlayFile{{{Path: f.path, Content: "fn simulated() {}\n"}}}}
			f.stack.srv.simulateDiagnosticsAtStep(t.Context(), sim, 0, []string{f.path}, time.Millisecond)
		},
	}
	for name, call := range holders {
		for _, missing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/missing=%v", name, missing), func(t *testing.T) {
				f := newRouterLSPPeer(t, "")
				if missing {
					// The document cannot be opened, so the holder returns early.
					if err := os.Remove(f.path); err != nil {
						t.Fatal(err)
					}
				}
				call(f)
				if n := f.inUse(t); n != 0 {
					t.Fatalf("%s left %d pins", name, n)
				}
			})
		}
	}
}

// A panic while simulate_chain holds a file's language server (the tool
// firewall recovers it) must still release the server's pin.
func TestSimulateDiagnosticsReleasesItsServerOnPanic(t *testing.T) {
	f := newRouterLSPPeer(t, "")
	f.stack.srv.simulateDiagnosticsHook = func(string) {
		if got := f.inUse(t); got != 1 {
			t.Errorf("pins while simulating = %d, want 1", got)
		}
		panic("injected simulate panic")
	}
	sim := &simulation{snapshots: [][]daemon.OverlayFile{{{Path: f.path, Content: "fn simulated() {}\n"}}}}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the injected panic never fired")
			}
		}()
		f.stack.srv.simulateDiagnosticsAtStep(t.Context(), sim, 0, []string{f.path}, time.Millisecond)
	}()
	if n := f.inUse(t); n != 0 {
		t.Fatalf("panicking simulation left %d pins", n)
	}
}
