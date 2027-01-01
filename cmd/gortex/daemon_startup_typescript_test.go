package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/lspuri"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/semantic/lsp"
	"github.com/zzet/gortex/internal/serverstack"
)

// serveTypeScriptFixture answers initialize and definition requests on ln for
// one connection; the returned channel closes when that connection ends.
func serveTypeScriptFixture(ln net.Listener, root string) <-chan struct{} {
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
	return closed
}

func newStartupTypeScriptFixture(t *testing.T, root string) (*lsp.Router, *lsp.ServerSpec, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closed := serveTypeScriptFixture(ln, root)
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

	return router, spec, closed
}

// Warmup stops the router-backed TypeScript server its resolver helper
// started once the startup resolve is done, instead of leaving it idle until
// the reaper's timeout. A helper-owned pool (pool size above one) and eager
// LSP enrichment, which reuses the server straight away, keep it running.
func TestWarmupClosesStartupTypeScriptServers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		poolSize  string
		eagerLSP  bool
		wantClose bool
	}{
		{name: "router_backed", wantClose: true},
		{name: "helper_pool", poolSize: "2"},
		{name: "eager_lsp", eagerLSP: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GORTEX_LSP_POOL_SIZE", tc.poolSize)
			dir := t.TempDir()
			root := filepath.Join(dir, "web")
			require.NoError(t, os.MkdirAll(root, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "main.ts"), []byte("target();\n"), 0o600))
			root, err := filepath.EvalSymlinks(root)
			require.NoError(t, err)

			router, spec, closed := newStartupTypeScriptFixture(t, root)

			// Stand in for the startup resolve: the helper registered for the
			// checkout asks the router-backed server one definition.
			resolved := false
			previous := buildStartupResolverHelper
			buildStartupResolverHelper = func(r *lsp.Router, absRoot string, _ int, logger *zap.Logger) (resolver.LSPHelper, []string) {
				helper := serverstack.BuildResolverLSPHelper(r, spec, absRoot, 1, logger)
				_, _, resolved = helper.Definition("main.ts", 1, "target")
				return helper, []string{"typescript-language-server"}
			}
			t.Cleanup(func() { buildStartupResolverHelper = previous })

			g, err := store_sqlite.Open(filepath.Join(dir, "store.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, g.Close()) })
			cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
			require.NoError(t, err)
			cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "web"}})
			reg := parser.NewRegistry()
			reg.Register(languages.NewGoExtractor())
			mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			state := &daemonState{
				graph: g, multiIndexer: mi, configManager: cm,
				lspRouter: router, resolverLSPRegistry: lsp.NewResolverHelperRegistry(),
				eagerLSP: tc.eagerLSP,
			}
			watcher, _ := warmupDaemonState(state, zap.NewNop(), func() {})
			if watcher != nil {
				t.Cleanup(func() { _ = watcher.Stop() })
			}

			require.True(t, resolved, "the startup resolve reached the fixture server")
			if !tc.wantClose {
				stats := router.Stats()
				require.Len(t, stats, 1, "the server stays up for its next user")
				require.Zero(t, stats[0].InUse)
				return
			}
			require.Empty(t, router.Stats(), "the idle server is stopped after the startup resolve")
			select {
			case <-closed: // the server saw its connection end
			case <-time.After(10 * time.Second):
				t.Fatal("the fixture server's connection is still open")
			}
		})
	}
}

func TestWarmupResumesStartupLSPAfterReadyBeforeServerClose(t *testing.T) {
	t.Setenv("GORTEX_LSP_POOL_SIZE", "1")
	dir := t.TempDir()
	root := filepath.Join(dir, "web")
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.ts"), []byte("export function run() {\n  first();\n  second();\n}\n"), 0o600))
	root, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "web"}})
	reg := parser.NewRegistry()
	reg.Register(languages.NewTypeScriptExtractor())
	previous := buildStartupResolverHelper
	t.Cleanup(func() { buildStartupResolverHelper = previous })
	start := func(clean bool) {
		t.Helper()
		router, spec, closed := newStartupTypeScriptFixture(t, root)
		buildStartupResolverHelper = func(r *lsp.Router, absRoot string, _ int, logger *zap.Logger) (resolver.LSPHelper, []string) {
			return serverstack.BuildResolverLSPHelper(r, spec, absRoot, 1, logger), []string{"typescript-language-server"}
		}
		g, err := store_sqlite.Open(filepath.Join(dir, "store.sqlite"))
		require.NoError(t, err)
		defer func() { require.NoError(t, g.Close()) }()
		registry := lsp.NewResolverHelperRegistry()
		mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
		mi.SetResolverLSPHelper(registry)
		defer func() { require.NoError(t, mi.Close(context.Background())) }()
		state := &daemonState{graph: g, multiIndexer: mi, configManager: cm, lspRouter: router, resolverLSPRegistry: registry}
		ready := false
		watcher, timings := warmupDaemonState(state, zap.NewNop(), func() {
			ready = true
			if clean {
				// The pending question has not been consumed and the lazy server
				// has not even been started when the daemon advertises readiness.
				pending, err := g.HasDeferredLSP(t.Context())
				require.NoError(t, err)
				require.True(t, pending)
				require.Empty(t, router.Stats())
			}
		})
		if watcher != nil {
			defer func() { require.NoError(t, watcher.Stop()) }()
		}
		require.NoError(t, timings.err)
		require.NoError(t, timings.resolveErr)
		require.True(t, ready)
		if clean {
			require.Zero(t, timings.reposChanged)
			require.Zero(t, timings.filesReindexed)
		}
		pending, err := g.HasDeferredLSP(t.Context())
		require.NoError(t, err)
		require.Equal(t, !clean, pending)
		require.Empty(t, router.Stats(), "the lookup must not restart a server after the shutdown step")
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("the fixture did not see its startup connection close")
		}
	}
	t.Setenv(resolver.LSPResolvePassBudgetEnv, "1ns")
	start(false)
	t.Setenv(resolver.LSPResolvePassBudgetEnv, "off")
	start(true)
}

func TestCloseStartupTypeScriptServersWithoutRouter(t *testing.T) {
	closeStartupTypeScriptServers(nil, []string{t.TempDir()}, time.Second, zap.NewNop()) // no router: no-op
}
