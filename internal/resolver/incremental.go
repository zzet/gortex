package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Incremental single-file resolve: skip re-resolving a file's references that
// were already unresolved before the edit.
//
// On a save the whole file is evicted, re-parsed (every edge unresolved), and
// re-resolved. For a reference-heavy file most of those edges are stdlib /
// external calls (strings.HasPrefix, fmt.Sprintf, …) that never bind to an
// in-repo symbol — yet the resolver re-runs its full candidate fetch + cascade
// on each of them every save. That re-work dominates edit latency.
//
// An edge that was unresolved before the edit and is unchanged will not bind
// now either: it still points at the same stub, and the incoming pass already
// rebinds it if a matching symbol later appears (when that symbol's file is
// indexed). So the single-file path captures those prior-unresolved shapes and
// the forward pass skips them, touching only references the edit actually
// added or changed.

// SetIncrementalSkip installs the prior-unresolved out-edge shapes for the
// file about to be re-resolved (nil to clear afterwards). Only the forward
// pass honours it; the incoming pass still rebinds other files' references to
// this file's symbols. The per-file resolve runs single-goroutine under r.mu,
// so this field needs no extra synchronisation.
func (r *Resolver) SetIncrementalSkip(priorUnresolved []*graph.Edge) {
	r.incrementalTerminals = nil
	if len(priorUnresolved) == 0 {
		r.incrementalSkip = nil
		return
	}
	skip := make(map[string]struct{}, len(priorUnresolved))
	terminalOverflow := false
	for _, e := range priorUnresolved {
		if e != nil {
			// A fresh bare JS call has neither the old pending-binding state
			// nor its reverse module key. Rebuild both, even when the spelling
			// survived the edit (its lexical scope may not have).
			if e.Meta[graph.JSPendingBindingMeta] != nil || e.Meta[graph.JSBindingModuleMeta] != nil || jsCallHasScopeEvidence(e) {
				continue
			}
			// The shape of a require has no module name, so an open one would
			// hold back every other require of the file.
			if e.Kind == graph.EdgeImports && (isNeluaRequire(e) || isLuaRequireEdge(e)) {
				continue
			}
			for _, shape := range r.receiverShapes(e) {
				skip[shape] = struct{}{}
			}
			if !terminalOverflow && edgeTerminalFlag(e) && e.FilePath != "" && e.Line > 0 {
				if r.incrementalTerminals == nil {
					r.incrementalTerminals = make(map[graph.EdgeIdentity]*graph.Edge)
				}
				prior := *e
				prior.Meta = make(map[string]any, len(e.Meta))
				for key, value := range e.Meta {
					prior.Meta[key] = value
				}
				r.incrementalTerminals[graph.EdgeIdentityFor(e)] = &prior
				if len(r.incrementalTerminals) > attributionReindexBatchSize {
					r.incrementalTerminals = nil
					terminalOverflow = true
				}
			}
		}
	}
	r.incrementalSkip = skip
}

// edgeShape canonicalises an edge by its source-side identity — origin symbol,
// kind, receiver type, referenced name — independent of line number and of
// whether the edge is currently resolved. The captured prior edges and the
// freshly re-parsed ones run through the same function, so an unchanged
// reference produces the same key and is recognised as a carry-over. A Go name
// keeps the form it is written in: an open `x.run()` says nothing about `run()`.
//
// A Python self./cls. call (receiver_self) gets its own shape: typed Pass 1
// binds it to the caller's own file while an annotation-typed call with the
// same bare receiver type may stay unresolved, so an unresolved annotated
// call must not make a self call of the same name look like a carry-over.
//
// A Kotlin call of an imported name keeps the import in its shape, and whether it
// stands in a lambda: the import may decide a call outside one and leave the call
// of the same name inside it open.
// A Python call keeps the import it goes through (py_import_path, as the
// saved-binding reuse key does): an open `session.post()` says nothing about
// `post()` imported from requests, or about `requests.post()` (#3045).
func (r *Resolver) edgeShape(e *graph.Edge) string {
	name := graph.UnresolvedName(e.To)
	if !strings.HasSuffix(e.FilePath, ".go") {
		name = identifierFromTarget(name)
	}
	recv := edgeReceiverType(e)
	if self, _ := e.Meta["receiver_self"].(bool); self {
		recv += "\x1fself"
	}
	if graph.CoReceiverSplit(e) {
		// The mark keeps the call off package functions: a call that lost
		// it (its line lost the call bound beside it) is tried again.
		recv += "\x1fsplit"
	}
	if path, _ := e.Meta["kotlin_import"].(string); path != "" {
		recv += "\x1f" + path
		if e.Meta["kotlin_lambda"] == true {
			recv += "\x1flambda"
		}
	}
	if e.Kind == graph.EdgeMemberOf {
		// The file may take the name from another place now.
		path, _ := e.Meta["rust_path"].(string)
		imports, _ := e.Meta["swift_imports"].(string)
		recv += "\x1f" + path + "\x1f" + imports
	}
	if imp, _ := e.Meta["py_import_path"].(string); imp != "" {
		recv += "\x1fpy:" + imp
		if attr, _ := e.Meta["py_import_attr"].(bool); attr {
			recv += "\x1fattr"
		}
	}
	if module, _ := e.Meta[graph.LuaModuleMeta].(string); module != "" {
		recv += "\x1flua:" + module
	}
	return e.From + "\x1f" + string(e.Kind) + "\x1f" + recv + "\x1f" + name
}

// incrementalSkipped reports whether an unresolved edge should be left for the
// incoming pass instead of re-running the forward cascade on it.
func (r *Resolver) incrementalSkipped(e *graph.Edge) bool {
	if r.incrementalSkip == nil || e == nil || jsCallHasScopeEvidence(e) {
		return false
	}
	// A merged call is a carry-over only if every receiver on it was open.
	for _, shape := range r.receiverShapes(e) {
		if _, ok := r.incrementalSkip[shape]; !ok {
			return false
		}
	}
	return true
}
