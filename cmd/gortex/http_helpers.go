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
		if refused = httpTokenHomeError(); refused == nil {
			stored, refused = loadOrCreateHTTPToken(path)
		}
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

// httpTokenHomeError refuses a token file when no home directory is known: the
// config directory then lies in the temp directory other users share.
func httpTokenHomeError() error {
	if _, err := os.UserHomeDir(); err != nil && !filepath.IsAbs(os.Getenv("XDG_CONFIG_HOME")) {
		return fmt.Errorf("no home directory for the HTTP token file (%w); set GORTEX_DAEMON_HTTP_TOKEN", err)
	}
	return nil
}

// loadOrCreateHTTPToken returns the token in path, creating the file with a
// random one when it does not exist. A link is refused, and so is a file other
// users can access: its token may already be known, so it is not repaired.
func loadOrCreateHTTPToken(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return createHTTPToken(path)
	}
	if err != nil {
		return "", fmt.Errorf("HTTP token file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("HTTP token file %s is not a regular file", path)
	}
	if !privateHTTPTokenMode(info.Mode()) {
		return "", fmt.Errorf("HTTP token file %s is accessible to other users (mode %04o); delete it and restart the daemon for a new token, or set GORTEX_DAEMON_HTTP_TOKEN", path, info.Mode().Perm())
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

// privateHTTPTokenMode reports whether mode keeps other users out. Windows
// reports no such mode; there the directory's permissions protect the file.
func privateHTTPTokenMode(mode fs.FileMode) bool {
	return runtime.GOOS == "windows" || mode.Perm()&0o077 == 0
}

// openNewHTTPTokenFile is a variable so tests can stand in for a filesystem
// that does not keep modes or fails a write.
var openNewHTTPTokenFile = func(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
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
	f, err := openNewHTTPTokenFile(path)
	if err != nil {
		return "", fmt.Errorf("create HTTP token file: %w", err)
	}
	err = writeHTTPToken(f, token)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("create HTTP token file %s: %w", path, err)
	}
	return token, nil
}

// writeHTTPToken checks the mode the new file really got before the token goes
// in. On a mount that keeps no modes, the next start would refuse the file.
func writeHTTPToken(f *os.File, token string) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !privateHTTPTokenMode(info.Mode()) {
		return fmt.Errorf("this location does not keep the file private (mode %04o); set GORTEX_DAEMON_HTTP_TOKEN instead (for the installed service, see \"The HTTP token\" in SECURITY.md)", info.Mode().Perm())
	}
	_, err = f.WriteString(token + "\n")
	return err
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
