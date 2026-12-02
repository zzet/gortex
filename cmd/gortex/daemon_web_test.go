package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func TestDaemonWebUIKeepsToolGuards(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{"index.html": "Home", "graph.html": "Graph", ".hidden": "private"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600))
	}
	outside := filepath.Join(t.TempDir(), "other.txt")
	require.NoError(t, os.WriteFile(outside, []byte("never serve"), 0o600))
	if err := os.Symlink(outside, filepath.Join(dir, "outside.txt")); err != nil {
		t.Logf("symlink unavailable: %v", err)
	}
	for _, addr := range []string{"", "0.0.0.0:7411"} {
		_, err := openDaemonWebUI(dir, addr, "")
		require.ErrorContains(t, err, "tokenless loopback")
	}
	_, err := openDaemonWebUI(dir, "127.0.0.1:7411", "secret")
	require.ErrorContains(t, err, "tokenless loopback")
	web, err := openDaemonWebUI(dir, "127.0.0.1:7411", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, web.root.Close()) })
	stream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("stream")) })
	api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("api")) })
	token := ""
	h := composeDaemonHTTPHandler(stream, api, func() string { return token }, "", web)

	for _, tc := range []struct {
		method, path, host, origin string
		status                     int
		body                       string
	}{
		{"GET", "/", "127.0.0.1:7411", "", 200, "Home"},
		{"GET", "/graph", "localhost:7411", "", 200, "Graph"},
		{"HEAD", "/graph", "localhost:7411", "", 200, ""},
		{"GET", "/outside.txt", "localhost:7411", "", 404, ""},
		{"GET", "/.hidden", "localhost:7411", "", 404, ""},
		{"GET", "/unknown", "localhost:7411", "", 404, ""},
		{"GET", "/mcp", "localhost:7411", "", 200, "stream"},
		{"POST", "/mcp", "localhost:7411", "http://localhost:7411", 200, "stream"},
		{"GET", "/healthz", "localhost:7411", "", 200, "stream"},
		{"POST", "/v1/tools/test", "localhost:7411", "http://localhost:7411", 200, "api"},
		{"POST", "/v1/tools/test", "localhost:7411", "https://example.test", 403, ""},
		{"POST", "/v1/tools/test", "localhost:7411", "http://localhost:9000", 403, ""},
		{"GET", "/graph", "example.test:7411", "", 403, ""},
		{"GET", "/graph", "host.docker.internal:7411", "", 403, ""},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Host = tc.host
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		require.Equal(t, tc.status, w.Code, "%s %s from %s", tc.method, tc.path, tc.origin)
		if tc.body != "" || tc.method == "HEAD" {
			require.Equal(t, tc.body, w.Body.String())
		}
	}
	token = "changed"
	r := httptest.NewRequest(http.MethodGet, "/v1/health", nil)
	r.Host = "localhost:7411"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	require.Equal(t, http.StatusUnauthorized, w.Code, "web route must not bypass API auth")
}

func TestBundledDaemonWebUIOnlyOnTokenlessLoopback(t *testing.T) {
	prev := embeddedDaemonWeb
	t.Cleanup(func() { embeddedDaemonWeb = prev })
	embeddedDaemonWeb = nil
	require.Nil(t, bundledDaemonWebUI("127.0.0.1:7411", ""))
	embeddedDaemonWeb = fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("mock index")}}
	require.Nil(t, bundledDaemonWebUI("", ""))
	require.Nil(t, bundledDaemonWebUI("0.0.0.0:7411", ""))
	require.Nil(t, bundledDaemonWebUI("127.0.0.1:7411", "secret"))
	require.NotNil(t, bundledDaemonWebUI("[::1]:7411", ""))
}
