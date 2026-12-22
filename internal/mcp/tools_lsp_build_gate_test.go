//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/lsp"
)

// recordingLSP is a minimal language server on a unix socket: it answers
// every request and records the documents opened in it.
type recordingLSP struct {
	mu     sync.Mutex
	opened []string
}

func startRecordingLSP(t *testing.T) (*recordingLSP, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "lsp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	r := &recordingLSP{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go r.serve(conn)
		}
	}()
	return r, sock
}

func (r *recordingLSP) serve(conn net.Conn) {
	defer conn.Close()
	rd := bufio.NewReader(conn)
	for {
		length := -1
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
				length, _ = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		if length < 0 {
			continue
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(rd, body); err != nil {
			return
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			} `json:"params"`
		}
		if json.Unmarshal(body, &msg) != nil || msg.Method == "" {
			continue
		}
		if msg.Method == "textDocument/didOpen" {
			r.mu.Lock()
			r.opened = append(r.opened, msg.Params.TextDocument.URI)
			r.mu.Unlock()
		}
		if len(msg.ID) == 0 {
			continue
		}
		result := "null"
		if msg.Method == "initialize" {
			result = `{"capabilities":{}}`
		}
		out := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, result)
		_, _ = fmt.Fprintf(conn, "Content-Length: %d\r\n\r\n%s", len(out), out)
	}
}

func (r *recordingLSP) openedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.opened)
}

// TestGetDiagnosticsBuildGateChecksWholeWorkspace: get_diagnostics opens the
// file in its language server; the build gate must check the workspace the
// server serves, not just the file's own directory, so a sourcekit-lsp config
// above the file keeps it out of the server — and a server the user has not
// turned on gets no document at all.
func TestGetDiagnosticsBuildGateChecksWholeWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix-socket stand-in server")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GORTEX_LSP_TRUST_BUILD", "")
	srv, _, repoRoot := newSingleRepoServer(t)
	root, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "Sources", "App"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "Sources", "App", "a.swift"), []byte("func a() {}\n"), 0o644))

	server, sock := startRecordingLSP(t)
	executable, err := os.Executable()
	require.NoError(t, err)
	spec := lsp.SpecWithOverridesConnect(lsp.SpecByName("sourcekit-lsp"), executable, nil, nil,
		&lsp.ConnectSpec{Network: "unix", Address: sock})
	provider := lsp.NewProviderFromSpec(spec, zap.NewNop())
	t.Cleanup(func() { _ = provider.Close() })
	srv.semanticMgr = semantic.NewManager(semantic.Config{}, zap.NewNop())
	srv.semanticMgr.RegisterProvider(provider)

	diagnose := func() string {
		t.Helper()
		req := mcplib.CallToolRequest{}
		req.Params.Name = "get_diagnostics"
		req.Params.Arguments = map[string]any{"path": "Sources/App/a.swift"}
		res, err := srv.handleGetDiagnostics(WithSessionCWD(context.Background(), root), req)
		require.NoError(t, err)
		txt, _ := singleTextContent(res)
		return txt
	}

	// Not turned on: nothing is opened.
	t.Setenv("GORTEX_LSP_SWIFT_TRUST_BUILD", "")
	out := diagnose()
	require.Contains(t, out, "sourcekit-lsp is off", out)
	require.Zero(t, server.openedCount())

	// Turned on, but the workspace root carries a sourcekit-lsp config that
	// is not committed: still nothing is opened.
	t.Setenv("GORTEX_LSP_SWIFT_TRUST_BUILD", "1")
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".sourcekit-lsp"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".sourcekit-lsp", "config.json"), []byte(`{}`), 0o644))
	out = diagnose()
	require.Contains(t, out, ".sourcekit-lsp/config.json", out)
	require.Zero(t, server.openedCount(), "the document must not reach the server")

	// Without it, the document opens.
	require.NoError(t, os.RemoveAll(filepath.Join(root, ".sourcekit-lsp")))
	out = diagnose()
	require.NotContains(t, out, "open document", out)
	require.Eventually(t, func() bool { return server.openedCount() == 1 }, 2*time.Second, 10*time.Millisecond, out)
}
