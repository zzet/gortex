package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/search"
)

// The opt-in pprof listener is a loopback HTTP surface like the others: a
// page the user opens must not read it (argv, heap, goroutine stacks) or
// change process state through it.
func TestPProfHandlerRefusesBrowsers(t *testing.T) {
	h := newPProfHandler()
	serve := func(method, path string, bc browserContext) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		bc.apply(req)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	t.Run("profiles are served to local clients", func(t *testing.T) {
		for _, bc := range []browserContext{
			{name: "127.0.0.1"},
			{name: "localhost", host: "localhost:6060"},
			{name: "localhost trailing dot", host: "localhost.:6060"},
			{name: "ipv6 loopback", host: "[::1]:6060"},
			{name: "no Host", host: hostAbsent},
			{name: "typed URL", fetchSite: "none", fetchMode: "navigate", fetchDest: "document"},
		} {
			for _, path := range []string{"/debug/pprof/", "/debug/pprof/heap?debug=1", "/debug/pprof/goroutine?debug=1", "/debug/gortex/answer-path"} {
				rec := serve(http.MethodGet, path, bc)
				require.Equal(t, http.StatusOK, rec.Code, "%s %s", bc.name, path)
			}
		}
	})

	// The listener is loopback-only and has no token, so the Docker aliases
	// the tool listeners accept are not accepted here, and a link from
	// another site must not start a CPU profile or trace.
	t.Run("loopback hosts only, and no cross-site navigation", func(t *testing.T) {
		for _, bc := range []browserContext{
			{name: "docker host", host: "host.docker.internal:6060"},
			{name: "docker gateway", host: "gateway.docker.internal:6060"},
			{name: "followed link", fetchSite: "cross-site", fetchMode: "navigate", fetchDest: "document"},
		} {
			for _, path := range []string{"/debug/pprof/profile?seconds=1", "/debug/pprof/trace?seconds=1", "/debug/pprof/heap?debug=1"} {
				rec := serve(http.MethodGet, path, bc)
				require.Equal(t, http.StatusForbidden, rec.Code, "%s %s", bc.name, path)
			}
		}
	})

	t.Run("argv is not served", func(t *testing.T) {
		rec := serve(http.MethodGet, "/debug/pprof/cmdline", browserContext{})
		require.NotEqual(t, http.StatusOK, rec.Code)
		require.NotContains(t, rec.Body.String(), os.Args[0])
	})

	t.Run("browser contexts are refused", func(t *testing.T) {
		for _, bc := range blockedBrowserContexts {
			for _, path := range []string{"/debug/pprof/heap?debug=1", "/debug/pprof/goroutine?debug=2", "/debug/gortex/answer-path"} {
				rec := serve(http.MethodGet, path, bc)
				require.Equal(t, http.StatusForbidden, rec.Code, "%s %s", bc.name, path)
			}
		}
	})

	t.Run("view_match switches only on POST", func(t *testing.T) {
		before := search.CurrentFTSViewMatchMode()
		t.Cleanup(func() { search.SetFTSViewMatchMode(before) })
		target := search.FTSViewMatchOff
		if before == search.FTSViewMatchOff {
			target = search.FTSViewMatchOn
		}
		name := map[search.FTSViewMatchMode]string{search.FTSViewMatchOff: "off", search.FTSViewMatchOn: "on"}[target]

		rec := serve(http.MethodGet, "/debug/gortex/answer-path?view_match="+name, browserContext{})
		require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
		require.Equal(t, before, search.CurrentFTSViewMatchMode(), "a GET must not switch the mode")

		rec = serve(http.MethodPost, "/debug/gortex/answer-path?view_match="+name, browserContext{name: "cross-site", fetchSite: "cross-site"})
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.Equal(t, before, search.CurrentFTSViewMatchMode())

		rec = serve(http.MethodPost, "/debug/gortex/answer-path?view_match="+name, browserContext{})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.True(t, strings.Contains(rec.Body.String(), "fts_view_match_mode"))
		require.Equal(t, target, search.CurrentFTSViewMatchMode())
	})
}
