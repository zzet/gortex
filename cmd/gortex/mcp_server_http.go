package main

import (
	"net/http"

	"github.com/zzet/gortex/internal/server"
)

// composeMCPServerHandler protects the optional mcp --server REST listener.
// Require authentication even on loopback. Keep the Origin and Host guard
// outermost, with CORS preflight handled before authentication.
func composeMCPServerHandler(api http.Handler, token, corsOrigin string, allowedHosts []string) http.Handler {
	h := server.RequireAuthFunc(api, staticToken(token))
	if corsOrigin != "" {
		h = server.WithCORS(h, server.CORSOptions{AllowOrigins: []string{corsOrigin}})
	}
	return localHTTPGuard(h, []string{corsOrigin}, staticToken(token), allowedHosts)
}
