package resolver

import (
	"maps"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const rustTestMountVia = "rust_test_mount"

// rustMountAutonomous records the pre-mount (generic) target of a row
// this pass adopted, so unmounting can restore it instead of detaching.
const rustMountAutonomous = "rust_mount_autonomous"

func rustTestMountCandidate(e graph.FrameworkCensusEdge) bool { return e.Via == rustTestMountVia }

// Collect the previous cohort during the existing call and reference walks,
// including on a direct resolve where there is no shared framework census.
type rustMountFiles map[string]bool

func (files *rustMountFiles) collect(e *graph.Edge) bool {
	if e.Meta["via"] != rustTestMountVia {
		return false
	}
	if *files == nil {
		*files = make(rustMountFiles)
	}
	(*files)[e.FilePath] = true
	return true
}

// The generic and Rust scope passes can already have picked a single target.
// Fetch current outgoing edges, not just unresolved census rows.
func resolveRustTestMounts(g graph.Store, files rustMountFiles) int {
	if files == nil {
		files = make(rustMountFiles)
	}
	idx := indexRustTestMounts(g, files)
	kinds := []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences}
	if len(files) == 0 {
		return 0
	}
	var ids []string
	callers := make(map[string]rustMountSite)
	idx.loadFiles(slices.Collect(maps.Keys(files)))
	for file := range files {
		for _, n := range idx.nodes[file] {
			if n.Kind == graph.KindFunction || n.Kind == graph.KindMethod || n.Kind == graph.KindFile {
				ids = append(ids, n.ID)
				callers[n.ID] = rustNodeSite(n)
			}
		}
	}
	var delta rustMountDelta
	out := graph.OutEdgesByNodeIDsOfKinds(g, ids, kinds)
	idx.loadTargets(out)
	for id, edges := range out {
		idx.reconcile(&delta, callers[id], edges)
	}
	// A basename-only match in a different integration target cannot
	// establish reachability of a helper compiled into this one.
	for _, edges := range graph.InEdgesByNodeIDsOfKinds(g, ids, kinds) {
		for _, e := range edges {
			if files[e.FilePath] || !strings.HasSuffix(e.FilePath, ".rs") {
				continue
			}
			if _, integration := rustIntegrationTestRoot(e.FilePath); !integration {
				continue
			}
			if caller := g.GetNode(e.From); caller != nil {
				idx.reconcile(&delta, rustNodeSite(caller), []*graph.Edge{e})
			}
		}
	}
	graph.RemoveEdgesExact(g, delta.remove)
	if len(delta.update) != 0 {
		g.ReindexEdges(delta.update)
	}
	if len(delta.add) != 0 {
		g.AddBatch(nil, delta.add)
	}
	return len(delta.update) + len(delta.add) + len(delta.remove)
}

type rustMountDelta struct {
	update []graph.EdgeReindex
	add    []*graph.Edge
	remove []*graph.Edge
}

// All edges passed here have one caller. A shared physical site can name
// distinct declarations, or one declaration from several Cargo targets.
func (idx *rustMountIndex) reconcile(delta *rustMountDelta, site rustMountSite, edges []*graph.Edge) {
	type key struct {
		line int
		kind graph.EdgeKind
		expr string
	}
	groups := make(map[key][]*graph.Edge)
	for _, e := range edges {
		if e.CrossRepo || e.Origin == graph.OriginLSPResolved || e.Origin == graph.OriginLSPDispatch {
			continue
		}
		if expr := idx.expression(e); expr != "" {
			k := key{e.Line, e.Kind, expr}
			groups[k] = append(groups[k], e)
		}
	}
	if len(groups) != 0 {
		idx.ensureLibraryModules(site)
	}
	for k, group := range groups {
		wanted := make(map[string][]string)
		// mountOnly: every row carries this pass's via. Rows adopted
		// from the generic pass keep their autonomous target in meta
		// (see bind); rows this pass created have none.
		mountOnly := true
		for _, e := range group {
			mountOnly = mountOnly && e.Meta["via"] == rustTestMountVia
		}
		proven, unknown := false, false
		var unknownRoots []string
		mods := idx.modules[site]
		for _, m := range mods {
			item, known := idx.lookup(m, m, k.expr, 0)
			if item != nil && (k.kind != graph.EdgeReferences || item.Kind == graph.KindType || item.Kind == graph.KindInterface) &&
				(k.kind != graph.EdgeCalls || item.Kind == graph.KindFunction || item.Kind == graph.KindMethod) {
				wanted[item.ID] = append(wanted[item.ID], m.root.file)
				continue
			}
			if known {
				proven = true // anchored here: absent, invisible, or another kind
			} else {
				unknown = true
				unknownRoots = append(unknownRoots, m.root.file)
			}
		}
		if len(wanted) != 0 {
			if unknown && !mountOnly {
				// A mount that could not decide may be the original
				// target's owner: keep its edge alongside the proven
				// ones instead of detaching it.
				for _, e := range group {
					if !graph.IsUnresolvedTarget(e.To) {
						wanted[e.To] = append(wanted[e.To], unknownRoots...)
					}
				}
			}
			delta.replace(group, k.expr, wanted)
			continue
		}
		// Last contributing root gone: restore rows the generic pass
		// resolved autonomously (fresh-index parity) and detach only
		// mount-created copies — unless current mounts prove exclusion,
		// or no package ancestor still has test roots (disabled
		// target, evicted owners: stale controls still drop).
		if mountOnly && (len(mods) == 0 || !proven || unknown) && idx.hasActivePackageAncestor(site.file) {
			var stale []*graph.Edge
			for _, e := range group {
				auto, _ := e.Meta[rustMountAutonomous].(string)
				// Valid only if still the row's target and still in
				// the graph; anything else is a stale guess, detach.
				if auto == "" || auto != e.To || graph.IsUnresolvedTarget(auto) || idx.g.GetNode(auto) == nil {
					stale = append(stale, e)
					continue
				}
				delta.restoreAutonomous(e)
			}
			if len(stale) != 0 {
				delta.replace(stale, k.expr,
					map[string][]string{graph.UnresolvedMarker + rustTestMountVia + "/" + k.expr: nil})
			}
			continue
		}
		detach := mountOnly || (proven && !unknown) ||
			(len(mods) == 0 && idx.provenNotRoot(site))
		if !detach {
			continue // not understood here: keep the original edge(s)
		}
		// Preserve the spelling for reattachment, without letting a later
		// basename fallback award credit to the just-detached target.
		wanted[graph.UnresolvedMarker+rustTestMountVia+"/"+k.expr] = nil
		delta.replace(group, k.expr, wanted)
	}
}

// loadTargets reads the targets that expression asks for in one go.
func (idx *rustMountIndex) loadTargets(byCaller map[string][]*graph.Edge) {
	wanted := make(map[string]struct{})
	for _, edges := range byCaller {
		for _, e := range edges {
			if e.Meta["via"] == nil && e.Meta["rust_path"] == nil && e.Meta["rust_recv"] == nil && graph.UnresolvedName(e.To) == "" {
				wanted[e.To] = struct{}{}
			}
		}
	}
	idx.targets = idx.g.GetNodesByIDs(slices.Collect(maps.Keys(wanted)))
}

func (idx *rustMountIndex) expression(e *graph.Edge) string {
	if e.Meta["via"] == rustTestMountVia {
		expr, _ := e.Meta["rust_mount_expr"].(string)
		return expr
	}
	if e.Meta["via"] != nil || e.Meta["rust_macro"] == true || e.Meta["rust_recv"] != nil {
		return ""
	}
	if p, _ := e.Meta["rust_path"].(string); p != "" {
		return p
	}
	receiver, _ := e.Meta["receiver_type"].(string)
	chain, _ := e.Meta["rust_recv_expr"].(string)
	if strings.HasSuffix(chain, "#unit") {
		receiver = chain
	}
	factory := strings.Contains(chain, "::")
	if receiver == "" && !factory && e.Meta["rust_bare_call"] != true && e.Meta["ref_context"] != "static_access" {
		return ""
	}
	name := graph.UnresolvedName(e.To)
	if name == "" {
		item := idx.targets[e.To]
		if item == nil {
			item = idx.g.GetNode(e.To)
		}
		if item != nil {
			name = item.Name
		}
	}
	if name == "" || strings.Contains(name, "::") {
		return "" // e.g. a lexically shadowed local callable
	}
	name = strings.TrimPrefix(name, "*.")
	if factory {
		return chain + "." + name
	}
	return joinRustUsePath(rustBaseTypeName(receiver), name)
}

func (delta *rustMountDelta) replace(group []*graph.Edge, expr string, wanted map[string][]string) {
	// Keep stationary identities. Reuse an existing row for a move and
	// add only the other endpoints; never collapse separate source lines.
	spare := group[:0]
	for _, edge := range group {
		if roots, keep := wanted[edge.To]; keep {
			delta.bind(edge, expr, edge.To, roots, false)
			delete(wanted, edge.To)
		} else {
			spare = append(spare, edge)
		}
	}
	// Sorted target order: which spare row (with its own Meta) lands on
	// which target must not depend on map iteration order.
	for _, to := range slices.Sorted(maps.Keys(wanted)) {
		roots := wanted[to]
		if len(spare) != 0 {
			// Reuse mount-created spares before autonomous ones, so a
			// later unmount still has the autonomous row to restore.
			pick := 0
			for i, s := range spare {
				if _, has := s.Meta[rustMountAutonomous]; !has {
					pick = i
					break
				}
			}
			chosen := spare[pick]
			spare = append(spare[:pick], spare[pick+1:]...)
			delta.bind(chosen, expr, to, roots, false)
		} else {
			copy := *group[0]
			copy.Meta = maps.Clone(copy.Meta)
			delta.bind(&copy, expr, to, roots, true)
		}
	}
	delta.remove = append(delta.remove, spare...)
}

// restoreAutonomous drops mount markers only: adoption never touched
// the generic resolution, so the row is autonomous again as-is.
func (delta *rustMountDelta) restoreAutonomous(e *graph.Edge) {
	old := e.To
	delete(e.Meta, "via")
	delete(e.Meta, "rust_mount_expr")
	delete(e.Meta, "rust_test_targets")
	delete(e.Meta, rustMountAutonomous)
	delta.update = append(delta.update, graph.EdgeReindex{Edge: e, OldTo: old})
}

func (delta *rustMountDelta) bind(e *graph.Edge, expr, to string, roots []string, added bool) {
	slices.Sort(roots)
	targets := strings.Join(slices.Compact(roots), "\x00")
	if !added && e.To == to && e.Meta["rust_test_targets"] == targets {
		return
	}
	old := e.To
	// Autonomous adoption: a generic row already resolved to this
	// exact target. Stamp mount markers only — preserve its origin,
	// confidence and rust_resolution so unmount is just unstamping.
	if !added && old == to && !graph.IsUnresolvedTarget(old) {
		if _, has := e.Meta[rustMountAutonomous]; has || e.Meta["via"] != rustTestMountVia {
			e.Meta[rustMountAutonomous] = old
			e.Meta["via"], e.Meta["rust_mount_expr"], e.Meta["rust_test_targets"] = rustTestMountVia, expr, targets
			delta.update = append(delta.update, graph.EdgeReindex{Edge: e, OldTo: old})
			return
		}
	}
	if added {
		delete(e.Meta, rustMountAutonomous) // copies are mount-created
	} else if auto, _ := e.Meta[rustMountAutonomous].(string); auto != "" && auto != to {
		delete(e.Meta, rustMountAutonomous) // target moved: no stale restore
	}
	e.To, e.Origin, e.Confidence = to, graph.OriginASTResolved, 0.9
	if len(roots) == 0 {
		e.Origin, e.Confidence = "", 0
	}
	e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
	e.Meta["via"], e.Meta["rust_mount_expr"], e.Meta["rust_test_targets"] = rustTestMountVia, expr, targets
	delete(e.Meta, "rust_resolution")
	if added {
		delta.add = append(delta.add, e)
	} else {
		delta.update = append(delta.update, graph.EdgeReindex{Edge: e, OldTo: old})
	}
}
