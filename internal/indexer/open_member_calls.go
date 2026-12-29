package indexer

import (
	"maps"
	"reflect"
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
// The edge carrying a receiver type wins, otherwise the first; calls whose
// metadata equals the survivor's add nothing. Only calls are merged: a
// bare-name reference carries binding evidence that must not be mixed. The
// input slice is not modified; the survivor's Meta is replaced, not mutated.
func mergeOpenMemberCalls(edges []*graph.Edge) []*graph.Edge {
	return mergeOpenMemberCallsAfter(edges, nil)
}

// mergeOpenMemberCallsAfter is mergeOpenMemberCalls where the groups in
// split already had their survivor bind: there the first call in source
// order keeps the row, as the resolver's split hands the open slot to the
// next receiver in the list, not to the next typed one.
func mergeOpenMemberCallsAfter(edges []*graph.Edge, split map[openMemberKey]struct{}) []*graph.Edge {
	var drop map[int]struct{}
	for key, members := range openMemberCallGroups(edges) {
		if len(members) < 2 {
			continue
		}
		group := make([]*graph.Edge, len(members))
		for j, i := range members {
			group[j] = edges[i]
		}
		survivor := members[0]
		if _, done := split[key]; !done {
			survivor = members[openMemberSurvivor(group)]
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
// that row to the call that binds first. Such groups are left out of apply
// and merged, as is a row that already carries the others' metadata. In a
// group that got some links back, the first call still open in source order
// keeps the row, as after the resolver's split.
func reuseThenMergeOpenMemberCalls(edges []*graph.Edge, apply func([]*graph.Edge) int) ([]*graph.Edge, int) {
	var held map[int]struct{}
	groups := openMemberCallGroups(edges)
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
				if reusedInBindOrder(before, after) {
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
	reused := apply(in)
	// A group whose survivor got its link back and has calls still open
	// stands where a fresh index stands once the survivor's row split.
	var split map[openMemberKey]struct{}
	for key, members := range groups {
		if len(members) < 2 {
			continue
		}
		bound, open := false, false
		for _, i := range members {
			if _, h := held[i]; h {
				bound, open = false, false
				break
			}
			if graph.IsUnresolvedTarget(edges[i].To) {
				open = true
			} else {
				bound = true
			}
		}
		if bound && open {
			if split == nil {
				split = make(map[openMemberKey]struct{})
			}
			split[key] = struct{}{}
		}
	}
	edges = withoutDuplicateReusedCalls(edges, groups, held)
	return mergeOpenMemberCallsAfter(edges, split), reused
}

// reusedInBindOrder reports whether the calls of a group that got their
// links back in a trial apply (after, in the order of before) come before
// every call that did not, in the order a fresh index binds them: the merge's
// survivor (picked from before), then the others in source order. Each method
// then keeps the payload a fresh index gives it.
func reusedInBindOrder(before, after []*graph.Edge) bool {
	survivor := openMemberSurvivor(before)
	order := make([]*graph.Edge, 0, len(after))
	order = append(order, after[survivor])
	for i, e := range after {
		if i != survivor {
			order = append(order, e)
		}
	}
	open := false
	for _, e := range order {
		if graph.IsUnresolvedTarget(e.To) {
			open = true
		} else if open {
			return false
		}
	}
	return true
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
func mergeRestubbedMemberCalls(moves []graph.EdgeReindex) {
	edges := make([]*graph.Edge, len(moves))
	for i := range moves {
		edges[i] = moves[i].Edge
	}
	for _, members := range openMemberCallGroups(edges) {
		if len(members) < 2 {
			continue
		}
		group := make([]*graph.Edge, len(members))
		for j, i := range members {
			group[j] = edges[i]
		}
		keep := *group[openMemberSurvivor(group)]
		if meta, merged := mergedOpenMemberMeta(&keep, group); merged {
			keep.Meta = meta
		}
		for _, e := range group {
			*e = keep
			e.Meta = maps.Clone(keep.Meta)
		}
	}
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

// openMemberSurvivor picks the call a group keeps, as in #3012: the first
// with a receiver type, otherwise the first.
func openMemberSurvivor(group []*graph.Edge) int {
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
		if !reflect.DeepEqual(meta, own) && !containsMeta(co, meta) {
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
		if reflect.DeepEqual(m, meta) {
			return true
		}
	}
	return false
}
