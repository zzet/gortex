package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestComposeDaemonHTTPHandler asserts the daemon's single HTTP listener
// routes /mcp to the streamable surface and /v1 to the REST handler, that
// /v1 is bearer-auth gated, and that CORS headers are emitted.
func TestComposeDaemonHTTPHandler(t *testing.T) {
	savedOrigins := daemonHTTPAllowedOrigins
	daemonHTTPAllowedOrigins = []string{"https://app.example.com"}
	t.Cleanup(func() { daemonHTTPAllowedOrigins = savedOrigins })
	streamH := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("MCP"))
	})
	v1 := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("V1"))
	})

	h := composeDaemonHTTPHandler(streamH, v1, func() string { return "secret" }, "*")

	// /mcp (and any non-/v1 path) routes to the streamable surface.
	t.Run("mcp routes to streamable", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req.Header.Set("Authorization", "Bearer secret")
		h.ServeHTTP(rec, req)
		if rec.Body.String() != "MCP" {
			t.Fatalf("/mcp body = %q, want MCP", rec.Body.String())
		}
	})

	// /v1 without a token is rejected.
	t.Run("v1 requires auth", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("/v1 without token = %d, want 401", rec.Code)
		}
	})

	// /v1 with the bearer token reaches the REST handler.
	t.Run("v1 with token reaches handler", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/health", nil)
		req.Header.Set("Authorization", "Bearer secret")
		h.ServeHTTP(rec, req)
		if rec.Body.String() != "V1" {
			t.Fatalf("/v1 with token body = %q, want V1", rec.Body.String())
		}
	})

	// CORS preflight is answered (and exempt from auth) with the origin header.
	t.Run("cors preflight", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodOptions, "/v1/tools/search_symbols", nil)
		req.Header.Set("Origin", "https://app.example.com")
		h.ServeHTTP(rec, req)
		if rec.Header().Get("Access-Control-Allow-Origin") == "" {
			t.Fatalf("missing Access-Control-Allow-Origin header on preflight")
		}
	})
}

// TestComposeDaemonHTTPHandler_NoCORS asserts an empty origin skips the
// CORS wrapper (no header injected).
func TestComposeDaemonHTTPHandler_NoCORS(t *testing.T) {
	v1 := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})
	h := composeDaemonHTTPHandler(http.NewServeMux(), v1, func() string { return "" }, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/health", nil)
	req.Header.Set("Origin", "https://app.example.com")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("untrusted browser origin = %d, want 403", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("CORS header present with empty origin: %q", got)
	}
}

func TestProtectedTCPRoutesRequireBearer(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		compose    func(http.Handler, func() string) http.Handler
	}{
		{"daemon MCP", "/mcp", func(inner http.Handler, token func() string) http.Handler {
			return composeDaemonHTTPHandler(inner, inner, token, "")
		}},
		{"daemon REST", "/v1/health", func(inner http.Handler, token func() string) http.Handler {
			return composeDaemonHTTPHandler(inner, inner, token, "")
		}},
		{"standalone REST", "/v1/health", func(inner http.Handler, token func() string) http.Handler {
			return composeMCPServerHandler(inner, token(), "", nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, policy := range []struct {
				name, token, authorization string
				want                       int
			}{
				{"unconfigured", "", "", http.StatusUnauthorized},
				{"unconfigured with header", "", "Bearer synthetic", http.StatusUnauthorized},
				{"missing", "synthetic", "", http.StatusUnauthorized},
				{"wrong", "synthetic", "Bearer different", http.StatusUnauthorized},
				{"authenticated", "synthetic", "Bearer synthetic", http.StatusNoContent},
			} {
				t.Run(policy.name, func(t *testing.T) {
					reached := false
					inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						reached = true
						w.WriteHeader(http.StatusNoContent)
					})
					h := tc.compose(inner, func() string { return policy.token })
					req := newLoopbackRequest(http.MethodGet, tc.path, nil)
					req.Header.Set("Authorization", policy.authorization)
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					if rec.Code != policy.want || reached != (policy.want == http.StatusNoContent) {
						t.Fatalf("status = %d, reached = %t, want status %d", rec.Code, reached, policy.want)
					}
				})
			}
		})
	}
}

func TestDaemonTCPAuthRotationPreservesLiveness(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	token := "synthetic"
	h := composeDaemonHTTPHandler(inner, inner, func() string { return token }, "")
	for _, tc := range []struct {
		method, path, token, authorization string
		want                               int
	}{
		{http.MethodGet, "/healthz", "synthetic", "", http.StatusNoContent},
		{http.MethodHead, "/healthz", "", "", http.StatusNoContent},
		{http.MethodPost, "/healthz", "", "", http.StatusUnauthorized},
		{http.MethodGet, "/healthz/extra", "", "", http.StatusUnauthorized},
		{http.MethodGet, "/mcp", "", "Bearer synthetic", http.StatusUnauthorized},
		{http.MethodGet, "/mcp", "rotated", "Bearer rotated", http.StatusNoContent},
		{http.MethodGet, "/mcp", "rotated", "Bearer synthetic", http.StatusUnauthorized},
	} {
		token = tc.token
		req := newLoopbackRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", tc.authorization)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s: status = %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}
}
