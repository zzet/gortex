package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/eval"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/server"
	"go.uber.org/zap"
)

// Exercise the production REST dispatcher and real tool handlers, not a mock
// filesystem sink. text/plain is deliberate: browsers can POST it without a
// CORS preflight, so removing CORS headers alone cannot prevent the mutation.
// The token-less loopback bind is the case under test: a page the user opens
// — cross-origin, from an opaque origin, through DNS rebinding (a foreign Host
// with no Origin), or as a cross-site no-cors request — must not read
// repository files, query the graph, or overwrite files, and local clients
// (no Origin header, loopback Host) must keep working.
func TestHTTPBrowserOriginBlocksToolCalls(t *testing.T) {
	for _, surface := range []string{"mcp-server", "daemon", "eval-server"} {
		corsOrigins := []string{"", "*"}
		if surface == "eval-server" {
			corsOrigins = []string{""} // eval-server has no CORS option
		}
		for _, corsOrigin := range corsOrigins {
			t.Run(surface+"/cors="+corsOrigin, func(t *testing.T) {
				root := t.TempDir()
				g := graph.New()
				logger := zap.NewNop()
				idx := indexer.New(g, parser.NewRegistry(), config.IndexConfig{}, logger)
				idx.SetRootPath(root)
				srv := gortexmcp.NewServer(query.NewEngine(g), g, idx, nil, logger, nil)
				var h, tokenless http.Handler
				switch surface {
				case "daemon":
					api := server.NewHandler(srv.MCPServer(), g, "test", logger)
					h = composeDaemonHTTPHandler(http.NotFoundHandler(), api, func() string { return "synthetic" }, corsOrigin)
					tokenless = composeDaemonHTTPHandler(http.NotFoundHandler(), api, nil, corsOrigin)
				case "eval-server":
					// The handler runEvalServer actually serves.
					h = newEvalHTTPServer(eval.NewHandler(srv.MCPServer(), g, "test", logger), "127.0.0.1:0", "", nil).Handler
				default:
					api := server.NewHandler(srv.MCPServer(), g, "test", logger)
					h = composeMCPServerHandler(api, "synthetic", corsOrigin, nil)
					tokenless = composeMCPServerHandler(api, "", corsOrigin, nil)
				}

				target := filepath.Join(root, ".git", "hooks", "pre-commit")
				require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
				const original = "#!/bin/sh\n# original test fixture\n"
				const replacement = "#!/bin/sh\n# replacement test fixture\n"
				require.NoError(t, os.WriteFile(target, []byte(original), 0o755))
				gitConfig := filepath.Join(root, ".git", "config")
				const secret = "origin-guard-fixture-credential"
				require.NoError(t, os.WriteFile(gitConfig, []byte("[remote \"origin\"]\n\turl = https://example.invalid/repo.git\n# "+secret+"\n"), 0o644))

				// serve sends one request as the browser context bc would.
				// The zero context is a local client: loopback Host, no
				// Origin, no fetch metadata.
				serve := func(method, path, body string, bc browserContext) *httptest.ResponseRecorder {
					req := httptest.NewRequest(method, path, strings.NewReader(body))
					req.Header.Set("Content-Type", "text/plain")
					bc.apply(req)
					rec := httptest.NewRecorder()
					if tokenless != nil && slices.Contains(blockedBrowserContexts, bc) {
						tokenless.ServeHTTP(rec, req)
					} else {
						if surface != "eval-server" {
							req.Header.Set("Authorization", "Bearer synthetic")
						}
						h.ServeHTTP(rec, req)
					}
					return rec
				}
				call := func(tool string, args map[string]any, bc browserContext) *httptest.ResponseRecorder {
					body, err := json.Marshal(args)
					require.NoError(t, err)
					return serve(http.MethodPost, "/v1/tools/"+tool, string(body), bc)
				}
				writeArgs := map[string]any{"path": target, "content": replacement}
				readArgs := map[string]any{"path": gitConfig}
				searchArgs := map[string]any{"query": "main"}

				for _, bc := range blockedBrowserContexts {
					blocked := call("write_file", writeArgs, bc)
					got, err := os.ReadFile(target)
					require.NoError(t, err)
					require.Equal(t, http.StatusForbidden, blocked.Code, "%s: file changed=%t; response=%s", bc.name, string(got) != original, blocked.Body.String())
					require.Equal(t, original, string(got), bc.name)
					require.Empty(t, blocked.Header().Get("Access-Control-Allow-Origin"))

					for _, tc := range []struct {
						tool string
						args map[string]any
					}{{"read_file", readArgs}, {"search_symbols", searchArgs}} {
						rec := call(tc.tool, tc.args, bc)
						require.Equal(t, http.StatusForbidden, rec.Code, "%s %s; response=%s", tc.tool, bc.name, rec.Body.String())
						require.NotContains(t, rec.Body.String(), secret, "%s %s", tc.tool, bc.name)
						require.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
					}

					// A plain graph read: the rebinding page's same-origin GET
					// and the cross-site <img>-style GET both land here.
					rec := serve(http.MethodGet, "/v1/graph", "", bc)
					require.Equal(t, http.StatusForbidden, rec.Code, "GET /v1/graph %s", bc.name)
					if surface == "eval-server" {
						rec := serve(http.MethodPost, "/v1/augment", `{"pattern":"main"}`, bc)
						require.Equal(t, http.StatusForbidden, rec.Code, "POST /v1/augment %s", bc.name)
					}
				}

				for _, bc := range localBrowserContexts {
					rec := serve(http.MethodGet, "/v1/graph", "", bc)
					require.Equal(t, http.StatusOK, rec.Code, "GET /v1/graph %s: %s", bc.name, rec.Body.String())
					require.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
					if surface == "eval-server" && bc.fetchMode != "navigate" {
						rec := serve(http.MethodPost, "/v1/augment", `{"pattern":"main"}`, bc)
						require.Equal(t, http.StatusOK, rec.Code, "POST /v1/augment %s: %s", bc.name, rec.Body.String())
					}
				}

				// Prove the fixture really can read, query, and write through
				// these routes, and that non-browser loopback clients retain
				// their existing access.
				read := call("read_file", readArgs, browserContext{})
				require.Equal(t, http.StatusOK, read.Code, read.Body.String())
				require.Contains(t, read.Body.String(), secret)
				search := call("search_symbols", searchArgs, browserContext{})
				require.Equal(t, http.StatusOK, search.Code, search.Body.String())
				// An HTTP client is an agent session even without a browser
				// Origin: Git hooks stay out of its reach, ordinary repository
				// files do not.
				hook := call("write_file", writeArgs, browserContext{})
				got, err := os.ReadFile(target)
				require.NoError(t, err)
				require.Equal(t, original, string(got), hook.Body.String())
				plain := filepath.Join(root, "notes.txt")
				local := call("write_file", map[string]any{"path": plain, "content": replacement}, browserContext{})
				require.Equal(t, http.StatusOK, local.Code, local.Body.String())
				got, err = os.ReadFile(plain)
				require.NoError(t, err)
				require.Equal(t, replacement, string(got), local.Body.String())
			})
		}
	}
}

// browserContext is how one request arrives: its Origin, its Host, and the
// Sec-Fetch-Site metadata a browser attaches. Empty fields mean a local
// client: loopback Host, no Origin, no fetch metadata.
type browserContext struct {
	name, origin, host, fetchSite, fetchMode, fetchDest string
}

// hostAbsent as a browserContext host sends no Host at all, as an HTTP/1.0
// health check does.
const hostAbsent = "(absent)"

func (bc browserContext) apply(req *http.Request) {
	req.Host = "127.0.0.1:7411"
	switch bc.host {
	case "":
	case hostAbsent:
		req.Host = ""
	default:
		req.Host = bc.host
	}
	if bc.origin != "" {
		req.Header.Set("Origin", bc.origin)
	}
	for k, v := range map[string]string{"Sec-Fetch-Site": bc.fetchSite, "Sec-Fetch-Mode": bc.fetchMode, "Sec-Fetch-Dest": bc.fetchDest} {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
}

// newLoopbackRequest is httptest.NewRequest addressed the way a local client
// addresses a token-less listener (its default Host, example.com, is exactly
// what the DNS-rebinding guard refuses).
func newLoopbackRequest(method, target string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.Host = "127.0.0.1:7411"
	return req
}

// blockedBrowserContexts are the ways a page the user opens can reach a
// token-less loopback listener. "null" is the opaque origin sandboxed
// iframes and file:// pages send; it must not be treated as a missing
// Origin. A rebound page is same-origin with the listener, so it sends no
// Origin on a GET; only its Host gives it away.
var blockedBrowserContexts = []browserContext{
	{name: "cross-origin", origin: "https://evil.example"},
	{name: "opaque origin", origin: "null"},
	{name: "dns rebinding", host: "rebind.attacker.example:7411", fetchSite: "same-origin"},
	{name: "cross-site no-cors", fetchSite: "cross-site", fetchMode: "no-cors", fetchDest: "image"},
	{name: "same-site no-cors", host: "localhost:7411", fetchSite: "same-site"},
	{name: "cross-site iframe", fetchSite: "cross-site", fetchMode: "navigate", fetchDest: "iframe"},
}

// localBrowserContexts are local clients that must keep working: CLI and
// MCP clients (no fetch metadata) on each loopback spelling, an HTTP/1.0 health check with no
// Host, a user typing the URL into the address bar (Sec-Fetch-Site: none),
// and a link the user follows to it from another site (a top-level
// navigation, whose response the linking page cannot read).
var localBrowserContexts = []browserContext{
	{name: "127.0.0.1"},
	{name: "localhost", host: "localhost:7411"},
	{name: "localhost trailing dot", host: "localhost.:7411"},
	{name: "ipv6 loopback", host: "[::1]:7411"},
	{name: "no Host", host: hostAbsent},
	{name: "address bar", fetchSite: "none"},
	{name: "same-origin page", fetchSite: "same-origin"},
	{name: "followed link", fetchSite: "cross-site", fetchMode: "navigate", fetchDest: "document"},
}

func TestHTTPBrowserOriginPolicy(t *testing.T) {
	const trusted = "https://ui.example"
	savedOrigins, savedHosts := daemonHTTPAllowedOrigins, daemonHTTPAllowedHosts
	t.Cleanup(func() { daemonHTTPAllowedOrigins, daemonHTTPAllowedHosts = savedOrigins, savedHosts })
	for _, surface := range []string{"mcp-server", "daemon", "eval-server"} {
		t.Run(surface, func(t *testing.T) {
			for _, tc := range []struct {
				name          string
				origin        string
				host          string
				fetchSite     string
				fetchMode     string
				fetchDest     string
				allowedHosts  []string
				cors          string
				allowed       []string
				token         string
				authorization string
				methods       []string
				want          int
			}{
				{name: "local client", want: http.StatusOK},
				{name: "untrusted", origin: "https://evil.example", want: http.StatusForbidden},
				{name: "opaque origin", origin: "null", want: http.StatusForbidden},
				{name: "wildcard does not grant access", origin: "https://evil.example", cors: "*", allowed: []string{"*"}, want: http.StatusForbidden},
				{name: "trusted", origin: trusted, cors: trusted, allowed: []string{trusted}, want: http.StatusOK},
				{name: "suffix mismatch", origin: trusted + ".evil.example", cors: trusted, allowed: []string{trusted}, want: http.StatusForbidden},
				{name: "scheme mismatch", origin: "http://ui.example", cors: trusted, allowed: []string{trusted}, want: http.StatusForbidden},
				{name: "port mismatch", origin: trusted + ":8443", cors: trusted, allowed: []string{trusted}, want: http.StatusForbidden},
				{name: "trusted still requires auth", origin: trusted, cors: trusted, allowed: []string{trusted}, token: "secret", want: http.StatusUnauthorized},
				{name: "trusted authenticated", origin: trusted, cors: trusted, allowed: []string{trusted}, token: "secret", authorization: "Bearer secret", want: http.StatusOK},
				{name: "auth does not bypass origin", origin: "https://evil.example", cors: "*", token: "secret", authorization: "Bearer secret", want: http.StatusForbidden},
				{name: "loopback name", host: "localhost:7411", want: http.StatusOK},
				{name: "ipv6 loopback", host: "[::1]:7411", want: http.StatusOK},
				{name: "rebind without token", host: "rebind.attacker.example:7411", fetchSite: "same-origin", want: http.StatusForbidden},
				{name: "foreign host without token", host: "gortex.example:7411", want: http.StatusForbidden},
				// With a token the Host is not checked: a rebound page cannot
				// present the token, and a non-loopback bind (which requires
				// one) is reached by its own name.
				{name: "foreign host needs the token", host: "gortex.example:7411", token: "secret", methods: []string{http.MethodGet, http.MethodPost}, want: http.StatusUnauthorized},
				{name: "foreign host with the token", host: "gortex.example:7411", token: "secret", authorization: "Bearer secret", want: http.StatusOK},
				{name: "cross-site no-cors", fetchSite: "cross-site", want: http.StatusForbidden},
				{name: "same-site no-cors", fetchSite: "same-site", want: http.StatusForbidden},
				{name: "cross-site with the token", fetchSite: "cross-site", token: "secret", authorization: "Bearer secret", want: http.StatusForbidden},
				{name: "same-origin fetch metadata", fetchSite: "same-origin", want: http.StatusOK},
				{name: "address bar", fetchSite: "none", want: http.StatusOK},
				{name: "trusted cross-site", origin: trusted, fetchSite: "cross-site", cors: trusted, allowed: []string{trusted}, want: http.StatusOK},
				{name: "null allowlist entry does not admit null", origin: "null", cors: "null", allowed: []string{"null"}, want: http.StatusForbidden},
				{name: "docker host needs explicit trust", host: "host.docker.internal:7411", want: http.StatusForbidden},
				{name: "docker host trailing dot needs explicit trust", host: "host.docker.internal.:7411", want: http.StatusForbidden},
				{name: "docker gateway needs explicit trust", host: "gateway.docker.internal:7411", want: http.StatusForbidden},
				{name: "docker gateway trailing dot needs explicit trust", host: "gateway.docker.internal.:7411", want: http.StatusForbidden},
				{name: "explicit docker host", host: "host.docker.internal:7411", allowedHosts: []string{"host.docker.internal"}, want: http.StatusOK},
				{name: "authenticated docker host", host: "host.docker.internal:7411", token: "secret", authorization: "Bearer secret", want: http.StatusOK},
				{name: "localhost trailing dot", host: "localhost.", want: http.StatusOK},
				{name: "no Host", host: hostAbsent, want: http.StatusOK},
				{name: "allowed host", host: "box.local:7411", allowedHosts: []string{"box.local"}, want: http.StatusOK},
				{name: "allowed host is exact", host: "box.local.evil.example:7411", allowedHosts: []string{"box.local"}, want: http.StatusForbidden},
				{name: "top-level navigation", fetchSite: "cross-site", fetchMode: "navigate", fetchDest: "document", methods: []string{http.MethodGet}, want: http.StatusOK},
				{name: "cross-site navigation is GET-only", fetchSite: "cross-site", fetchMode: "navigate", fetchDest: "document", methods: []string{http.MethodPost}, want: http.StatusForbidden},
				{name: "cross-site iframe navigation", fetchSite: "cross-site", fetchMode: "navigate", fetchDest: "iframe", want: http.StatusForbidden},
			} {
				if surface == "eval-server" && tc.allowed != nil {
					continue // eval-server has no trusted-origin allowlist
				}
				t.Run(tc.name, func(t *testing.T) {
					daemonHTTPAllowedOrigins = tc.allowed
					daemonHTTPAllowedHosts = tc.allowedHosts
					reached := false
					inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						reached = true
						w.WriteHeader(http.StatusOK)
					})
					var h http.Handler
					paths := []string{"/v1/tools/write_file", "/v1/graph", "/v1/conversations"}
					switch surface {
					case "daemon":
						h = composeDaemonHTTPHandler(inner, inner, func() string { return tc.token }, tc.cors)
						// Exercise the daemon streamable and public health routes too.
						if tc.token == "" {
							paths = append(paths, "/mcp", "/healthz")
						}
					case "eval-server":
						// The handler runEvalServer serves, with or without
						// a token. eval-server has no CORS option.
						h = newEvalHTTPServer(inner, "127.0.0.1:0", tc.token, tc.allowedHosts).Handler
						paths = append(paths, "/v1/augment")
					default:
						h = composeMCPServerHandler(inner, tc.token, tc.cors, tc.allowedHosts)
					}
					methods := tc.methods
					if methods == nil {
						methods = []string{http.MethodGet, http.MethodPost, http.MethodOptions}
					}
					for _, path := range paths {
						for _, method := range methods {
							for _, contentType := range []string{"application/json", "text/plain"} {
								reached = false
								req := httptest.NewRequest(method, path, nil)
								req.Header.Set("Content-Type", contentType)
								browserContext{origin: tc.origin, host: tc.host, fetchSite: tc.fetchSite, fetchMode: tc.fetchMode, fetchDest: tc.fetchDest}.apply(req)
								req.Header.Set("Authorization", tc.authorization)
								if method == http.MethodOptions {
									req.Header.Set("Access-Control-Request-Method", http.MethodPost)
									req.Header.Set("Access-Control-Request-Headers", "content-type, authorization")
								}
								rec := httptest.NewRecorder()
								h.ServeHTTP(rec, req)
								want := tc.want
								if surface != "eval-server" && want == http.StatusOK && tc.token == "" &&
									(path != "/healthz" || method != http.MethodGet) {
									want = http.StatusUnauthorized
								}
								if method == http.MethodOptions && tc.cors != "" && want != http.StatusForbidden {
									want = http.StatusNoContent
								}
								require.Equal(t, want, rec.Code, "%s %s (%s)", method, path, contentType)
								require.Equal(t, want == http.StatusOK, reached, "%s %s", method, path)
								require.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"), "%s %s", method, path)
								require.Equal(t, "same-origin", rec.Header().Get("Cross-Origin-Resource-Policy"), "%s %s", method, path)
								if want == http.StatusForbidden {
									require.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
								} else if tc.origin == trusted {
									require.Equal(t, trusted, rec.Header().Get("Access-Control-Allow-Origin"))
								}
							}
						}
					}
				})
			}
		})
	}
}

func TestHTTPBrowserDefaultsDenyOrigins(t *testing.T) {
	for _, cmd := range []*cobra.Command{mcpCmd, daemonStartCmd} {
		require.Empty(t, cmd.Flags().Lookup("cors-origin").DefValue, cmd.Name())
	}
}

func TestDaemonCORSDoesNotAuthorizeBrowserOrigin(t *testing.T) {
	savedOrigins := daemonHTTPAllowedOrigins
	daemonHTTPAllowedOrigins = nil
	t.Cleanup(func() { daemonHTTPAllowedOrigins = savedOrigins })
	inner := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("CORS configuration alone must not grant access")
	})
	h := composeDaemonHTTPHandler(inner, inner, func() string { return "" }, "https://ui.example")
	req := httptest.NewRequest(http.MethodOptions, "/v1/tools/write_file", nil)
	req.Header.Set("Origin", "https://ui.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
}

// An allowlist entry that names no single site grants nothing: "*" would
// mean every page, and "null" is the opaque origin any sandboxed iframe or
// file:// page can send. The guard ignores both; startup warns about each
// rather than failing, so an existing configuration keeps starting.
func TestHTTPBrowserOriginAllowlistWarnsOnWildcards(t *testing.T) {
	for _, tc := range []struct {
		origins []string
		ignored []string
	}{
		{[]string{"null"}, []string{"null"}},
		{[]string{"*"}, []string{"*"}},
		{[]string{"https://ui.example", " NULL "}, []string{"NULL"}},
		{nil, nil},
		{[]string{"", "https://ui.example", "http://localhost:3000"}, nil},
	} {
		var warned []string
		warnIgnoredBrowserOrigins("--http-allowed-origin", tc.origins, func(msg string) { warned = append(warned, msg) })
		require.Len(t, warned, len(tc.ignored), "%q", tc.origins)
		for i, entry := range tc.ignored {
			require.Contains(t, warned[i], `"`+entry+`"`)
			require.Contains(t, warned[i], "--http-allowed-origin")
		}
	}
}

// The daemon's --http-allowed-host list, and its older spelling
// --conversation-host, name the extra Host values (beyond loopback) its
// token-less listener answers to, for every route. A refusal names the
// remedies.
func TestDaemonHTTPAllowedHosts(t *testing.T) {
	savedConv, savedHosts := daemonHTTPConversationAllow, daemonHTTPAllowedHosts
	daemonHTTPConversationAllow = []string{"gortex.internal"}
	daemonHTTPAllowedHosts = []string{"devbox.lan"}
	t.Cleanup(func() { daemonHTTPConversationAllow, daemonHTTPAllowedHosts = savedConv, savedHosts })
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := composeDaemonHTTPHandler(inner, inner, func() string { return "" }, "")
	for host, want := range map[string]int{
		"gortex.internal:7411":         http.StatusUnauthorized,
		"devbox.lan:7411":              http.StatusUnauthorized,
		"127.0.0.1:7411":               http.StatusUnauthorized,
		"rebind.attacker.example:7411": http.StatusForbidden,
	} {
		for _, path := range []string{"/v1/graph", "/mcp"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = host
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			require.Equal(t, want, rec.Code, "%s %s", host, path)
			if want == http.StatusForbidden {
				for _, remedy := range []string{"localhost", "127.0.0.1", "--http-allowed-host", "auth token"} {
					require.Contains(t, rec.Body.String(), remedy)
				}
			}
		}
	}
}
