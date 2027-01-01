package indexer

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// mergeOpenMemberCalls folds the still-open member calls of one file's
// extraction that share an edge key into one edge, recording the others'
// metadata under graph.CoReceiversMeta (#3018). It runs as the last step
// before a file's edges are added, after any reuse of earlier links, so a
// call that got its own link back is no longer open and keeps its own row.
// The full index and every save run it, so both store the same rows.
//
// The survivor is the call a graph without the merge keeps
// (openMemberSurvivor); calls whose metadata equals the survivor's add
// nothing. Only calls are merged: a
// bare-name reference carries binding evidence that must not be mixed. The
// input slice is not modified; the survivor's Meta is replaced, not mutated.
func mergeOpenMemberCalls(edges []*graph.Edge) []*graph.Edge {
	return mergeOpenMemberCallsAfter(edges, nil)
}

// mergeOpenMemberCallsAfter is mergeOpenMemberCalls where the groups in
// split already had some calls bind. There the row goes to the call a fresh
// index leaves open: the group's survivor if it is still open (split holds
// it), otherwise the first call in source order, as the resolver's split
// hands the open slot to the next receiver in the list, not to the next
// typed one.
func mergeOpenMemberCallsAfter(edges []*graph.Edge, split map[openMemberKey]*graph.Edge) []*graph.Edge {
	var drop map[int]struct{}
	for key, members := range openMemberCallGroups(edges) {
		if len(members) < 2 {
			continue
		}
		group := make([]*graph.Edge, len(members))
		for j, i := range members {
			group[j] = edges[i]
		}
		survivor := members[openMemberSurvivor(group)]
		if keep, done := split[key]; done {
			survivor = members[0]
			for _, i := range members {
				if edges[i] == keep {
					survivor = i
				}
			}
		}
		keep := edges[survivor]
		if meta, merged := mergedOpenMemberMeta(keep, group); merged {
			keep.Meta = meta
		}
		for _, i := range members {
			if i == survivor {
				continue
			}
			if drop == nil {
				drop = make(map[int]struct{})
			}
			drop[i] = struct{}{}
		}
	}
	if len(drop) == 0 {
		return edges
	}
	// A new slice: callers may still hold the input.
	out := make([]*graph.Edge, 0, len(edges)-len(drop))
	for i, e := range edges {
		if _, dropped := drop[i]; !dropped {
			out = append(out, e)
		}
	}
	return out
}

// reuseThenMergeOpenMemberCalls gives a save's references their earlier
// links back (apply, which returns how many it bound) and then merges the
// member calls still open. Open member calls that share a key get their links
// back only in the order a fresh index binds them (reusedInBindOrder). A call
// reused out of that order could hold the row another binds to later
// (`a.Size() + b.Size()` with both on one method), while a fresh index gives
// that row to the call that binds first. A call whose own receiver found its
// resolved link may still take it out of order (claimsItsOwnLink). Other such
// groups are left out of apply and merged, as is a row that already carries
// the others' metadata. In a
// group that got some links back, the first call still open in source order
// keeps the row, as after the resolver's split.
func reuseThenMergeOpenMemberCalls(edges []*graph.Edge, priorOpen []*graph.Edge, apply func([]*graph.Edge) int) ([]*graph.Edge, int) {
	var held map[int]struct{}
	groups := openMemberCallGroups(edges)
	openBefore := openBeforeSave(priorOpen)
	if len(groups) > 0 {
		var trial []*graph.Edge
		var trialGroups [][]int // indexes into edges, in trial order
		for _, members := range groups {
			if len(members) < 2 {
				continue
			}
			trialGroups = append(trialGroups, members)
			for _, i := range members {
				c := *edges[i]
				c.Meta = maps.Clone(c.Meta)
				trial = append(trial, &c)
			}
		}
		if len(trial) > 0 && apply(trial) > 0 {
			at := 0
			for _, members := range trialGroups {
				before := make([]*graph.Edge, len(members))
				for j, i := range members {
					before[j] = edges[i]
				}
				after := trial[at : at+len(members)]
				at += len(members)
				if reusedInBindOrder(before, after, openBefore) {
					continue
				}
				if held == nil {
					held = make(map[int]struct{})
				}
				for _, i := range members {
					held[i] = struct{}{}
				}
			}
		}
	}
	// A row merged earlier stays held: a save that tries the metadata
	// refresh first and then falls back to the structural path runs this
	// twice, and the second run sees one merged row, not its group.
	for i, e := range edges {
		if e != nil && graph.CoReceivers(e) != nil {
			if held == nil {
				held = make(map[int]struct{})
			}
			held[i] = struct{}{}
		}
	}
	in := edges
	if len(held) > 0 {
		in = make([]*graph.Edge, 0, len(edges)-len(held))
		for i, e := range edges {
			if _, h := held[i]; !h {
				in = append(in, e)
			}
		}
	}
	// The survivor of each group, picked before apply binds any call.
	survivors := make(map[openMemberKey]*graph.Edge, len(groups))
	for key, members := range groups {
		group := make([]*graph.Edge, len(members))
		for j, i := range members {
			group[j] = edges[i]
		}
		survivors[key] = edges[members[openMemberSurvivor(group)]]
	}
	reused := apply(in)
	// A group with some calls bound and some open stands where a fresh index
	// stands once the bound ones split off.
	var split map[openMemberKey]*graph.Edge
	for key, members := range groups {
		if len(members) < 2 {
			continue
		}
		bound, open, typed := false, false, false
		for _, i := range members {
			if _, h := held[i]; h {
				bound, open = false, false
				break
			}
			if graph.IsUnresolvedTarget(edges[i].To) {
				open = true
			} else {
				bound = true
				typed = typed || graph.BoundByReceiverType(edges[i])
			}
		}
		if bound && open {
			// As the resolver's split marks the next receiver of a row
			// bound through its receiver type (graph.CoReceiverSplitMeta,
			// #3591).
			if typed {
				for _, i := range members {
					if graph.IsUnresolvedTarget(edges[i].To) {
						graph.MarkCoReceiverSplit(edges[i])
					}
				}
			}
			if split == nil {
				split = make(map[openMemberKey]*graph.Edge)
			}
			var keep *graph.Edge
			if s := survivors[key]; graph.IsUnresolvedTarget(s.To) {
				keep = s
			}
			split[key] = keep
		}
	}
	edges = withoutDuplicateReusedCalls(edges, groups, held)
	return mergeOpenMemberCallsAfter(edges, split), reused
}

// reusedInBindOrder reports whether the calls of a group that got their
// links back in a trial apply (after, in the order of before) come before
// every call that did not, in the order a fresh index binds them: the merge's
// survivor (picked from before), then the others in source order. Each method
// then keeps the payload a fresh index gives it. A call that was open before
// the save too (openBefore) does not count: the resolver tried it and it
// stayed open, and the save's skip keeps it open, so it takes no row a
// later call holds.
func reusedInBindOrder(before, after []*graph.Edge, openBefore func(*graph.Edge) bool) bool {
	survivor := openMemberSurvivor(before)
	order := make([]*graph.Edge, 0, len(after))
	order = append(order, after[survivor])
	for i, e := range after {
		if i != survivor {
			order = append(order, e)
		}
	}
	var opened []*graph.Edge
	for _, e := range order {
		if graph.IsUnresolvedTarget(e.To) {
			if !openBefore(e) {
				opened = append(opened, e)
			}
		} else if len(opened) > 0 && !claimsItsOwnLink(e) && !noneCanTake(opened, e) {
			return false
		}
	}
	return true
}

// noneCanTake reports that the row of link stays with the call that holds it:
// every call that opened in the save names its own class (a static call,
// `ExceptionUtils.getCause(t)` once ExceptionUtils is deleted) and that class
// is not the one the link's method belongs to. Such a call opened because its
// own class's method went; a fresh index may bind it by name to the link's
// method instead, but the line keeps one link to that method either way. A
// call with a receiver type (`b.Size()` once b is an Ext) may take the row.
func noneCanTake(opened []*graph.Edge, link *graph.Edge) bool {
	owner := memberOwnerName(link.To)
	for _, o := range opened {
		switch ExtractorLangForFile(o.FilePath) {
		case "csharp", "java", "kotlin":
		default:
			return false
		}
		name := stringMeta(o.Meta, "receiver_name")
		if name == "" || name == owner || stringMeta(o.Meta, "receiver_type") != "" {
			return false
		}
	}
	return true
}

// claimsItsOwnLink reports a call that got back, out of bind order, a link
// resolved by its own receiver: one a type check or a language server decided
// under the call's receiver evidence, or one the resolver took from a receiver
// spelled as the target's own type (ast_resolved, with no receiver type of its
// own). That link was this call's, not the row another call binds to by name
// later, so the call claims the row before the name-only bind of the others
// runs (`AnnotationUtils.hashCode(a)` beside `a.hashCode()`). Two calls on
// receivers of one type (`b.Size() + a.Size()`) share the row, so neither
// claims it.
func claimsItsOwnLink(e *graph.Edge) bool {
	name, typ := stringMeta(e.Meta, "receiver_name"), stringMeta(e.Meta, "receiver_type")
	if confirmedLink(e) || typedLink(e) {
		return name != "" || typ != ""
	}
	return e.Origin == graph.OriginASTResolved && typ == "" && name != "" && name == memberOwnerName(e.To)
}

// memberOwnerName is the name of the type a member ID declares it in
// (`pkg/Util.java::Util.hashCode` gives `Util`), or "" for an ID of no type.
func memberOwnerName(id string) string {
	i := strings.LastIndex(id, "::")
	if i < 0 {
		return ""
	}
	qual := id[i+2:]
	j := strings.LastIndexByte(qual, '.')
	if j < 0 {
		return ""
	}
	qual = qual[:j]
	return qual[strings.LastIndexByte(qual, '.')+1:]
}

// openBeforeSave reports, from the open rows of a file before a save,
// whether an open member call was among them: as a row's own receiver or in
// its list. Lines are not compared, since a comment at the top moves them.
func openBeforeSave(prior []*graph.Edge) func(*graph.Edge) bool {
	type site struct {
		from, to string
		kind     graph.EdgeKind
	}
	var metas map[site][]map[string]any
	for _, e := range prior {
		if e == nil || e.Kind != graph.EdgeCalls || !strings.HasPrefix(e.To, "unresolved::*.") {
			continue
		}
		if metas == nil {
			metas = make(map[site][]map[string]any)
		}
		k := site{e.From, e.To, e.Kind}
		metas[k] = append(metas[k], withoutCoReceivers(e.Meta))
		metas[k] = append(metas[k], graph.CoReceivers(e)...)
	}
	return func(e *graph.Edge) bool {
		list := metas[site{e.From, e.To, e.Kind}]
		return len(list) > 0 && containsMeta(list, withoutCoReceivers(e.Meta))
	}
}

// withoutDuplicateReusedCalls drops, from each group whose calls all got
// their links back, the calls that landed on a method another call of the
// group also landed on: per method the merge's survivor stays if it is there,
// otherwise the first, as in a fresh index, where the merged row binds first
// and each receiver split off it meets that row (or an earlier receiver's)
// and keeps its payload.
func withoutDuplicateReusedCalls(edges []*graph.Edge, groups map[openMemberKey][]int, held map[int]struct{}) []*graph.Edge {
	var drop map[int]struct{}
	for _, members := range groups {
		if len(members) < 2 {
			continue
		}
		if _, h := held[members[0]]; h {
			continue
		}
		group := make([]*graph.Edge, len(members))
		for j, i := range members {
			group[j] = edges[i]
		}
		survivor := members[openMemberSurvivor(group)]
		keep := make(map[string]int, len(members))
		for _, i := range members {
			to := edges[i].To
			if graph.IsUnresolvedTarget(to) {
				continue
			}
			if at, seen := keep[to]; !seen || i == survivor {
				if seen {
					if drop == nil {
						drop = make(map[int]struct{})
					}
					drop[at] = struct{}{}
				}
				keep[to] = i
				continue
			}
			if drop == nil {
				drop = make(map[int]struct{})
			}
			drop[i] = struct{}{}
		}
	}
	if len(drop) == 0 {
		return edges
	}
	out := make([]*graph.Edge, 0, len(edges)-len(drop))
	for i, e := range edges {
		if _, d := drop[i]; !d {
			out = append(out, e)
		}
	}
	return out
}

// mergeRestubbedMemberCalls gives restub moves that park member calls of one
// line on one open key (`A.Size` and `B.Size` both back to
// `unresolved::*.Size`) the payload the merge gives them: the survivor's,
// with the others' metadata in graph.CoReceiversMeta. Every move of the group
// carries that same payload, so the row the store keeps when they meet is the
// same in every store.
//
// A line may already hold an open row on that key (an untyped call that never
// bound). The store keeps that row when the moves reach it and drops the
// moves, so it joins the group, ahead of the moves as the earlier call, and
// gets the merged payload by a refresh of its own, returned with the moves.
func mergeRestubbedMemberCalls(g graph.Store, moves []graph.EdgeReindex) []graph.EdgeReindex {
	edges := make([]*graph.Edge, len(moves))
	for i := range moves {
		edges[i] = moves[i].Edge
	}
	var refreshes []graph.EdgeReindex
	for k, members := range openMemberCallGroups(edges) {
		group := make([]*graph.Edge, 0, len(members)+1)
		parked := parkedOpenMemberRow(g, k, edges, members)
		if parked != nil {
			group = append(group, parked)
		}
		for _, i := range members {
			group = append(group, edges[i])
		}
		if len(group) < 2 {
			continue
		}
		keep := *group[openMemberSurvivor(group)]
		if meta, merged := mergedOpenMemberMeta(&keep, group); merged {
			keep.Meta = meta
		}
		for _, i := range members {
			*edges[i] = keep
			edges[i].Meta = maps.Clone(keep.Meta)
		}
		if parked != nil {
			refreshed := *parked
			refreshed.Meta = maps.Clone(keep.Meta)
			refreshes = append(refreshes, graph.EdgeReindex{Edge: &refreshed, OldTo: parked.To})
		}
	}
	return append(moves, refreshes...)
}

// parkedOpenMemberRow is the row the store already holds on key k that is
// not one of the moves, or nil.
func parkedOpenMemberRow(g graph.Store, k openMemberKey, edges []*graph.Edge, members []int) *graph.Edge {
	if g == nil {
		return nil
	}
	for _, e := range g.GetOutEdges(k.from) {
		if e == nil || e.To != k.to || e.Kind != k.kind || e.FilePath != k.file || e.Line != k.line {
			continue
		}
		if slices.ContainsFunc(members, func(i int) bool { return edges[i] == e }) {
			continue
		}
		c := *e
		return &c
	}
	return nil
}

// openMemberCallGroups groups the open member calls (`unresolved::*.name`,
// calls only) of edges by edge key, as indexes in input order. PHP calls are
// left out: its override fan-out and type confirmation bind a call without
// the resolver's split, so a merged row would lose the other receivers.
func openMemberCallGroups(edges []*graph.Edge) map[openMemberKey][]int {
	var groups map[openMemberKey][]int // created on the first open member call
	for i, e := range edges {
		if e == nil || e.Kind != graph.EdgeCalls || !strings.HasPrefix(e.To, "unresolved::*.") || ExtractorLangForFile(e.FilePath) == "php" {
			continue
		}
		if groups == nil {
			groups = make(map[openMemberKey][]int)
		}
		k := openMemberKey{e.From, e.To, e.FilePath, e.Kind, e.Line}
		groups[k] = append(groups[k], i)
	}
	return groups
}

type openMemberKey struct {
	from, to, file string
	kind           graph.EdgeKind
	line           int
}

// openMemberSurvivor picks the call a group keeps: the one a graph without
// the merge keeps on that line, so the merged row binds as that row did, and
// its payload decides where a later declaration moves it, as there. Go's
// extractor keeps the first call with a receiver type, otherwise the first
// (dedupeGoFieldEdges); in the other languages the later row replaces the
// earlier one. The resolver still tries the other receivers when the
// survivor stays open (resolveMergedEdge), so the pick decides only whose
// payload a row two calls bind to carries.
func openMemberSurvivor(group []*graph.Edge) int {
	if len(group) == 0 {
		return 0
	}
	if ExtractorLangForFile(group[0].FilePath) != "go" {
		return len(group) - 1
	}
	for i, e := range group {
		if _, typed := e.Meta["receiver_type"]; typed {
			return i
		}
	}
	return 0
}

// mergedOpenMemberMeta returns keep's metadata with the other calls' in
// graph.CoReceiversMeta; a call whose metadata equals keep's adds nothing.
// The result is a new map; merged is false when nothing was added.
func mergedOpenMemberMeta(keep *graph.Edge, group []*graph.Edge) (map[string]any, bool) {
	own := withoutCoReceivers(keep.Meta)
	var co []map[string]any
	add := func(meta map[string]any) {
		if len(co) < maxCoReceivers && !sameOpenMemberMeta(meta, own) && !containsMeta(co, meta) {
			co = append(co, meta)
		}
	}
	for _, e := range group {
		if e == keep {
			continue
		}
		add(withoutCoReceivers(e.Meta))
		for _, entry := range graph.CoReceivers(e) {
			add(entry)
		}
	}
	for _, entry := range graph.CoReceivers(keep) {
		add(entry)
	}
	if len(co) == 0 {
		return nil, false
	}
	meta := maps.Clone(own)
	if meta == nil {
		meta = make(map[string]any, 1)
	}
	meta[graph.CoReceiversMeta] = co
	return meta, true
}

func withoutCoReceivers(meta map[string]any) map[string]any {
	if _, ok := meta[graph.CoReceiversMeta]; !ok {
		return meta
	}
	out := maps.Clone(meta)
	delete(out, graph.CoReceiversMeta)
	return out
}

func containsMeta(list []map[string]any, meta map[string]any) bool {
	for _, m := range list {
		if sameOpenMemberMeta(m, meta) {
			return true
		}
	}
	return false
}

// maxCoReceivers caps graph.CoReceiversMeta. A generated line with hundreds
// of calls of one name (a builder chain) would otherwise store every call's
// metadata on one row and split it one receiver per resolver round; calls
// past the cap collapse into the row as before the merge.
const maxCoReceivers = 16

// sameOpenMemberMeta is reflect.DeepEqual, except that numbers compare by
// value: metadata read back from SQLite can carry 1.0 where the extractor
// wrote 1.
func sameOpenMemberMeta(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok {
			return false
		}
		if af, aok := metaNumber(av); aok {
			if bf, bok := metaNumber(bv); bok && af == bf {
				continue
			}
			return false
		}
		if !reflect.DeepEqual(av, bv) {
			return false
		}
	}
	return true
}

func metaNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

// existenceMemo is a graph.Store whose node-existence lookups are
// remembered, so the trial reuse in reuseThenMergeOpenMemberCalls and the
// real one read the store once. Nothing adds or removes nodes between the
// two.
type existenceMemo struct {
	graph.Store
	known map[string]bool
}

func newExistenceMemo(store graph.Store) *existenceMemo {
	return &existenceMemo{Store: store, known: make(map[string]bool)}
}

// ExistingNodeIDs implements graph.ExistingNodeIDFinder.
func (m *existenceMemo) ExistingNodeIDs(ids []string) map[string]struct{} {
	var missing []string
	for _, id := range ids {
		if _, seen := m.known[id]; !seen {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		found := graph.LookupExistingNodeIDs(m.Store, missing)
		for _, id := range missing {
			_, ok := found[id]
			m.known[id] = ok
		}
	}
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if m.known[id] {
			out[id] = struct{}{}
		}
	}
	return out
}
