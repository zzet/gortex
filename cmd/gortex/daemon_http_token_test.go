package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/testenv"
)

func TestLoadOrCreateHTTPToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config", "http-token")
	first, err := loadOrCreateHTTPToken(path)
	require.NoError(t, err)
	require.Len(t, first, 64)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	again, err := loadOrCreateHTTPToken(path)
	require.NoError(t, err)
	require.Equal(t, first, again, "a restart keeps the token")

	require.NoError(t, os.Remove(path))
	rotated, err := loadOrCreateHTTPToken(path)
	require.NoError(t, err)
	require.NotEqual(t, first, rotated, "deleting the file rotates the token")

	require.NoError(t, os.WriteFile(path, []byte("chosen by hand\n"), 0o600))
	chosen, err := loadOrCreateHTTPToken(path)
	require.NoError(t, err)
	require.Equal(t, "chosen by hand", chosen)

	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(path, 0o640))
		token, err := loadOrCreateHTTPToken(path)
		require.ErrorContains(t, err, "accessible to other users")
		require.Empty(t, token)
		require.NoError(t, os.Chmod(path, 0o600))
	}
	require.NoError(t, os.WriteFile(path, []byte(" \n"), 0o600))
	token, err := loadOrCreateHTTPToken(path)
	require.ErrorContains(t, err, "is empty")
	require.Empty(t, token)

	token, err = loadOrCreateHTTPToken(filepath.Dir(path))
	require.ErrorContains(t, err, "not a regular file")
	require.Empty(t, token)
}

func TestCreateHTTPTokenFailureLeavesNoFile(t *testing.T) {
	previous := openNewHTTPTokenFile
	t.Cleanup(func() { openNewHTTPTokenFile = previous })
	for _, tc := range []struct {
		name, want string
		spoil      func(path string, f *os.File) (*os.File, error)
	}{
		{"modes are not kept", "set GORTEX_DAEMON_HTTP_TOKEN", func(_ string, f *os.File) (*os.File, error) {
			return f, f.Chmod(0o777)
		}},
		{"write fails", "http-token", func(path string, f *os.File) (*os.File, error) {
			if err := f.Close(); err != nil {
				return nil, err
			}
			return os.Open(path)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && tc.name == "modes are not kept" {
				t.Skip("Windows reports no such modes")
			}
			openNewHTTPTokenFile = func(path string) (*os.File, error) {
				f, err := previous(path)
				if err != nil {
					return nil, err
				}
				return tc.spoil(path, f)
			}
			path := filepath.Join(t.TempDir(), "http-token")
			token, err := loadOrCreateHTTPToken(path)
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, token)
			require.NoFileExists(t, path)
		})
	}
}

func TestLoadOrCreateHTTPTokenRefusesLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating links needs a privilege on Windows")
	}
	dir := t.TempDir()
	target, link := filepath.Join(dir, "target"), filepath.Join(dir, "http-token")
	require.NoError(t, os.Symlink(target, link))
	token, err := loadOrCreateHTTPToken(link)
	require.ErrorContains(t, err, "not a regular file")
	require.Empty(t, token)
	require.NoFileExists(t, target, "a dangling link must not choose where the token goes")

	require.NoError(t, os.WriteFile(target, []byte("planted\n"), 0o600))
	token, err = loadOrCreateHTTPToken(link)
	require.ErrorContains(t, err, "not a regular file")
	require.Empty(t, token)
}

func TestDaemonHTTPTokenSourceWithoutHome(t *testing.T) {
	testenv.Sandbox(t)
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "GORTEX_DAEMON_HTTP_TOKEN"} {
		t.Setenv(key, "")
	}
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, t.TempDir())
	}
	source, file, err := daemonHTTPTokenSource(zap.NewNop())
	require.ErrorContains(t, err, "no home directory")
	require.Empty(t, file)
	require.Empty(t, source())
	require.NoFileExists(t, daemonHTTPTokenFile())
}

func TestDaemonHTTPTokenSource(t *testing.T) {
	testenv.Sandbox(t)
	previous := daemonHTTPAuthToken
	t.Cleanup(func() { daemonHTTPAuthToken = previous })
	daemonHTTPAuthToken = ""

	status := func(source func() string, token string) int {
		inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		req := newLoopbackRequest(http.MethodGet, "/v1/health", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		composeDaemonHTTPHandler(inner, inner, source, "").ServeHTTP(rec, req)
		return rec.Code
	}

	// A configured token is used alone and creates no file.
	t.Setenv("GORTEX_DAEMON_HTTP_TOKEN", "from-env")
	source, file, err := daemonHTTPTokenSource(zap.NewNop())
	require.NoError(t, err)
	require.Empty(t, file)
	require.Equal(t, http.StatusNoContent, status(source, "from-env"))
	require.NoFileExists(t, daemonHTTPTokenFile())

	t.Setenv("GORTEX_DAEMON_HTTP_TOKEN", "")
	core, logged := observer.New(zap.DebugLevel)
	source, file, err = daemonHTTPTokenSource(zap.New(core))
	require.NoError(t, err)
	require.Equal(t, daemonHTTPTokenFile(), file)
	stored, err := loadOrCreateHTTPToken(file)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, status(source, stored))
	require.Equal(t, http.StatusUnauthorized, status(source, ""))
	require.Equal(t, 1, logged.Len())
	require.Equal(t, map[string]any{"path": file}, logged.All()[0].ContextMap())
	require.NotContains(t, logged.All()[0].Message, stored)

	// With a token the Host name is not checked: a foreign one reaches the
	// liveness probe and nothing else.
	for path, want := range map[string]int{
		"/healthz": http.StatusNoContent, "/mcp": http.StatusUnauthorized, "/v1/health": http.StatusUnauthorized,
	} {
		inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		req := newLoopbackRequest(http.MethodGet, path, nil)
		req.Host = "gortex.example:7411"
		rec := httptest.NewRecorder()
		composeDaemonHTTPHandler(inner, inner, source, "").ServeHTTP(rec, req)
		require.Equal(t, want, rec.Code, path)
	}

	// Flag before environment before file.
	t.Setenv("GORTEX_DAEMON_HTTP_TOKEN", "from-env")
	require.Equal(t, "from-env", source())
	daemonHTTPAuthToken = "from-flag"
	require.Equal(t, "from-flag", source())

	// A refused file closes the protected routes and is not offered to clients.
	daemonHTTPAuthToken = ""
	t.Setenv("GORTEX_DAEMON_HTTP_TOKEN", "")
	require.NoError(t, os.WriteFile(daemonHTTPTokenFile(), nil, 0o600))
	closed, file, err := daemonHTTPTokenSource(zap.NewNop())
	require.ErrorContains(t, err, "is empty")
	require.Empty(t, file)
	require.Equal(t, http.StatusUnauthorized, status(closed, ""))
	require.Equal(t, http.StatusUnauthorized, status(closed, stored))
}

func TestDaemonStatusShowsHTTPTokenFile(t *testing.T) {
	for _, tc := range []struct {
		name, file, refused, want string
	}{
		{"token file", "/config/http-token", "", "127.0.0.1:7411 (token in /config/http-token)"},
		{"refused file", "", "HTTP token file /config/http-token is empty", "refuse every request: HTTP token file /config/http-token is empty"},
		{"configured token", "", "", "127.0.0.1:7411"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			require.NoError(t, renderDaemonStatusTo(&buf, daemon.StatusResponse{HTTPAddr: "127.0.0.1:7411", HTTPTokenFile: tc.file, HTTPTokenError: tc.refused}, "text"))
			require.Contains(t, buf.String(), tc.want)
			if tc.file == "" {
				require.NotContains(t, buf.String(), "token in")
			}
		})
	}
}
