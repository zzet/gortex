package graph

import "maps"

// Restub provenance handoff.
//
// When a file is re-parsed, its symbols are evicted and every incoming
// reference edge is restubbed to an `unresolved::<name>` target so the
// incoming-resolve pass can rebind it once the symbols come back. The edge
// keeps its identity, but its resolved provenance (origin / tier / confidence)
// is now a lie: it points at an unresolved stub. Two failure modes follow if
// the provenance is left untouched — a genuinely deleted definition leaves a
// stub advertising a compiler-grade tier, and a rebind to a *different* target
// inherits the old tier it never earned.
//
// StashRestubProvenance clears the live provenance and records it in the edge's
// Meta; RestoreRestubProvenance re-applies it only when the stub rebinds to the
// exact same target (an idempotent re-parse: unchanged binding, unchanged
// tier), and always drops the transient keys. The restub pass (indexer) and the
// incoming-resolve pass (resolver) live in different packages, so this handoff
// rides the edge Meta between them.
const (
	metaRestubPrevTo     = "restub_prev_to"
	metaRestubPrevOrigin = "restub_prev_origin"
	metaRestubPrevTier   = "restub_prev_tier"
	metaRestubPrevConf   = "restub_prev_conf"
	metaParkedPrevTo     = "parked_prev_to"
	metaLostTarget       = "lost_target"
	metaLostOrigin       = "lost_target_origin"
	metaLostTier         = "lost_target_tier"
	metaLostConf         = "lost_target_conf"
)

// StashRestubProvenance records e's current target + resolved provenance in its
// Meta and clears the live provenance, so a restubbed edge no longer advertises
// the resolved tier it held while bound. Call it just before rewriting e.To to
// the unresolved stub. No-op on a nil edge.
func StashRestubProvenance(e *Edge) {
	if e == nil {
		return
	}
	if e.Meta == nil {
		e.Meta = map[string]any{}
	}
	ClearLostTarget(e)
	e.Meta[metaRestubPrevTo] = e.To
	e.Meta[metaRestubPrevOrigin] = e.Origin
	e.Meta[metaRestubPrevTier] = e.Tier
	e.Meta[metaRestubPrevConf] = e.Confidence
	e.Origin, e.Tier, e.Confidence = "", "", 0
}

// RestoreRestubProvenance re-applies stashed provenance to e when e is now
// resolved to the SAME target it had before the restub — the binding is
// unchanged, so its verified tier is too — and always drops the transient stash
// keys (whether or not it restored). A rebind to a different target, or a stub
// that never rebound, keeps the honest fresh tier the resolver assigned (or
// none). No-op when there is nothing stashed.
//
// Returns true when it actually re-applied the stashed provenance — the caller
// uses that to persist the in-place mutation, since a disk backend hands out
// freshly-decoded edge pointers whose changes are lost unless written back.
func RestoreRestubProvenance(e *Edge) bool {
	if e == nil || e.Meta == nil {
		return false
	}
	prevTo, ok := e.Meta[metaRestubPrevTo]
	if !ok {
		return false
	}
	restored := false
	if to, isStr := prevTo.(string); isStr && to == e.To && !IsUnresolvedTarget(e.To) {
		prevOrigin, _ := e.Meta[metaRestubPrevOrigin].(string)
		prevTier, _ := e.Meta[metaRestubPrevTier].(string)
		prevConf, _ := e.Meta[metaRestubPrevConf].(float64)
		restored = restoreProvenance(e, prevOrigin, prevTier, prevConf)
	}
	delete(e.Meta, metaRestubPrevTo)
	delete(e.Meta, metaRestubPrevOrigin)
	delete(e.Meta, metaRestubPrevTier)
	delete(e.Meta, metaRestubPrevConf)
	return restored
}

// restoreProvenance gives e, bound to the target it held before, the provenance
// it had there. It does so only when that is at least as strong as the fresh
// tier the resolver assigned. An idempotent rebind keeps a stashed
// compiler-grade tier over a fresh heuristic one, while a fresh proof is never
// discarded in favor of weaker stashed text evidence.
func restoreProvenance(e *Edge, origin, tier string, conf float64) bool {
	prevRank := OriginRank(EffectiveOriginFor(e.Kind, origin, conf, e.Meta))
	curRank := OriginRank(e.EffectiveOrigin())
	if prevRank < curRank || prevRank == curRank &&
		(conf < e.Confidence || conf == e.Confidence && origin == "" && e.Origin != "") {
		return false
	}
	e.Origin, e.Tier, e.Confidence = origin, tier, conf
	return true
}

// LostTarget is the target of a reference whose declaration disappeared, and the
// provenance the link had. The reference stays unresolved with this note, so
// that it can be recognised when the declaration comes back in a later save:
// undoing an edit, or switching to a branch without it and back. Unlike the
// restub stash it does not mean that resolution still has to process the edge.
type LostTarget struct {
	ID, Origin, Tier string
	Confidence       float64
}

// NoteLostTarget turns e's restub stash into a LostTarget. Call it when
// resolution processed e and found nothing. No-op without a stash.
func NoteLostTarget(e *Edge) {
	if !HasRestubProvenance(e) {
		return
	}
	for from, to := range map[string]string{
		metaRestubPrevTo: metaLostTarget, metaRestubPrevOrigin: metaLostOrigin,
		metaRestubPrevTier: metaLostTier, metaRestubPrevConf: metaLostConf,
	} {
		if v := e.Meta[from]; v != nil && v != "" && v != 0.0 {
			e.Meta[to] = v
		}
		delete(e.Meta, from)
	}
}

// LostTargetOf returns the note NoteLostTarget left on e, or a zero value.
func LostTargetOf(e *Edge) (lost LostTarget) {
	if e == nil {
		return lost
	}
	lost.ID, _ = e.Meta[metaLostTarget].(string)
	lost.Origin, _ = e.Meta[metaLostOrigin].(string)
	lost.Tier, _ = e.Meta[metaLostTier].(string)
	lost.Confidence, _ = e.Meta[metaLostConf].(float64)
	return lost
}

// Returned reports whether e is bound to the lost target again. It then has the
// provenance back that it had there, unless the new one is stronger.
func (lost LostTarget) Returned(e *Edge) bool {
	if lost.ID == "" || e.To != lost.ID {
		return false
	}
	restoreProvenance(e, lost.Origin, lost.Tier, lost.Confidence)
	return true
}

// ClearLostTarget drops the note from an edge that is bound again.
func ClearLostTarget(e *Edge) {
	if e == nil {
		return
	}
	for _, key := range []string{metaLostTarget, metaLostOrigin, metaLostTier, metaLostConf} {
		delete(e.Meta, key)
	}
}

// HasRestubProvenance reports whether e still carries the restub stash — the
// mark that this unresolved write is a surviving edge parked by the re-parse
// flow, not a genuinely new unresolved reference. Receipt recorders use it to
// keep the surviving source's file out of the forward resolution frontier:
// only the incoming/name frontier restores the stash, and a forward re-resolve
// would bind the stub with a fresh tier and silently drop the stashed one.
func HasRestubProvenance(e *Edge) bool {
	if e == nil || e.Meta == nil {
		return false
	}
	_, ok := e.Meta[metaRestubPrevTo]
	return ok
}

// RestubPrevTo returns the target e held before a restub parked it, while
// resolution has not processed e yet, or "".
func RestubPrevTo(e *Edge) string {
	if e == nil || e.Meta == nil {
		return ""
	}
	if prev, _ := e.Meta[metaRestubPrevTo].(string); prev != "" {
		return prev
	}
	prev, _ := e.Meta[metaParkedPrevTo].(string)
	return prev
}

// RecordParkedPrevTo records e's current target as the one it held before a
// re-index parks it on its caller's own spelling, a JS/TS exact call. Unlike
// StashRestubProvenance it keeps no provenance to restore and does not mark
// e as rebound by the incoming pass. Resolution drops the record
// (ClearParkedPrevTo) when it processes e, on whichever path binds it. Call
// it just before rewriting e.To. No-op on a nil edge.
func RecordParkedPrevTo(e *Edge) {
	if e == nil {
		return
	}
	if e.Meta == nil {
		e.Meta = map[string]any{}
	}
	e.Meta[metaParkedPrevTo] = e.To
}

// ClearParkedPrevTo drops the record RecordParkedPrevTo left on e.
func ClearParkedPrevTo(e *Edge) {
	if e != nil && e.Meta != nil {
		delete(e.Meta, metaParkedPrevTo)
	}
}

// ReplacedTargetMeta marks an edge parked because the whole repository of its
// target was replaced or removed. The value is that target's ID.
const ReplacedTargetMeta = "replaced_target"

const (
	metaReplacedStub      = "replaced_stub"
	metaReplacedCrossRepo = "replaced_cross_repo"
	metaReplacedLabel     = "replaced_conf_label"
)

// ParkReplacedTarget parks e, a link another repository keeps into the one
// being replaced. Nobody reads e's own file again, so e carries what puts it
// back as it was. The unresolved spelling is the target's full ID: two links
// of one line to equally named targets stay two. byName is the unresolved
// target e gets if its own does not come back; "" keeps the parked one.
func ParkReplacedTarget(e *Edge, byName string) {
	target := e.To
	StashRestubProvenance(e)
	e.Meta[ReplacedTargetMeta] = target
	if byName != "" {
		e.Meta[metaReplacedStub] = byName
	}
	if e.CrossRepo {
		e.Meta[metaReplacedCrossRepo] = true
	}
	if e.ConfidenceLabel != "" {
		e.Meta[metaReplacedLabel] = e.ConfidenceLabel
	}
	e.To, e.CrossRepo, e.ConfidenceLabel = UnresolvedMarker+target, false, ""
}

// ReplacedTarget returns the target e held before ParkReplacedTarget and its
// unresolved spelling by name, or "" for an edge that is not parked so.
func ReplacedTarget(e *Edge) (target, byName string) {
	if e == nil || e.Meta == nil {
		return "", ""
	}
	target, _ = e.Meta[ReplacedTargetMeta].(string)
	byName, _ = e.Meta[metaReplacedStub].(string)
	return target, byName
}

// RebindReplacedTarget puts a parked e back on the target it held. The caller
// has checked that the target exists again.
func RebindReplacedTarget(e *Edge) {
	target, _ := ReplacedTarget(e)
	if target == "" {
		return
	}
	crossRepo, _ := e.Meta[metaReplacedCrossRepo].(bool)
	label, _ := e.Meta[metaReplacedLabel].(string)
	e.To = target
	// Nothing has judged e since: it gets back exactly what it had.
	e.Origin, _ = e.Meta[metaRestubPrevOrigin].(string)
	e.Tier, _ = e.Meta[metaRestubPrevTier].(string)
	e.Confidence, _ = e.Meta[metaRestubPrevConf].(float64)
	ClearReplacedTarget(e)
	e.CrossRepo, e.ConfidenceLabel = crossRepo, label
}

// ClearReplacedTarget drops the mark from an edge bound to a target.
func ClearReplacedTarget(e *Edge) {
	if e == nil || e.Meta == nil {
		return
	}
	e.Meta = maps.Clone(e.Meta)
	ClearLostTarget(e)
	for _, key := range []string{
		ReplacedTargetMeta, metaReplacedStub, metaReplacedCrossRepo, metaReplacedLabel,
		metaRestubPrevTo, metaRestubPrevOrigin, metaRestubPrevTier, metaRestubPrevConf,
	} {
		delete(e.Meta, key)
	}
	if len(e.Meta) == 0 {
		e.Meta = nil
	}
}
