package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
)

// The bundled UI is trusted code, served from the same origin as the daemon's
// tools. Restrict its built-in host to tokenless loopback; a remote deployment
// must use its own authenticated web gateway.
type daemonWebUI struct {
	files fs.FS
	root  *os.Root // non-nil only for --web-dir
}

// Populated only by builds tagged with gortex_web.
var embeddedDaemonWeb fs.FS

func daemonWebAllowed(addr, token string) bool {
	return addr != "" && isLocalhostBind(addr) && token == ""
}

func bundledDaemonWebUI(addr, token string) http.Handler {
	if embeddedDaemonWeb == nil || !daemonWebAllowed(addr, token) {
		return nil
	}
	return &daemonWebUI{files: embeddedDaemonWeb}
}

func openDaemonWebUI(dir, addr, token string) (*daemonWebUI, error) {
	if !daemonWebAllowed(addr, token) {
		return nil, errors.New("--web-dir requires a tokenless loopback HTTP address")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open web UI: %w", err)
	}
	index, err := root.Stat("index.html")
	if err != nil || !index.Mode().IsRegular() {
		_ = root.Close()
		return nil, fmt.Errorf("web UI directory %q needs a regular index.html", dir)
	}
	return &daemonWebUI{files: root.FS(), root: root}, nil
}

// Keep MCP and health routing on the existing handler. The web host can
// coexist with the unchanged /v1 mux and its existing guards.
func daemonWebRoutes(stream, web http.Handler) http.Handler {
	web = loopbackOnlyHostGuard(web)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" || r.URL.Path == "/healthz" ||
			(r.Method != http.MethodGet && r.Method != http.MethodHead) {
			stream.ServeHTTP(w, r)
			return
		}
		// Stricter than the generic HTTP listener: never serve these trusted
		// pages on an alias allowed for another client or on a rebound domain.
		web.ServeHTTP(w, r)
	})
}

func (web *daemonWebUI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if name == "" {
		name = "index.html"
	}
	if !fs.ValidPath(name) || strings.Contains(name, "\\") {
		http.NotFound(w, r)
		return
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			http.NotFound(w, r)
			return
		}
	}
	// Next's static export writes graph.html for /graph. Explicit file
	// requests include React's navigation payloads and hashed assets.
	for _, candidate := range [2]string{name, name + ".html"} {
		f, err := web.files.Open(candidate)
		if err != nil {
			continue
		}
		info, err := f.Stat()
		rs, seekable := f.(io.ReadSeeker)
		if err != nil || !info.Mode().IsRegular() || !seekable {
			_ = f.Close()
			continue
		}
		defer f.Close()
		if strings.HasPrefix(candidate, "_next/static/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		http.ServeContent(w, r, candidate, info.ModTime(), rs)
		return
	}
	http.NotFound(w, r)
}
