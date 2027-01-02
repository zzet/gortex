package graph

import (
	"maps"
	"strings"
)

// FormerTargetMeta is the key of the link that an edge remembers for later saves. It is
// a note of the passes over the graph and nothing that a reader of the edge is told.
const FormerTargetMeta = "former_target"

// TakenFromMeta is the key of the method that a call was linked to until a save
// added another one of the name, which the call may mean instead.
const TakenFromMeta = "taken_from"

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
//
// The restub keys end with that pass. Who finds them takes the edge for one that no pass
// has decided: a mutation receipt leaves its file out of the files to resolve, and the
// next restore would hand an old tier to a link made since. FormerTargetMeta, which may
// stay for longer, says nothing about the present state of the edge, and only a pass
// that links an open edge reads it (FormerTargets).
const (
	metaRestubPrevTo     = "restub_prev_to"
	metaRestubPrevOrigin = "restub_prev_origin"
	metaRestubPrevTier   = "restub_prev_tier"
	metaRestubPrevConf   = "restub_prev_conf"
	metaRestubOthers     = "restub_others"
	metaRestubWaits      = "restub_waits"
	metaRestubMark       = "restub_mark"
	metaParkedPrevTo     = "parked_prev_to"
	metaRecordedOnObject = "recorded_on_object"
)

// RecordObjectCallForm marks the edges whose parsed target is `*.name`, a call
// or access on an object. Only the indexer's restubStubForEdge reads the mark.
// Edges stored before it existed have none until their file is parsed again.
func RecordObjectCallForm(edges []*Edge) {
	for _, e := range edges {
		if e == nil || !strings.HasPrefix(UnresolvedName(e.To), "*.") {
			continue
		}
		meta := maps.Clone(e.Meta)
		if meta == nil {
			meta = map[string]any{}
		}
		meta[metaRecordedOnObject] = true
		e.Meta = meta
	}
}

// RecordedOnObject reports whether RecordObjectCallForm marked e.
func RecordedOnObject(e *Edge) bool {
	if e == nil || e.Meta == nil {
		return false
	}
	recorded, _ := e.Meta[metaRecordedOnObject].(bool)
	return recorded
}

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
	e.Meta[metaRestubPrevTo] = e.To
	e.Meta[metaRestubPrevOrigin] = e.Origin
	e.Meta[metaRestubPrevTier] = e.Tier
	e.Meta[metaRestubPrevConf] = e.Confidence
	delete(e.Meta, metaRestubMark)
	if e.Meta["resolution"] == ResolutionFirstOverload {
		delete(e.Meta, "resolution") // whether there are several methods is seen when it is linked again
	}
	e.Origin, e.Tier, e.Confidence = "", "", 0
}

// MarkRestub notes on a parked e a checksum of what its target was like, which goes away
// with this save. With the note, e remembers the link after the pass that looks at it
// next, whether that leaves it open or links it elsewhere: until the target is back, a
// later save parks it again, or its own file is read again.
//
// file is that of the target that goes now. A link that e had before that one stays in
// its memory only if it led to the same file: a type gets back the name that it had. No
// import tells the two apart then. Between files it does, or a rule for names.
func MarkRestub(e *Edge, mark, file string) {
	if !HasRestubProvenance(e) {
		return
	}
	if older := FormerTargets(e); len(older) > 0 && !strings.HasPrefix(older[0].ID, file+"::") {
		delete(e.Meta, FormerTargetMeta)
	}
	if mark != "" {
		e.Meta[metaRestubMark] = mark
	}
}

// FormerTarget is a link that an edge had until a save took its target away.
type FormerTarget struct {
	ID, Mark, Origin, Tier string
	Confidence             float64
	Waits                  bool   // see ConfineRestub
	Others                 string // see ConfineRestub
}

// FormerTargets returns the links that e remembers, the latest first: the one that a
// save has just taken from it, and one from before.
func FormerTargets(e *Edge) []FormerTarget {
	if e == nil || e.Meta == nil {
		return nil
	}
	var links []FormerTarget
	if link := stashedLink(e); link.Mark != "" {
		links = append(links, link)
	}
	if kept, ok := e.Meta[FormerTargetMeta].(map[string]any); ok {
		link := FormerTarget{Waits: kept["waits"] == true}
		link.Others, _ = kept["others"].(string)
		link.ID, _ = kept["to"].(string)
		link.Mark, _ = kept["mark"].(string)
		link.Origin, _ = kept["origin"].(string)
		link.Tier, _ = kept["tier"].(string)
		link.Confidence, _ = kept["confidence"].(float64)
		links = append(links, link)
	}
	return links
}

// stashedLink returns the link that a save has just taken from e, with a mark or without.
func stashedLink(e *Edge) FormerTarget {
	link := FormerTarget{Waits: e.Meta[metaRestubWaits] == true}
	link.Others, _ = e.Meta[metaRestubOthers].(string)
	link.ID, _ = e.Meta[metaRestubPrevTo].(string)
	link.Mark, _ = e.Meta[metaRestubMark].(string)
	link.Origin, _ = e.Meta[metaRestubPrevOrigin].(string)
	link.Tier, _ = e.Meta[metaRestubPrevTier].(string)
	link.Confidence, _ = e.Meta[metaRestubPrevConf].(float64)
	return link
}

// LastLink returns the last link that e had, if it remembers one: from before the save
// that parked e, or an earlier one that has left it open.
func LastLink(e *Edge) FormerTarget {
	if HasRestubProvenance(e) {
		return stashedLink(e)
	}
	if links := FormerTargets(e); len(links) > 0 {
		return links[0]
	}
	return FormerTarget{}
}

// RegainTarget gives e a link back that it remembers, as it was, and drops the memory,
// also of another link that a guard has refused in the meantime.
func RegainTarget(e *Edge, link FormerTarget) {
	e.To, e.Origin, e.Tier, e.Confidence = link.ID, link.Origin, link.Tier, link.Confidence
	dropRestubStash(e)
	delete(e.Meta, FormerTargetMeta)
	delete(e.Meta, "guard_reverted")
}

// dropRestubStash ends the save that parked e. If its target is gone, e remembers it
// under FormerTargetMeta from now on.
func dropRestubStash(e *Edge) {
	if mark, _ := e.Meta[metaRestubMark].(string); mark != "" {
		if link := FormerTargets(e)[0]; link.ID != e.To {
			e.Meta[FormerTargetMeta] = map[string]any{"to": link.ID, "mark": link.Mark, "origin": link.Origin,
				"tier": link.Tier, "confidence": link.Confidence, "waits": link.Waits, "others": link.Others}
		}
	}
	delete(e.Meta, metaRestubPrevTo)
	delete(e.Meta, metaRestubPrevOrigin)
	delete(e.Meta, metaRestubPrevTier)
	delete(e.Meta, metaRestubPrevConf)
	delete(e.Meta, metaRestubOthers)
	delete(e.Meta, metaRestubWaits)
	delete(e.Meta, metaRestubMark)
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
		// The link is as it was unless this pass has a stronger proof for it. A guess that
		// is found again is no new evidence: it keeps its origin, also an empty one, and
		// its confidence. Readers tell an empty origin from OriginTextMatched, although
		// both have the same rank here.
		stashed := EffectiveOriginFor(e.Kind, prevOrigin, prevConf, e.Meta)
		if OriginRank(stashed) >= OriginRank(e.EffectiveOrigin()) {
			e.Origin = prevOrigin
			e.Tier = prevTier
			e.Confidence = prevConf
			restored = true
		}
	}
	dropRestubStash(e)
	return restored
}

// RestubStashMetaKey is the Meta key that every edge with a restub stash has, for
// a store that finds those edges without decoding the others.
const RestubStashMetaKey = metaRestubPrevTo

// FollowLastTarget gives e the provenance that its last link had when the resolver knows
// that e.To is that same declaration, wherever it is now, and drops the memory. A
// language server has confirmed the old place only.
func FollowLastTarget(e *Edge) {
	link := LastLink(e)
	if link.ID == "" {
		return
	}
	if link.ID != e.To && OriginRank(link.Origin) > OriginRank(OriginASTResolved) {
		link.Origin, link.Tier = OriginASTResolved, ""
	}
	link.ID = e.To
	RegainTarget(e, link)
}

// ConfineRestub notes on a parked e that no rule for names may link it, because its
// target is away and only looks like others of the name. others are the files that have
// those, one per line: e may follow its target into another file, but into none of them.
// The note goes with the memory.
func ConfineRestub(e *Edge, others string) {
	if HasRestubProvenance(e) {
		e.Meta[metaRestubWaits] = true
		if others != "" {
			e.Meta[metaRestubOthers] = others
		}
	}
}

// RestubConfined reports whether ConfineRestub, in this save or an earlier one, has
// noted files on e that it may not go to.
func RestubConfined(e *Edge) bool {
	return LastLink(e).Others != ""
}

// RestubWaits reports whether ConfineRestub, in this save or an earlier one, has noted
// anything on e: its name alone says nothing.
func RestubWaits(e *Edge) bool {
	return LastLink(e).Waits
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
	for _, key := range []string{
		ReplacedTargetMeta, metaReplacedStub, metaReplacedCrossRepo, metaReplacedLabel,
		metaRestubPrevTo, metaRestubPrevOrigin, metaRestubPrevTier, metaRestubPrevConf,
		metaRestubOthers, metaRestubWaits, metaRestubMark, FormerTargetMeta,
	} {
		delete(e.Meta, key)
	}
	if len(e.Meta) == 0 {
		e.Meta = nil
	}
}
