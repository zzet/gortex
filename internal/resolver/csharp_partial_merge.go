package resolver

import (
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// mergeCSharpPartialTypes folds the per-file fragments of a C# `partial`
// type into one canonical node. The C# extractor gives every fragment a
// file-scoped ID (filePath + "::" + name), so a `partial class Foo` split
// across Foo.cs / Foo.Designer.cs becomes N type nodes, each carrying a
// fraction of the members with the base list (implements / extends)
// attached only to the fragment that declared it. Left unmerged, interface
// satisfaction is under-detected and find_implementations / get_callers
// return partial results — worst on WebForms designer partials and
// EF / source-generated partials.
//
// The merge key is (repo, Meta[graph.MetaPartialIdentity], name) — never bare
// name, or two same-named types in different namespaces, enclosing types (or
// different workspace repositories) would wrongly fuse. The extractor stamps
// the identity only on types declared `partial`; any other type is complete
// in its file and never merges. (rebindGoMethodReceivers gets away with
// (dir, name) because a Go package == its directory, but a C# namespace ≠ its
// directory.)
//
// Per group with >1 fragment the lowest ID is canonical (deterministic,
// order-independent); the rest fold their in-edges and out-edges onto it
// (mechanics at the rewrite sites below). The emptied fragment stays —
// the store has no node removal — stamped Meta[metaPartialMergedInto],
// persisted so the DI synthesizer's husk skip holds across restarts.
//
// Scope: csharp class / struct / record only (KindType), mirroring the Go-only
// gate on rebindGoMethodReceivers. Partial INTERFACES are intentionally out of
// scope: InferImplements derives an interface's method set from Meta["methods"]
// (per-fragment, not unioned here), so merging interface fragments would
// under-report interface satisfaction — a separate follow-up.
func (r *Resolver) mergeCSharpPartialTypes() {
	// Same gate as the Go/Python attribution passes: skip the KindType scan
	// outright when the graph indexes no C# at all (the common case in a
	// polyglot workspace with none).
	if !r.graphHasLanguage("csharp") {
		return
	}
	groups := make(map[csharpTypeKey][]*graph.Node)
	for n := range r.nodesByKindLang(graph.KindType, "csharp") {
		if n.Name == "" || n.FilePath == "" {
			continue
		}
		if k, ok := csharpTypeKeyOf(n); ok {
			groups[k] = append(groups[k], n)
		}
	}
	r.mergeCSharpPartialGroups(groups, nil)
}

// MergeCSharpPartialTypes folds C# `partial` class/struct/record fragments
// across files when a whole-index pass had zero unresolved edges and therefore
// skipped ResolveAllContext's full attribution sweep.
func (r *Resolver) MergeCSharpPartialTypes() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.graphHasLanguage("csharp") {
		return nil
	}
	var refused bool
	restore := r.trackPassWriteRefused(&refused)
	if len(r.scope) == 0 {
		r.mergeCSharpPartialTypes()
	} else {
		groups := make(map[csharpTypeKey][]*graph.Node)
		for n := range r.nodesByKindLang(graph.KindType, "csharp") {
			if n.Name == "" || n.FilePath == "" || !r.csharpPartialInScope(n) {
				continue
			}
			if k, ok := csharpTypeKeyOf(n); ok {
				groups[k] = append(groups[k], n)
			}
		}
		r.mergeCSharpPartialGroups(groups, nil)
	}
	restore()
	if refused {
		r.notePendingTailRetryLocked()
		return fmt.Errorf("%w: csharp partial merge", ErrReindexWriteRefused)
	}
	return nil
}

// ClearCSharpMergeMarks removes what an earlier merge noted on the partial
// types among nodes, which are about to replace those of a file parsed again.
// The merge takes a marked part for one that is still folded onto its canonical
// node, and would keep the rows from before the save.
func ClearCSharpMergeMarks(nodes []*graph.Node) {
	for _, n := range nodes {
		if n == nil || n.Kind != graph.KindType || n.Language != "csharp" {
			continue
		}
		for _, mark := range []string{"partial", metaPartialMergedInto, metaPartialOutEdges} {
			delete(n.Meta, mark)
		}
	}
}

// PriorCSharpPartial records the pre-eviction identity and outgoing edges of a
// C# partial type node whose file is being replaced or deleted.
type PriorCSharpPartial struct {
	NodeID     string
	FilePath   string
	RepoPrefix string
	Name       string
	Identity   string
	MergedInto string
	Partial    bool
	OutEdges   []*graph.Edge
}

// CollectPriorCSharpPartials snapshots the C# partial type nodes in nodes and
// their preloaded outgoing edges before eviction deletes them.
func CollectPriorCSharpPartials(
	nodes []*graph.Node,
	outByNode map[string][]*graph.Edge,
	partialOwnerOutByNode map[string][]*graph.Edge,
) []PriorCSharpPartial {
	var out []PriorCSharpPartial
	for _, n := range nodes {
		if n == nil || n.Kind != graph.KindType || n.Language != "csharp" || n.Name == "" || n.FilePath == "" {
			continue
		}
		identity, _ := n.Meta[graph.MetaPartialIdentity].(string)
		mergedInto, _ := n.Meta[metaPartialMergedInto].(string)
		partial, _ := n.Meta["partial"].(bool)
		if identity == "" && mergedInto == "" && !partial {
			continue
		}
		var edges []*graph.Edge
		for _, e := range outByNode[n.ID] {
			if e != nil {
				edges = append(edges, clonePartialEdge(e))
			}
		}
		if mergedInto != "" {
			ownerEdges := outByNode[mergedInto]
			if len(ownerEdges) == 0 {
				ownerEdges = partialOwnerOutByNode[mergedInto]
			}
			for _, e := range ownerEdges {
				if e != nil && e.FilePath == n.FilePath && !isMethodSetGuess(e) {
					edges = append(edges, clonePartialEdge(e))
				}
			}
			for _, se := range decodePartialOutEdges(n.Meta[metaPartialOutEdges]) {
				edges = append(edges, se.toEdge(n.ID, n.FilePath))
			}
		}
		out = append(out, PriorCSharpPartial{
			NodeID:     n.ID,
			FilePath:   n.FilePath,
			RepoPrefix: n.RepoPrefix,
			Name:       n.Name,
			Identity:   identity,
			MergedInto: mergedInto,
			Partial:    partial,
			OutEdges:   edges,
		})
	}
	return out
}

// SetPriorCSharpPartials installs pre-eviction partial type state for one
// incremental file resolve pass; nil clears.
func (r *Resolver) SetPriorCSharpPartials(prior []PriorCSharpPartial) {
	r.priorCSharpPartials = prior
}

// ReconcileCSharpPartialTypes reconciles the partial groups affected by
// deleted or replaced C# partial type nodes and returns the surviving type IDs
// whose hierarchy may have changed along with any evicted canonical names that
// still have a surviving part to rebind incoming references onto.
func (r *Resolver) ReconcileCSharpPartialTypes(prior []PriorCSharpPartial) (affectedTypes, rebindNames []string, err error) {
	if len(prior) == 0 {
		return nil, nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var refused bool
	restore := r.trackPassWriteRefused(&refused)
	defer restore()
	keys := make(map[csharpTypeKey]bool, len(prior))
	for _, p := range prior {
		if p.Identity != "" && p.Name != "" {
			keys[csharpTypeKey{p.RepoPrefix, p.Identity, p.Name}] = true
		}
	}
	if len(keys) == 0 {
		return nil, nil, nil
	}
	groups := r.collectCSharpPartialGroupsByKeys(keys)
	affectedTypes, rebindNames = r.mergeCSharpPartialGroups(groups, prior)
	if refused {
		r.notePendingTailRetryLocked()
		return affectedTypes, rebindNames, fmt.Errorf("%w: csharp partial reconcile", ErrReindexWriteRefused)
	}
	return affectedTypes, rebindNames, nil
}

// mergeCSharpPartialTypesForFiles is the changed-file scope of
// mergeCSharpPartialTypes. Only groups keyed by a partial type an edited file
// declares or previously declared are queried by name, avoiding any whole-graph
// type scan or untouched-file read on save.
func (r *Resolver) mergeCSharpPartialTypesForFiles(nodesByFile map[string][]*graph.Node) (affectedTypes, rebindNames []string) {
	keys := make(map[csharpTypeKey]bool)
	for _, nodes := range nodesByFile {
		for _, n := range nodes {
			if n == nil || n.Kind != graph.KindType || n.Language != "csharp" ||
				n.Name == "" || n.FilePath == "" {
				continue
			}
			if k, ok := csharpTypeKeyOf(n); ok {
				keys[k] = true
			}
		}
	}
	for _, p := range r.priorCSharpPartials {
		if p.Identity != "" && p.Name != "" {
			keys[csharpTypeKey{p.RepoPrefix, p.Identity, p.Name}] = true
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	groups := r.collectCSharpPartialGroupsByKeys(keys)
	return r.mergeCSharpPartialGroups(groups, r.priorCSharpPartials)
}

func (r *Resolver) csharpPartialInScope(n *graph.Node) bool {
	if len(r.scope) == 0 || n == nil {
		return true
	}
	prefix := n.RepoPrefix
	if prefix == "" {
		prefix = graph.RepoPrefixOfID(n.ID)
	}
	if prefix == "" {
		return true
	}
	_, ok := r.scope[prefix]
	return ok
}

func (r *Resolver) collectCSharpPartialGroupsByKeys(keys map[csharpTypeKey]bool) map[csharpTypeKey][]*graph.Node {
	groups := make(map[csharpTypeKey][]*graph.Node, len(keys))
	for k := range keys {
		groups[k] = nil
	}
	if !r.graphHasLanguage("csharp") {
		return groups
	}
	namesByRepo := make(map[string]map[string]struct{})
	for k := range keys {
		set := namesByRepo[k.repo]
		if set == nil {
			set = make(map[string]struct{})
			namesByRepo[k.repo] = set
		}
		set[k.name] = struct{}{}
	}
	seenIDs := make(map[string]struct{})
	for repo, nameSet := range namesByRepo {
		names := sortedIDSet(nameSet)
		var byName map[string][]*graph.Node
		if finder, ok := r.graph.(graph.RepoNamesNodeFinder); ok {
			byName = finder.FindNodesByNamesInRepo(names, repo)
		} else {
			byName = r.graph.FindNodesByNames(names)
		}
		for _, name := range names {
			for _, n := range byName[name] {
				if n == nil || n.Kind != graph.KindType || n.Language != "csharp" ||
					n.Name == "" || n.FilePath == "" || n.RepoPrefix != repo {
					continue
				}
				if _, dup := seenIDs[n.ID]; dup {
					continue
				}
				if k, ok := csharpTypeKeyOf(n); ok && keys[k] {
					seenIDs[n.ID] = struct{}{}
					groups[k] = append(groups[k], n)
				}
			}
		}
	}
	return groups
}

// metaPartialMergedInto marks a merged-away fragment husk with its
// canonical node's ID. The DI synthesizer's husk skip reads it, so the
// marker is persisted, not an in-memory hint.
const metaPartialMergedInto = "partial_merged_into"

// metaPartialOutEdges records a merged-away fragment's own outgoing edges as JSON
// when non-empty, so saving or deleting another fragment can rebuild or unmerge
// the group without reading this fragment's source file again.
const metaPartialOutEdges = "partial_out_edges"

// csharpTypeKey identifies one C# type across its partial fragments:
// same workspace repository, same partial identity, same name.
type csharpTypeKey struct{ repo, identity, name string }

// csharpTypeKeyOf reports false for a type that has no parts in other files.
func csharpTypeKeyOf(n *graph.Node) (csharpTypeKey, bool) {
	identity, _ := n.Meta[graph.MetaPartialIdentity].(string)
	return csharpTypeKey{n.RepoPrefix, identity, n.Name}, identity != ""
}

// partialSavedEdge stores the fields a later save needs to rebuild a fragment's
// outgoing row. Numbers and lists inside Meta change type through encoding/json,
// so only string-valued Meta entries are kept. Strings, bools, and the
// confidence float come back exactly. partialOutEdgeEqual still ignores Meta.
type partialSavedEdge struct {
	To              string            `json:"to"`
	RawName         string            `json:"raw,omitempty"`
	Kind            graph.EdgeKind    `json:"kind"`
	FilePath        string            `json:"file_path,omitempty"`
	Line            int               `json:"line,omitempty"`
	Origin          string            `json:"origin,omitempty"`
	Tier            string            `json:"tier,omitempty"`
	Confidence      float64           `json:"confidence,omitempty"`
	ConfidenceLabel string            `json:"confidence_label,omitempty"`
	CrossRepo       bool              `json:"cross_repo,omitempty"`
	Meta            map[string]string `json:"meta,omitempty"`
}

func partialEdgeRawName(e *graph.Edge) string {
	if e == nil {
		return ""
	}
	if name := graph.UnresolvedName(e.To); name != "" {
		return name
	}
	if i := strings.LastIndex(e.To, "::"); i >= 0 {
		return e.To[i+2:]
	}
	return e.To
}

func clonePartialEdge(e *graph.Edge) *graph.Edge {
	if e == nil {
		return nil
	}
	c := *e
	if e.Meta != nil {
		c.Meta = maps.Clone(e.Meta)
	}
	return &c
}

func encodePartialOutEdges(edges []*graph.Edge) string {
	if len(edges) == 0 {
		return ""
	}
	saved := make([]partialSavedEdge, 0, len(edges))
	for _, e := range edges {
		if e == nil || isMethodSetGuess(e) {
			continue
		}
		se := partialSavedEdge{
			To:              e.To,
			RawName:         partialEdgeRawName(e),
			Kind:            e.Kind,
			FilePath:        e.FilePath,
			Line:            e.Line,
			Origin:          e.Origin,
			Tier:            e.Tier,
			Confidence:      e.Confidence,
			ConfidenceLabel: e.ConfidenceLabel,
			CrossRepo:       e.CrossRepo,
		}
		for k, v := range e.Meta {
			s, ok := v.(string)
			if !ok || s == "" {
				continue
			}
			if se.Meta == nil {
				se.Meta = make(map[string]string)
			}
			se.Meta[k] = s
		}
		saved = append(saved, se)
	}
	if len(saved) == 0 {
		return ""
	}
	b, err := json.Marshal(saved)
	if err != nil {
		return ""
	}
	return string(b)
}

func decodePartialOutEdges(raw any) []partialSavedEdge {
	s, ok := raw.(string)
	if !ok || s == "" {
		return nil
	}
	var saved []partialSavedEdge
	if err := json.Unmarshal([]byte(s), &saved); err != nil {
		return nil
	}
	return saved
}

func (se partialSavedEdge) toEdge(from, defaultFile string) *graph.Edge {
	fp := se.FilePath
	if fp == "" {
		fp = defaultFile
	}
	e := &graph.Edge{
		From:            from,
		To:              se.To,
		Kind:            se.Kind,
		FilePath:        fp,
		Line:            se.Line,
		Origin:          se.Origin,
		Tier:            se.Tier,
		Confidence:      se.Confidence,
		ConfidenceLabel: se.ConfidenceLabel,
		CrossRepo:       se.CrossRepo,
	}
	if len(se.Meta) > 0 {
		e.Meta = make(map[string]any, len(se.Meta))
		for k, v := range se.Meta {
			e.Meta[k] = v
		}
	}
	return e
}

func partialOutEdgeEqual(a, b *graph.Edge) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.From == b.From &&
		a.To == b.To &&
		a.Kind == b.Kind &&
		a.FilePath == b.FilePath &&
		a.Line == b.Line &&
		a.Origin == b.Origin &&
		a.Tier == b.Tier
}

func (r *Resolver) validateRestoredPartialEdges(edges []*graph.Edge, rawNames []string) {
	if len(edges) == 0 {
		return
	}
	idSet := make(map[string]struct{})
	for _, e := range edges {
		if e == nil || e.To == "" || graph.IsUnresolvedTarget(e.To) || graph.IsStub(e.To) ||
			strings.HasPrefix(e.To, "dep::") || strings.HasPrefix(e.To, "external::") {
			continue
		}
		idSet[e.To] = struct{}{}
	}
	var nodes map[string]*graph.Node
	if len(idSet) > 0 {
		ids := make([]string, 0, len(idSet))
		for id := range idSet {
			ids = append(ids, id)
		}
		nodes = r.graph.GetNodesByIDs(ids)
	}
	for i, e := range edges {
		raw := ""
		if i < len(rawNames) {
			raw = rawNames[i]
		}
		r.validateRestoredPartialEdge(e, raw, nodes)
	}
}

func (r *Resolver) validateRestoredPartialEdge(e *graph.Edge, rawName string, nodes map[string]*graph.Node) {
	if e == nil {
		return
	}
	if rawName == "" {
		rawName = partialEdgeRawName(e)
	}
	missing := false
	if !graph.IsUnresolvedTarget(e.To) && !graph.IsStub(e.To) &&
		!strings.HasPrefix(e.To, "dep::") && !strings.HasPrefix(e.To, "external::") {
		if nodes != nil {
			missing = nodes[e.To] == nil
		} else {
			missing = r.graph.GetNode(e.To) == nil
		}
	}
	if missing {
		if rawName != "" {
			e.To = graph.UnresolvedMarker + rawName
		}
		e.Origin = graph.OriginASTInferred
		e.Tier = ""
		e.Confidence = 0
		e.ConfidenceLabel = ""
		e.CrossRepo = false
		if e.Meta != nil {
			delete(e.Meta, "resolution")
		}
	}
	if graph.IsUnresolvedTarget(e.To) {
		r.resolveEdge(e, &ResolveStats{})
	}
}

func collectConcreteOverrideParents(dst map[string]struct{}, edges []*graph.Edge) {
	for _, e := range edges {
		if target, ok := concreteParentTarget(e); ok {
			dst[target.ID] = struct{}{}
		}
	}
}

func (s *ResolveStats) recordPartialMerge(affected, rebindNames []string) {
	if s == nil {
		return
	}
	if len(affected) > 0 {
		s.PartialTypeIDs = append(s.PartialTypeIDs, affected...)
	}
	if len(rebindNames) > 0 {
		s.RebindPartialNames = append(s.RebindPartialNames, rebindNames...)
	}
}

func (r *Resolver) mergeCSharpPartialGroups(
	groups map[csharpTypeKey][]*graph.Node,
	prior []PriorCSharpPartial,
) ([]string, []string) {
	if len(groups) == 0 {
		return nil, nil
	}
	t0 := time.Now()
	merged := 0

	priorOutByNode := make(map[string][]*graph.Edge, len(prior))
	priorOwnerByKey := make(map[csharpTypeKey][]string)
	priorEdgesByKey := make(map[csharpTypeKey][]*graph.Edge)
	priorMembersByKey := make(map[csharpTypeKey][]string)
	priorMergedByID := make(map[string]string, len(prior))
	extraOwnerIDSet := make(map[string]struct{})
	for _, p := range prior {
		if len(p.OutEdges) > 0 {
			priorOutByNode[p.NodeID] = p.OutEdges
		}
		if p.MergedInto != "" {
			priorMergedByID[p.NodeID] = p.MergedInto
		}
		if p.Identity != "" && p.Name != "" {
			k := csharpTypeKey{p.RepoPrefix, p.Identity, p.Name}
			priorMembersByKey[k] = append(priorMembersByKey[k], p.NodeID)
			if len(p.OutEdges) > 0 {
				priorEdgesByKey[k] = append(priorEdgesByKey[k], p.OutEdges...)
			}
			if p.Partial {
				priorOwnerByKey[k] = append(priorOwnerByKey[k], p.NodeID)
				extraOwnerIDSet[p.NodeID] = struct{}{}
			}
			if p.MergedInto != "" {
				priorOwnerByKey[k] = append(priorOwnerByKey[k], p.MergedInto)
				extraOwnerIDSet[p.MergedInto] = struct{}{}
			}
		}
	}

	fragNodeByID := make(map[string]*graph.Node)
	canonicalNow := make(map[string]bool)
	keys := make([]csharpTypeKey, 0, len(groups))
	for k, frags := range groups {
		keys = append(keys, k)
		sort.Slice(frags, func(i, j int) bool { return frags[i].ID < frags[j].ID })
		groups[k] = frags
		if len(frags) >= 2 {
			canonicalNow[frags[0].ID] = true
		}
		for _, n := range frags {
			fragNodeByID[n.ID] = n
			if owner, _ := n.Meta[metaPartialMergedInto].(string); owner != "" {
				extraOwnerIDSet[owner] = struct{}{}
			}
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].repo != keys[j].repo {
			return keys[i].repo < keys[j].repo
		}
		if keys[i].identity != keys[j].identity {
			return keys[i].identity < keys[j].identity
		}
		return keys[i].name < keys[j].name
	})

	allIDSet := make(map[string]struct{}, len(fragNodeByID)+len(extraOwnerIDSet))
	for id := range fragNodeByID {
		allIDSet[id] = struct{}{}
	}
	var missingOwnerIDs []string
	for id := range extraOwnerIDSet {
		allIDSet[id] = struct{}{}
		if _, inGroup := fragNodeByID[id]; !inGroup {
			missingOwnerIDs = append(missingOwnerIDs, id)
		}
	}
	var existingOwners map[string]*graph.Node
	if len(missingOwnerIDs) > 0 {
		sort.Strings(missingOwnerIDs)
		existingOwners = r.graph.GetNodesByIDs(missingOwnerIDs)
	}
	// A freshly parsed owner has no partial mark and none of the rows of its
	// other parts. Read before the loop below changes the marks.
	holdsParts := make(map[string]bool, len(extraOwnerIDSet))
	for id := range extraOwnerIDSet {
		owner := fragNodeByID[id]
		if owner == nil {
			owner = existingOwners[id]
		}
		holdsParts[id] = owner != nil && owner.Meta["partial"] == true
	}
	allIDs := sortedIDSet(allIDSet)
	// Incoming rows are needed to retarget a non-canonical part, and to move
	// a former canonical node's member links when that node is outside the
	// group. The current canonical node does not need its incoming rows.
	inIDSet := make(map[string]struct{})
	for _, k := range keys {
		frags := groups[k]
		group := make(map[string]struct{}, len(frags))
		for _, n := range frags {
			group[n.ID] = struct{}{}
		}
		if len(frags) >= 2 {
			for _, n := range frags[1:] {
				inIDSet[n.ID] = struct{}{}
			}
		}
		for _, n := range frags {
			owner, _ := n.Meta[metaPartialMergedInto].(string)
			if owner == "" {
				continue
			}
			if _, inside := group[owner]; !inside {
				inIDSet[owner] = struct{}{}
			}
		}
	}
	inByNode := r.graph.GetInEdgesByNodeIDs(sortedIDSet(inIDSet))
	outByNode := r.graph.GetOutEdgesByNodeIDs(allIDs)

	var batch []graph.EdgeReindex
	var toRemove []*graph.Edge
	var toAdd []*graph.Edge
	changedNodeMap := make(map[string]*graph.Node)
	var lostParents []guessedPair
	affectedTypeSet := make(map[string]struct{})
	rebindNameSet := make(map[string]struct{})

	markChangedNode := func(n *graph.Node) {
		if n != nil && n.ID != "" {
			changedNodeMap[n.ID] = n
		}
	}

	ownOutEdgesOf := func(n *graph.Node) []*graph.Edge {
		oldOwner, _ := n.Meta[metaPartialMergedInto].(string)
		if oldOwner == "" {
			var own []*graph.Edge
			for _, e := range outByNode[n.ID] {
				if e == nil || e.From != n.ID || isMethodSetGuess(e) {
					continue
				}
				if e.FilePath != "" && e.FilePath != n.FilePath {
					continue
				}
				own = append(own, clonePartialEdge(e))
			}
			return own
		}

		// The fragment was folded onto oldOwner and not parsed since, even if
		// this pass resolves its file again: a fresh node has no such mark.
		// Take its live edge on oldOwner when present (carrying any incoming
		// rebinds since the fragment was saved) and fall back to its saved edge
		// snapshot when an earlier fragment had shadowed it or oldOwner was
		// evicted.
		var ownerEdges []*graph.Edge
		if holdsParts[oldOwner] && len(outByNode[oldOwner]) > 0 {
			ownerEdges = outByNode[oldOwner]
		} else {
			ownerEdges = priorOutByNode[oldOwner]
		}
		var liveForFile []*graph.Edge
		for _, e := range ownerEdges {
			if e != nil && e.FilePath == n.FilePath && !isMethodSetGuess(e) {
				liveForFile = append(liveForFile, e)
			}
		}

		saved := decodePartialOutEdges(n.Meta[metaPartialOutEdges])
		if len(saved) == 0 {
			var own []*graph.Edge
			for _, le := range liveForFile {
				c := clonePartialEdge(le)
				c.From = n.ID
				own = append(own, c)
			}
			return own
		}

		usedLive := make([]bool, len(liveForFile))
		own := make([]*graph.Edge, 0, len(saved))
		var restored []*graph.Edge
		var restoredNames []string
		for _, se := range saved {
			var picked *graph.Edge
			for i, le := range liveForFile {
				if !usedLive[i] && le.Kind == se.Kind && le.Line == se.Line {
					usedLive[i] = true
					picked = clonePartialEdge(le)
					break
				}
			}
			if picked == nil {
				picked = se.toEdge(n.ID, n.FilePath)
				restored = append(restored, picked)
				restoredNames = append(restoredNames, se.RawName)
			} else {
				picked.From = n.ID
			}
			own = append(own, picked)
		}
		r.validateRestoredPartialEdges(restored, restoredNames)
		return own
	}

	syncNodeOutEdges := func(nodeID string, desired []*graph.Edge) {
		current := outByNode[nodeID]
		matchedDesired := make([]bool, len(desired))
		for _, cur := range current {
			if cur == nil || cur.From != nodeID || isMethodSetGuess(cur) {
				continue
			}
			found := false
			for i, want := range desired {
				if !matchedDesired[i] && partialOutEdgeEqual(cur, want) {
					matchedDesired[i] = true
					found = true
					break
				}
			}
			if !found {
				toRemove = append(toRemove, cur)
			}
		}
		for i, want := range desired {
			if !matchedDesired[i] {
				toAdd = append(toAdd, want)
			}
		}
	}

	detachFromFormerOwner := func(member *graph.Node, oldOwner, newTargetID string, groupSet map[string]struct{}) {
		if oldOwner == "" || oldOwner == newTargetID {
			return
		}
		if _, inSameGroup := groupSet[oldOwner]; inSameGroup {
			return
		}
		ownerNode := existingOwners[oldOwner]
		if ownerNode == nil {
			return
		}
		for _, ie := range inByNode[oldOwner] {
			if ie == nil || ie.To != oldOwner || ie.FilePath != member.FilePath {
				continue
			}
			if ie.Kind != graph.EdgeDefines && ie.Kind != graph.EdgeMemberOf {
				continue
			}
			oldTo := ie.To
			ie.To = newTargetID
			batch = append(batch, graph.EdgeReindex{Edge: ie, OldTo: oldTo})
		}
		for _, oe := range outByNode[oldOwner] {
			if oe != nil && oe.FilePath == member.FilePath {
				toRemove = append(toRemove, oe)
			}
		}
		if !canonicalNow[oldOwner] && ownerNode.Meta != nil && ownerNode.Meta["partial"] != nil {
			delete(ownerNode.Meta, "partial")
			markChangedNode(ownerNode)
		}
	}

	for _, k := range keys {
		frags := groups[k]
		if len(frags) == 0 {
			continue
		}
		groupSet := make(map[string]struct{}, len(frags))
		for _, n := range frags {
			groupSet[n.ID] = struct{}{}
		}

		if len(frags) == 1 {
			sole := frags[0]
			wasCanonical := sole.Meta["partial"] == true
			oldOwner, _ := sole.Meta[metaPartialMergedInto].(string)
			if !wasCanonical && oldOwner == "" && len(priorOwnerByKey[k]) == 0 {
				continue
			}

			own := ownOutEdgesOf(sole)
			for _, e := range own {
				e.From = sole.ID
			}
			syncNodeOutEdges(sole.ID, own)
			detachFromFormerOwner(sole, oldOwner, sole.ID, groupSet)

			oldParents := make(map[string]struct{})
			collectConcreteOverrideParents(oldParents, outByNode[sole.ID])
			collectConcreteOverrideParents(oldParents, priorOutByNode[sole.ID])
			collectConcreteOverrideParents(oldParents, priorEdgesByKey[k])
			if oldOwner != "" {
				collectConcreteOverrideParents(oldParents, outByNode[oldOwner])
				collectConcreteOverrideParents(oldParents, priorOutByNode[oldOwner])
			}
			for _, ownerID := range priorOwnerByKey[k] {
				collectConcreteOverrideParents(oldParents, outByNode[ownerID])
				collectConcreteOverrideParents(oldParents, priorOutByNode[ownerID])
				if ownerID != sole.ID && fragNodeByID[ownerID] == nil && existingOwners[ownerID] == nil {
					rebindNameSet[k.name] = struct{}{}
				}
			}
			newParents := make(map[string]struct{})
			collectConcreteOverrideParents(newParents, own)
			for parentID := range oldParents {
				if _, kept := newParents[parentID]; !kept {
					lostParents = append(lostParents, guessedPair{typeID: sole.ID, ifaceID: parentID})
				}
			}

			if sole.Meta != nil && (sole.Meta["partial"] != nil || sole.Meta[metaPartialMergedInto] != nil || sole.Meta[metaPartialOutEdges] != nil) {
				delete(sole.Meta, "partial")
				delete(sole.Meta, metaPartialMergedInto)
				delete(sole.Meta, metaPartialOutEdges)
				markChangedNode(sole)
			}
			affectedTypeSet[sole.ID] = struct{}{}
			continue
		}

		canonical := frags[0]
		rest := frags[1:]

		ownByID := make(map[string][]*graph.Edge, len(frags))
		for _, m := range frags {
			ownByID[m.ID] = ownOutEdgesOf(m)
		}

		if oldOwner, _ := canonical.Meta[metaPartialMergedInto].(string); oldOwner != "" && oldOwner != canonical.ID {
			detachFromFormerOwner(canonical, oldOwner, canonical.ID, groupSet)
		}

		// The freshly parsed canonical node never carries partial=true, so
		// membership comes from the snapshot taken before the save.
		wasCanonical := false
		for _, ownerID := range priorOwnerByKey[k] {
			if ownerID == canonical.ID {
				wasCanonical = true
				break
			}
		}
		if len(priorMembersByKey[k]) == 0 {
			wasCanonical = canonical.Meta["partial"] == true
		}
		membershipChanged := !wasCanonical
		for _, memberID := range priorMembersByKey[k] {
			if _, stillPresent := groupSet[memberID]; !stillPresent {
				membershipChanged = true
				break
			}
		}
		for _, frag := range rest {
			oldOwner, _ := frag.Meta[metaPartialMergedInto].(string)
			if oldOwner != canonical.ID && priorMergedByID[frag.ID] != canonical.ID {
				membershipChanged = true
			}
			detachFromFormerOwner(frag, oldOwner, canonical.ID, groupSet)

			// To-rewrite: anything pointing AT the fragment now points at
			// canonical (member_of, defines, incoming references).
			for _, e := range inByNode[frag.ID] {
				if e == nil || e.To != frag.ID || e.To == canonical.ID {
					continue
				}
				oldTo := e.To
				e.To = canonical.ID
				batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
			}
			// Remove any live outgoing edges on the non-canonical fragment.
			for _, e := range outByNode[frag.ID] {
				if e != nil && e.From == frag.ID && !isMethodSetGuess(e) {
					toRemove = append(toRemove, e)
				}
			}

			encoded := encodePartialOutEdges(ownByID[frag.ID])
			prevMerged, _ := frag.Meta[metaPartialMergedInto].(string)
			prevEncoded, _ := frag.Meta[metaPartialOutEdges].(string)
			hadPartial := frag.Meta != nil && frag.Meta["partial"] != nil
			if prevMerged != canonical.ID || prevEncoded != encoded || hadPartial {
				if frag.Meta == nil {
					frag.Meta = map[string]any{}
				}
				delete(frag.Meta, "partial")
				frag.Meta[metaPartialMergedInto] = canonical.ID
				if encoded == "" {
					delete(frag.Meta, metaPartialOutEdges)
				} else {
					frag.Meta[metaPartialOutEdges] = encoded
				}
				markChangedNode(frag)
			}
		}

		// Merge outgoing edges across all fragments in deterministic ID order,
		// keeping the first fragment's edge per (Kind, To).
		seenOut := make(map[[2]string]bool)
		var desiredOut []*graph.Edge
		for _, m := range frags {
			for _, e := range ownByID[m.ID] {
				sig := [2]string{string(e.Kind), e.To}
				if seenOut[sig] {
					continue
				}
				seenOut[sig] = true
				ne := clonePartialEdge(e)
				ne.From = canonical.ID
				desiredOut = append(desiredOut, ne)
			}
		}
		syncNodeOutEdges(canonical.ID, desiredOut)

		oldParents := make(map[string]struct{})
		collectConcreteOverrideParents(oldParents, outByNode[canonical.ID])
		collectConcreteOverrideParents(oldParents, priorOutByNode[canonical.ID])
		collectConcreteOverrideParents(oldParents, priorEdgesByKey[k])
		for _, ownerID := range priorOwnerByKey[k] {
			collectConcreteOverrideParents(oldParents, outByNode[ownerID])
			collectConcreteOverrideParents(oldParents, priorOutByNode[ownerID])
			if ownerID != canonical.ID && fragNodeByID[ownerID] == nil && existingOwners[ownerID] == nil {
				rebindNameSet[k.name] = struct{}{}
			}
		}
		newParents := make(map[string]struct{})
		collectConcreteOverrideParents(newParents, desiredOut)
		groupLost := 0
		for parentID := range oldParents {
			if _, kept := newParents[parentID]; !kept {
				lostParents = append(lostParents, guessedPair{typeID: canonical.ID, ifaceID: parentID})
				groupLost++
			}
		}

		if canonical.Meta == nil {
			canonical.Meta = map[string]any{}
		}
		if canonical.Meta["partial"] != true || canonical.Meta[metaPartialMergedInto] != nil || canonical.Meta[metaPartialOutEdges] != nil {
			canonical.Meta["partial"] = true
			delete(canonical.Meta, metaPartialMergedInto)
			delete(canonical.Meta, metaPartialOutEdges)
			markChangedNode(canonical)
		}
		prevOutSigs := make(map[[2]string]bool)
		addOutSigs := func(edges []*graph.Edge) {
			for _, e := range edges {
				if e != nil && !isMethodSetGuess(e) {
					prevOutSigs[[2]string{string(e.Kind), e.To}] = true
				}
			}
		}
		addOutSigs(outByNode[canonical.ID])
		addOutSigs(priorOutByNode[canonical.ID])
		addOutSigs(priorEdgesByKey[k])
		for _, ownerID := range priorOwnerByKey[k] {
			addOutSigs(outByNode[ownerID])
			addOutSigs(priorOutByNode[ownerID])
		}
		outTargetsChanged := len(prevOutSigs) != len(seenOut)
		if !outTargetsChanged {
			for sig := range seenOut {
				if !prevOutSigs[sig] {
					outTargetsChanged = true
					break
				}
			}
		}
		if membershipChanged || outTargetsChanged || groupLost > 0 {
			affectedTypeSet[canonical.ID] = struct{}{}
		}
		merged++
	}

	if len(toRemove) > 0 {
		graph.RemoveEdgesExact(r.graph, toRemove)
	}
	if len(toAdd) > 0 {
		r.graph.AddBatch(nil, toAdd)
	}
	if len(changedNodeMap) > 0 {
		changedNodes := make([]*graph.Node, 0, len(changedNodeMap))
		for _, id := range sortedIDSet(makeStringSetFromNodes(changedNodeMap)) {
			changedNodes = append(changedNodes, changedNodeMap[id])
		}
		r.graph.AddBatch(changedNodes, nil)
	}
	r.persistAttributionReindexes(batch)
	if len(lostParents) > 0 {
		if r.incrementalNodesByFile != nil {
			r.flushIncrementalAttributionReindexes()
		}
		r.dropOverridesBetween(lostParents)
	}
	if merged > 0 {
		r.logger.Info("resolver: merged csharp partial types",
			zap.Int("types", merged),
			zap.Int("retargeted_in_edges", len(batch)),
			zap.Duration("took", time.Since(t0)))
	}
	return sortedIDSet(affectedTypeSet), sortedIDSet(rebindNameSet)
}

func makeStringSetFromNodes(m map[string]*graph.Node) map[string]struct{} {
	set := make(map[string]struct{}, len(m))
	for k := range m {
		set[k] = struct{}{}
	}
	return set
}
