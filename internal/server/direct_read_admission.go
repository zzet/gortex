package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
)

// DirectReadAdmission admits one direct store read the way the tool surface
// admits a tool call. The read holds release until its response is written,
// so a repository owner transfer drains it before it replaces the corpus.
// pending maps the prefix of each repository whose corpus is being replaced
// to the reason a read of it must wait.
type DirectReadAdmission func(ctx context.Context) (release func(), pending map[string]error, err error)

// SetDirectReadAdmission wires the read admission the direct store endpoints
// take. Nil (or never calling it) admits every read, as before.
func (h *Handler) SetDirectReadAdmission(a DirectReadAdmission) { h.readAdmission = a }

// admitDirectRead holds the read admission for the whole of next. scope names
// the repositories the read covers; a nil scope function, or a nil result,
// means the whole store. With refuse set, a read that covers a pending
// repository gets that repository's reason instead of the store.
func (h *Handler) admitDirectRead(next http.HandlerFunc, scope func(*http.Request) []string, refuse bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.readAdmission == nil {
			next(w, r)
			return
		}
		release, pending, err := h.readAdmission(r.Context())
		if err != nil {
			WriteJSONError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		if release != nil {
			// Deferred, so a panicking handler still releases it.
			defer release()
		}
		if refuse && len(pending) > 0 {
			var prefixes []string
			if scope != nil {
				prefixes = scope(r)
			}
			if reason := pendingRead(pending, prefixes); reason != nil {
				w.Header().Set("Retry-After", "5")
				WriteJSONError(w, http.StatusServiceUnavailable, reason.Error())
				return
			}
		}
		next(w, r)
	}
}

// pendingRead returns the reason a read of prefixes must wait, or nil. An
// empty prefixes list covers every repository.
func pendingRead(pending map[string]error, prefixes []string) error {
	if len(prefixes) == 0 {
		keys := make([]string, 0, len(pending))
		for prefix := range pending {
			keys = append(keys, prefix)
		}
		slices.Sort(keys)
		prefixes = keys
	}
	for _, prefix := range prefixes {
		if reason := pending[prefix]; reason != nil {
			return reason
		}
	}
	return nil
}

// graphReadScope names the repositories a /v1/graph request filters to. An
// invalid filter reads as the whole store; the handler reports the error.
func (h *Handler) graphReadScope(r *http.Request) []string {
	q := r.URL.Query()
	allowed, err := h.resolveRepoFilter(strings.TrimSpace(q.Get("project")), strings.TrimSpace(q.Get("repo")))
	if err != nil || allowed == nil {
		return nil
	}
	prefixes := make([]string, 0, len(allowed))
	for prefix := range allowed {
		prefixes = append(prefixes, prefix)
	}
	slices.Sort(prefixes)
	return prefixes
}
