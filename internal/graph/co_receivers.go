package graph

import (
	"maps"
	"strings"
)

// CoReceiversMeta lists, on an open member call, the metadata of the other
// calls of the same name on the same line that share its row (#3018). The
// edge key (from, to, kind, file, line) gives `a.size() + b.size()` a single
// open row; each entry is the full Meta of a merged call, so the resolver can
// bind every receiver on its own.
const CoReceiversMeta = "co_receivers"

// CoReceiverSplitMeta marks an open Go member call that shares its line and
// name with a call that bound through its concrete receiver type
// (BoundByReceiverType): the next receiver the resolver splits off a merged
// row, or a call a save or upgrade leaves open beside one whose earlier link
// came back (#3591). In `s.Code() == want.Code()` with `want *status.Status`,
// the name alone must not bind `s.Code()` to the package function
// `status.Code`; a method still may. A call bound by name alone marks
// nothing, so a cross-package guard that reverts it finds the line as before.
// The mark drops once the call binds.
const CoReceiverSplitMeta = "co_receiver_split"

// BoundByReceiverType reports whether e bound through its concrete receiver
// type, the evidence that lets CoReceiverSplitMeta mark the calls beside it.
func BoundByReceiverType(e *Edge) bool {
	if e == nil || IsUnresolvedTarget(e.To) || e.Origin != OriginASTResolved {
		return false
	}
	recv, _ := e.Meta["receiver_type"].(string)
	return recv != ""
}

// CoReceiverSplit reports whether e carries CoReceiverSplitMeta.
func CoReceiverSplit(e *Edge) bool {
	if e == nil {
		return false
	}
	split, _ := e.Meta[CoReceiverSplitMeta].(bool)
	return split
}

// MarkCoReceiverSplit sets CoReceiverSplitMeta on a Go call. The Meta map is
// replaced, not mutated.
func MarkCoReceiverSplit(e *Edge) {
	if e == nil || !strings.HasSuffix(e.FilePath, ".go") || CoReceiverSplit(e) {
		return
	}
	meta := maps.Clone(e.Meta)
	if meta == nil {
		meta = make(map[string]any, 1)
	}
	meta[CoReceiverSplitMeta] = true
	e.Meta = meta
}

// WithoutCoReceiverMeta returns meta without CoReceiversMeta and
// CoReceiverSplitMeta, the keys only an open row needs, and whether it had
// either. The input map is not modified.
func WithoutCoReceiverMeta(meta map[string]any) (map[string]any, bool) {
	_, merged := meta[CoReceiversMeta]
	_, split := meta[CoReceiverSplitMeta]
	if !merged && !split {
		return meta, false
	}
	out := maps.Clone(meta)
	delete(out, CoReceiversMeta)
	delete(out, CoReceiverSplitMeta)
	return out, true
}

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

// DropCoReceiversOnBind drops CoReceiversMeta and CoReceiverSplitMeta from
// every edge in batch that leaves the open form. The resolver splits a merged call as it binds; any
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
		if meta, had := WithoutCoReceiverMeta(e.Meta); had {
			e.Meta = meta
		}
	}
}
