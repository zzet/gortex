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
		for _, path := range []string{"/debug/pprof/", "/debug/pprof/heap?debug=1", "/debug/pprof/goroutine?debug=1", "/debug/gortex/answer-path"} {
			rec := serve(http.MethodGet, path, browserContext{})
			require.Equal(t, http.StatusOK, rec.Code, path)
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
