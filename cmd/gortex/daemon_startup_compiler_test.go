package main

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
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/lspuri"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/lsp"
	"github.com/zzet/gortex/internal/serverstack"
)

type startupWindowProvider struct {
	semantic.Provider
	open int
}

func (p *startupWindowProvider) BeginStartupWarmup() func() {
	p.open++
	return func() { p.open-- }
}

func TestStartupCompilerWindowOpensEveryProviderWindowOnce(t *testing.T) {
	first, second := &startupWindowProvider{}, &startupWindowProvider{}
	var plain semantic.Provider = struct{ semantic.Provider }{}
	end := beginStartupCompilerWindow([]semantic.Provider{first, plain, second})
	require.Equal(t, 1, first.open)
	require.Equal(t, 1, second.open)
	end()
	end() // the early release after the base join and the deferred one
	require.Zero(t, first.open)
	require.Zero(t, second.open)
	beginStartupCompilerWindow(nil)() // no providers: nothing to end
}

// The startup resolve's router-backed TypeScript server is stopped once the
// resolve no longer uses it, instead of idling until the reaper's timeout.
func TestCloseStartupTypeScriptServersStopsTheIdleResolverServer(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.ts"), []byte("target();\n"), 0o600))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		reader := bufio.NewReader(c)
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
			if req.Method == "exit" {
				return
			}
			if len(req.ID) == 0 {
				continue
			}
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{"capabilities": map[string]any{"definitionProvider": true}}
			case "textDocument/definition":
				result = []lsp.Location{{URI: lspuri.PathToURI(filepath.Join(root, "main.ts"))}}
			}
			reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			if _, err := fmt.Fprintf(c, "Content-Length: %d\r\n\r\n%s", len(reply), reply); err != nil {
				return
			}
		}
	}()
	router := lsp.NewRouter(root, zap.NewNop())
	t.Cleanup(func() {
		_ = router.Close()
		_ = ln.Close()
		<-closed
	})
	spec := &lsp.ServerSpec{
		Name: "startup-ts-fixture", Languages: []string{"typescript"}, Extensions: []string{".ts"},
		Connect: &lsp.ConnectSpec{Network: "tcp", Address: ln.Addr().String()},
	}
	router.RegisterSpec(spec)
	helper := serverstack.BuildResolverLSPHelper(router, spec, root, 1, zap.NewNop())
	_, _, ok := helper.Definition("main.ts", 1, "target")
	require.True(t, ok)
	stats := router.Stats()
	require.Len(t, stats, 1, "the resolve left its server running")
	require.Zero(t, stats[0].InUse)

	closeStartupTypeScriptServers(router, []string{root})
	require.Empty(t, router.Stats(), "the idle server is stopped after the startup resolve")
	<-closed // the server saw its connection end

	closeStartupTypeScriptServers(nil, []string{root}) // no router: no-op
}
