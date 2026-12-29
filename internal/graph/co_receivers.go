package graph

// CoReceiversMeta lists, on an open member call, the metadata of the other
// calls of the same name on the same line that share its row (#3018). The
// edge key (from, to, kind, file, line) gives `a.size() + b.size()` a single
// open row; each entry is the full Meta of a merged call, so the resolver can
// bind every receiver on its own.
const CoReceiversMeta = "co_receivers"

// CoReceivers returns the merged calls' metadata on e, or nil. A list read
// back through a generic decoder arrives as []any and is accepted too.
func CoReceivers(e *Edge) []map[string]any {
	if e == nil {
		return nil
	}
	switch v := e.Meta[CoReceiversMeta].(type) {
	case []map[string]any:
		return v
	case []any:
		out := make([]map[string]any, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

// DropCoReceiversOnBind drops CoReceiversMeta from every edge in batch that
// leaves the open form. The resolver splits a merged call as it binds; any
// other pass that binds the row (a type engine, a framework pass, an
// override fan-out) keeps the one receiver it bound, as on a line with one
// call, and the list must not come back with a later restub. Every store
// calls it before a reindex, so no pass has to. The Meta map is replaced,
// not mutated.
func DropCoReceiversOnBind(batch []EdgeReindex) {
	for _, r := range batch {
		e := r.Edge
		if e == nil || !IsUnresolvedTarget(r.OldTo) || IsUnresolvedTarget(e.To) {
			continue
		}
		if _, ok := e.Meta[CoReceiversMeta]; !ok {
			continue
		}
		meta := make(map[string]any, len(e.Meta)-1)
		for k, v := range e.Meta {
			if k != CoReceiversMeta {
				meta[k] = v
			}
		}
		e.Meta = meta
	}
}
