package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/server"
)

// httpTokenRequirementError returns a refusal when an HTTP surface is
// bound to a non-localhost address without a configured auth token, and nil
// otherwise. A localhost bind falls back to the daemon's own token file;
// externally reachable binds must carry a token the operator chose (flag or
// $GORTEX_DAEMON_HTTP_TOKEN).
func httpTokenRequirementError(addr, token string) error {
	if !isLocalhostBind(addr) && token == "" {
		return fmt.Errorf("--http-addr %q is non-localhost; --http-auth-token (or $GORTEX_DAEMON_HTTP_TOKEN) is required", addr)
	}
	return nil
}

// isLocalhostBind reports whether a bind address is a loopback host, used
// to decide whether the HTTP surface may run without a configured token. The
// address may carry a port (e.g. "127.0.0.1:7411", "localhost:7411",
// "[::1]:7411"); a wildcard bind ("0.0.0.0:7411", ":7411") or any
// non-loopback host is treated as externally reachable and so NOT
// localhost (a token is then required).
func isLocalhostBind(bind string) bool {
	host := bind
	if h, _, err := net.SplitHostPort(bind); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// configuredDaemonHTTPToken returns the token the operator set: the flag, which
// is fixed for the process lifetime, or the environment variable, read on every
// call so it can be rotated without a restart.
func configuredDaemonHTTPToken() string {
	if daemonHTTPAuthToken != "" {
		return daemonHTTPAuthToken
	}
	return os.Getenv("GORTEX_DAEMON_HTTP_TOKEN")
}

// daemonHTTPTokenFile holds the token the daemon creates for a localhost bind
// when the operator configured none. It lives in the config directory, which
// agent sessions cannot write.
func daemonHTTPTokenFile() string {
	return filepath.Join(platform.ConfigDir(), "http-token")
}

// daemonHTTPTokenSource returns the token each HTTP request is checked against:
// the configured one, else the one from the file it also returns. Call it only
// once the daemon owns its socket, so that two starting daemons do not both
// create the file. When the file is refused, refused says why and the source
// stays empty: protected routes then refuse every request, while the daemon
// keeps serving its socket.
func daemonHTTPTokenSource(logger *zap.Logger) (source func() string, file string, refused error) {
	var stored string
	if configuredDaemonHTTPToken() == "" {
		path := daemonHTTPTokenFile()
		stored, refused = loadOrCreateHTTPToken(path)
		if refused != nil {
			logger.Error("daemon: no usable HTTP token; /mcp and /v1 refuse every request", zap.Error(refused))
		} else {
			file = path
			logger.Info("daemon: HTTP requests need the token in this file", zap.String("path", path))
		}
	}
	return func() string {
		if token := configuredDaemonHTTPToken(); token != "" {
			return token
		}
		return stored
	}, file, refused
}

// loadOrCreateHTTPToken returns the token in path, creating the file with a
// random one when it does not exist. A file other users can access is refused
// rather than repaired: its token may already be known. Windows reports no such
// mode; there the profile directory's permissions protect the file.
func loadOrCreateHTTPToken(path string) (string, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return createHTTPToken(path)
	}
	if err != nil {
		return "", fmt.Errorf("HTTP token file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("HTTP token file %s is not a regular file", path)
	}
	if perm := info.Mode().Perm(); runtime.GOOS != "windows" && perm&0o077 != 0 {
		return "", fmt.Errorf("HTTP token file %s is accessible to other users (mode %04o); delete it and restart the daemon for a new token", path, perm)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("HTTP token file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("HTTP token file %s is empty; delete it and restart the daemon for a new token", path)
	}
	return token, nil
}

func createHTTPToken(path string) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate HTTP token: %w", err)
	}
	token := hex.EncodeToString(raw[:])
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create HTTP token directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("create HTTP token file: %w", err)
	}
	_, err = f.WriteString(token + "\n")
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("write HTTP token file: %w", err)
	}
	return token, nil
}

// resolveServerID loads or creates the per-machine server id. When
// cacheDir is empty the id lives alongside other gortex cache files
// (~/.gortex/cache/server.id); otherwise cacheDir/server.id.
func resolveServerID(cacheDir string) (string, error) {
	path := filepath.Join(cacheDir, "server.id")
	if cacheDir == "" {
		def, err := server.DefaultServerIDPath()
		if err != nil {
			return "", err
		}
		path = def
	}
	return server.LoadOrCreateServerID(path)
}
