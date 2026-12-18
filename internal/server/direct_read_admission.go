package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graphview"
)

type admittedReadPrefixesKey struct{}

func admittedReadPrefixesFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	prefixes, _ := ctx.Value(admittedReadPrefixesKey{}).([]string)
	return prefixes
}

// DirectReadAdmission admits one direct store read the way the tool surface
// admits a tool call. The read holds release until its response is written,
// so a repository owner transfer drains it before it replaces the corpus.
// pending maps the prefix of each repository whose corpus is being replaced
// to the reason a read of it must wait.
type DirectReadAdmission func(ctx context.Context) (release func(), pending map[string]error, err error)

// SetDirectReadAdmission wires the read admission the direct store endpoints
// take. Nil (or never calling it) admits every read, as before.
func (h *Handler) SetDirectReadAdmission(a DirectReadAdmission) { h.readAdmission = a }

// admitDirectRead holds the read admission while next reads the store. scope
// names the repositories the read covers; a nil scope function, or a nil
// result, means the whole store. With refuse set, a read that covers a pending
// repository gets that repository's reason instead of the store. Without it
// (liveness), a failed admission still serves the read.
//
// The admission ends at the first body write: every wrapped handler finishes
// its store reads before it writes, and WriteJSON encodes the whole value
// before its single Write. A client that stops reading therefore cannot hold
// a repository owner transfer behind a stalled response.
func (h *Handler) admitDirectRead(next http.HandlerFunc, scope func(*http.Request) []string, refuse bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.readAdmission == nil {
			next(w, r)
			return
		}
		var admittedPrefixes []string
		admitCtx := graphview.WithAdmittedRepoPrefixesSink(r.Context(), func(prefixes []string) {
			admittedPrefixes = prefixes
		})
		release, pending, err := h.readAdmission(admitCtx)
		if err != nil {
			if !refuse {
				next(w, r)
				return
			}
			WriteJSONError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		if release == nil {
			release = func() {}
		}
		aw := &admittedResponseWriter{ResponseWriter: w, release: release}
		// Deferred as well, so a panicking handler or one that never writes a body still releases it.
		defer aw.end()
		if refuse && len(pending) > 0 {
			var prefixes []string
			if scope != nil {
				prefixes = scope(r)
			}
			if reason := pendingRead(pending, prefixes); reason != nil {
				aw.end()
				w.Header().Set("Retry-After", "5")
				WriteJSONError(w, http.StatusServiceUnavailable, reason.Error())
				return
			}
		}
		if len(admittedPrefixes) > 0 {
			r = r.WithContext(context.WithValue(r.Context(), admittedReadPrefixesKey{}, admittedPrefixes))
		}
		next(aw, r)
	}
}

// admittedResponseWriter releases the read admission once, before the first
// body write or flush reaches the client. WriteHeader does not release it: the
// status goes out before WriteJSON encodes the payload, and the encoder may
// still read store-owned values.
type admittedResponseWriter struct {
	http.ResponseWriter
	once    sync.Once
	release func()
}

func (w *admittedResponseWriter) end() { w.once.Do(w.release) }

func (w *admittedResponseWriter) Write(b []byte) (int, error) {
	w.end()
	return w.ResponseWriter.Write(b)
}

func (w *admittedResponseWriter) Flush() {
	w.end()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *admittedResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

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
