package analysis

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/rustshape"
)

// HasRustTypeShape selects the Rust data-type preflight, including types
// whose indexed declaration kind is missing and needs an explicit diagnostic.
func HasRustTypeShape(n *graph.Node) bool {
	return n != nil && n.Language == "rust" && n.Kind == graph.KindType
}

func compareRustShape(n *graph.Node, proposal string) SignatureMatch {
	kind, _ := n.Meta["type_flavor"].(string)
	digest, _ := n.Meta["rust_decl_hash"].(string)
	if digest == "" || (kind != "struct" && kind != "enum") {
		return SignatureUnknown
	}
	decl, ok := rustshape.Parse(proposal, kind, n.Name)
	if !ok {
		return SignatureUnknown
	}
	if decl.Digest == digest {
		return SignatureSame
	}
	return SignatureDifferent
}

type rustShapeCheck struct {
	notes []string
	sites []ContractViolation
	// otherChanges records any proven change beyond the item's own
	// visibility (fields/variants added or removed, a type changed, a
	// payload form change); it gates the visibility-only classification.
	otherChanges bool
}

// itemVisibilityChange classifies the item-level visibility change
// between the indexed declaration and a proposal. It returns the
// direction ("widened", "narrowed" or "changed" for an incomparable
// scope) and a ready-made note, or empty strings when the canonical
// visibilities are equal.
func itemVisibilityChange(n *graph.Node, newVis string) (dir, note string) {
	oldVis, newVis := oldItemVisibility(n), normalizeVisibility(newVis)
	dir = classifyVisibility(oldVis, newVis)
	if dir == "" {
		return "", ""
	}
	return dir, fmt.Sprintf("%s visibility %s (%s -> %s)", n.ID, dir, displayVis(oldVis), displayVis(newVis))
}

func oldItemVisibility(n *graph.Node) string {
	if vis, ok := n.Meta["rust_visibility"].(string); ok && vis != "" {
		return normalizeVisibility(vis)
	}
	// No exact record: keep the coarse graph scope uncertain rather
	// than inventing pub(crate) for every scoped form.
	switch coarse, _ := n.Meta["visibility"].(string); coarse {
	case "public":
		return "pub"
	case "internal":
		return "pub(scoped)"
	default:
		return ""
	}
}

func displayVis(vis string) string {
	if vis == "" {
		return "private"
	}
	return vis
}

func normalizeVisibility(vis string) string {
	switch vis {
	case "pub(self)", "pub(in self)":
		return ""
	case "pub(in crate)":
		return "pub(crate)"
	case "pub(in super)":
		return "pub(super)"
	default:
		return vis
	}
}

// visScope is a visibility scope resolved against the item's module:
// the subtree rooted at the module `ups` ancestors above the item's
// module (visAboveRoot for the crate root), then down `suffix`.
// Textual path prefixes do not compare scopes — pub(super) to
// pub(in super::super) climbs one more ancestor and widens, while
// pub(in super::foo) descends into the parent and narrows.
type visScope struct {
	ups    int
	suffix string // "::"-joined, "" for the anchor module itself
}

const visAboveRoot = 1 << 30

const (
	visSubsetUnknown = iota
	visSubsetYes
	visSubsetNo
)

// parseVisScope resolves a canonical visibility spelling to a scope.
// Spellings it cannot resolve conservatively (a plain relative path,
// or super/self/crate reappearing below the anchor) report false, and
// the caller classifies those as an undetermined change.
func parseVisScope(vis string) (visScope, bool) {
	switch vis = normalizeVisibility(vis); vis {
	case "":
		return visScope{ups: 0}, true
	case "pub(crate)":
		return visScope{ups: visAboveRoot}, true
	case "pub(super)":
		return visScope{ups: 1}, true
	}
	path, ok := strings.CutPrefix(vis, "pub(in ")
	if !ok || !strings.HasSuffix(path, ")") {
		return visScope{}, false
	}
	segs := strings.Split(strings.TrimSuffix(path, ")"), "::")
	scope := visScope{}
	i := 0
	switch segs[0] {
	case "crate":
		scope.ups, i = visAboveRoot, 1
	case "self":
		i = 1
	case "super":
		for i < len(segs) && segs[i] == "super" {
			scope.ups++
			i++
		}
	default:
		return visScope{}, false
	}
	for _, seg := range segs[i:] {
		if seg == "" || seg == "super" || seg == "self" || seg == "crate" {
			return visScope{}, false
		}
	}
	scope.suffix = strings.Join(segs[i:], "::")
	return scope, true
}

// visScopeSubset reports whether scope a is contained in scope b, or
// certainly is not, or the comparison is undetermined without knowing
// the module names between the two anchors.
func visScopeSubset(a, b visScope) int {
	// An exact crate-root anchor and a finite ancestor anchor with no
	// suffix can coincide — pub(super) is pub(crate) for an item in a
	// direct child of the root, private is pub(crate) at the root
	// itself — so neither containment is certain between them.
	if a.suffix == "" && b.suffix == "" && (a.ups == visAboveRoot) != (b.ups == visAboveRoot) {
		return visSubsetUnknown
	}
	if b.suffix == "" {
		if a.ups <= b.ups {
			return visSubsetYes
		}
		return visSubsetNo
	}
	if a.ups == b.ups {
		if a.suffix == b.suffix || strings.HasPrefix(a.suffix, b.suffix+"::") {
			return visSubsetYes
		}
		return visSubsetNo
	}
	if a.ups > b.ups {
		return visSubsetNo
	}
	return visSubsetUnknown
}

func classifyVisibility(oldVis, newVis string) string {
	oldVis, newVis = normalizeVisibility(oldVis), normalizeVisibility(newVis)
	if oldVis == newVis {
		return ""
	}
	if oldVis == "pub(scoped)" || newVis == "pub(scoped)" {
		// pub covers every scoped form; no other direction is certain.
		switch {
		case newVis == "pub":
			return "widened"
		case oldVis == "pub":
			return "narrowed"
		default:
			return "changed"
		}
	}
	if newVis == "pub" {
		return "widened"
	}
	if oldVis == "pub" {
		return "narrowed"
	}
	oldScope, oldOK := parseVisScope(oldVis)
	newScope, newOK := parseVisScope(newVis)
	if !oldOK || !newOK {
		return "changed"
	}
	newInOld := visScopeSubset(newScope, oldScope)
	oldInNew := visScopeSubset(oldScope, newScope)
	switch {
	case newInOld == visSubsetYes && oldInNew == visSubsetYes:
		return "" // different spellings, same resolved scope
	case newInOld == visSubsetYes && oldInNew == visSubsetNo:
		return "narrowed"
	case oldInNew == visSubsetYes && newInOld == visSubsetNo:
		return "widened"
	default:
		return "changed"
	}
}

func (r *VerifyResult) checkRustShape(g graph.Reader, n *graph.Node, proposal string) {
	kind, _ := n.Meta["type_flavor"].(string)
	incomplete := func(detail string) {
		r.addUnknown(fmt.Sprintf("%s: Rust shape verification incomplete: %s; review constructions and patterns with relations.references on %s", n.ID, detail, n.ID))
	}
	if kind != "struct" && kind != "enum" {
		incomplete("indexed type is not a known struct or enum")
		return
	}
	decl, ok := rustshape.Parse(proposal, kind, n.Name)
	if !ok {
		incomplete(fmt.Sprintf("expected one complete %s %s declaration without cfg-dependent members", kind, n.Name))
		return
	}
	if n.Meta["rust_decl_hash"] == decl.Digest {
		return // Identical declaration; no site can be broken by this proposal.
	}

	var check rustShapeCheck
	visDir, visNote := itemVisibilityChange(n, decl.Visibility)
	incoming := g.GetInEdges(n.ID)
	members := rustShapeMembers(g, map[string][]*graph.Edge{n.ID: incoming})
	if kind == "struct" {
		check.payload(n, decl.Payload, members, incoming, "")
	} else {
		check.enum(g, n, decl.Variants, members)
	}
	// Shape facts can disprove compatibility but cannot prove it for a
	// changed declaration: e.g. macro expansions and unbound uses are absent.
	if len(check.sites) == MaxVerifiedCallers {
		check.notes = append(check.notes, fmt.Sprintf("at most %d conflicts are reported", MaxVerifiedCallers))
	}
	if visNote != "" {
		// Visibility-only means the item-visibility-stripped forms
		// match (generics, bounds and attributes included) and no
		// other proven change was found. It is still reported as
		// unverified below: narrowing must never read as safe, and
		// shape facts never prove a change safe.
		noVis, _ := n.Meta["rust_no_vis_hash"].(string)
		visibilityOnly := noVis != "" && noVis == decl.NoVisDigest && !check.otherChanges && len(check.sites) == 0
		if visibilityOnly {
			category := "scope-undetermined"
			if visDir == "widened" || visDir == "narrowed" {
				category = visDir + " only"
			}
			visNote = "visibility-only change (" + category + "): " + visNote
		}
		onlyNote := len(check.notes) == 0 && len(check.sites) == 0
		check.notes = append(check.notes, visNote)
		if onlyNote && !visibilityOnly && noVis != "" && noVis != decl.NoVisDigest {
			// The stripped forms differ, so something beyond the
			// modifier moved (generics, bounds, attributes, …)
			// even though no field change was proven; say so
			// instead of letting the visibility line read as the
			// whole change.
			check.notes = append(check.notes, "other declaration text changed (generics, bounds or attributes)")
		}
	}
	if len(check.notes) == 0 {
		check.notes = append(check.notes, "no proven field or variant changes; types, visibility and bounds may differ")
	}
	slices.Sort(check.notes)
	incomplete(strings.Join(check.notes, "; ") + "; only indexed uses are covered")
	if len(check.sites) == 0 {
		return
	}
	ids := make([]string, len(check.sites))
	for i, site := range check.sites {
		ids[i] = site.SymbolID
	}
	owners := g.GetNodesByIDs(ids)
	for _, v := range check.sites {
		if owner := owners[v.SymbolID]; owner != nil {
			v.Name, v.RepoPrefix = owner.Name, owner.RepoPrefix
			if v.FilePath == "" {
				v.FilePath = owner.FilePath
			}
			r.Violations = append(r.Violations, v)
		}
	}
}

// Follow membership in batches, never by a repository-wide field/variant
// name. A payload named Data in another enum must not contribute any sites.
func rustShapeMembers(g graph.Reader, incoming map[string][]*graph.Edge) map[string]*graph.Node {
	var ids []string
	for _, edges := range incoming {
		for _, e := range edges {
			if e.Kind == graph.EdgeMemberOf {
				ids = append(ids, e.From)
			}
		}
	}
	return g.GetNodesByIDs(ids)
}

func (c *rustShapeCheck) enum(g graph.Reader, n *graph.Node, proposed map[string]rustshape.Payload, members map[string]*graph.Node) {
	variants := make(map[string]*graph.Node)
	var ids []string
	for _, m := range members {
		if m.Kind == graph.KindVariable && m.Meta["kind"] == "enum_variant" {
			variants[m.Name] = m
			ids = append(ids, m.ID)
		}
	}
	var added []string
	for name := range proposed {
		if variants[name] == nil {
			added = append(added, name)
		}
	}
	addition := ""
	if len(added) != 0 {
		c.otherChanges = true
		slices.Sort(added)
		addition = "added variant " + strings.Join(added, ", ") + " in " + n.ID
		c.notes = append(c.notes, addition+"; check match exhaustiveness")
	}
	incoming := g.GetInEdgesByNodeIDs(ids)
	fields := rustShapeMembers(g, incoming)
	for _, name := range slices.Sorted(maps.Keys(variants)) {
		v := variants[name]
		payload, exists := proposed[name]
		if !exists {
			c.otherChanges = true
			c.notes = append(c.notes, "removed variant "+v.ID)
		}
		for _, e := range incoming[v.ID] {
			if e.Kind != graph.EdgeReferences {
				continue
			}
			if !exists {
				roles, _ := e.Meta["rust_site"].(string)
				if roles == "" {
					roles = "reference"
				}
				for role := range strings.FieldsSeq(roles) {
					c.record(e, e.Line, role, "uses removed variant "+v.ID)
				}
			}
			if text, ok := e.Meta["rust_match"].(string); ok && addition != "" {
				line, _ := strconv.Atoi(text)
				c.record(e, line, "match", "does not cover "+addition)
			}
		}
		if exists {
			c.payload(v, payload, fields, incoming[v.ID], "variant ")
		}
	}
}

func (c *rustShapeCheck) payload(n *graph.Node, proposed rustshape.Payload, members map[string]*graph.Node, incoming []*graph.Edge, prefix string) {
	id := prefix + n.ID
	oldForm, _ := n.Meta["rust_payload"].(string)
	var formChange string
	if oldForm != "" && oldForm != proposed.Form {
		formChange = fmt.Sprintf("%s payload changed from %s to %s", id, oldForm, proposed.Form)
		c.notes = append(c.notes, formChange)
		c.otherChanges = true
	}
	// Tuple slots are fields named by position in both the graph and
	// the proposal, so the field diff below covers them: an unchanged
	// slot is equal, a retyped slot is a type needs-review note, and
	// neither is a removal. Across a tuple-to-tuple arity change that
	// diff would invent added/removed slots, so it is skipped there
	// and the form change above carries the finding; across other
	// form changes (tuple to named, unit to named, …) the added and
	// removed named fields are real and stay in the diff.
	oldFields := make(map[string]string)
	for _, e := range incoming {
		if e.Kind == graph.EdgeMemberOf {
			if f := members[e.From]; f != nil && f.Kind == graph.KindField {
				oldFields[f.Name], _ = f.Meta["field_type"].(string)
			}
		}
	}
	var added, removed []string
	bothTuples := strings.HasPrefix(oldForm, "tuple/") && strings.HasPrefix(proposed.Form, "tuple/")
	if formChange == "" || !bothTuples {
		for name, typ := range proposed.Fields {
			old, exists := oldFields[name]
			if !exists {
				added = append(added, name)
				c.notes = append(c.notes, id+" added required field "+name)
				continue
			}
			if old != typ && !rustshape.TypeTextEqual(old, typ) {
				c.otherChanges = true
				c.notes = append(c.notes, fmt.Sprintf("%s field %s type needs review: %s -> %s", id, name, old, typ))
			}
		}
		for name := range oldFields {
			if _, ok := proposed.Fields[name]; !ok {
				removed = append(removed, name)
				c.notes = append(c.notes, id+" removed field "+name)
			}
		}
	}
	if len(added)+len(removed) > 0 {
		c.otherChanges = true
	}
	if len(added)+len(removed) == 0 && formChange == "" {
		return
	}
	slices.Sort(added)
	slices.Sort(removed)
	unknown := false
	for _, e := range incoming {
		if e.Kind != graph.EdgeInstantiates && e.Kind != graph.EdgeReferences {
			continue
		}
		roles, _ := e.Meta["rust_site"].(string)
		if roles == "" {
			// An instantiation alone could be Shape::new(). On current indexes
			// give a location only for an actual literal without a proven binding.
			if !unknown && e.Kind == graph.EdgeInstantiates && !e.IsSpeculative() {
				switch {
				case oldForm == "":
					c.notes = append(c.notes, fmt.Sprintf("reindex to classify possible construction at %s:%d", e.FilePath, e.Line))
				case e.Meta["rust_unclassified_literal"] == true:
					c.notes = append(c.notes, fmt.Sprintf("check binding of unclassified literal at %s:%d", e.FilePath, e.Line))
				default:
					continue
				}
				unknown = true
			}
			continue
		}
		for role := range strings.FieldsSeq(roles) {
			fieldsKey, restKey := "rust_fields", "rust_rest"
			if role == "pattern" {
				fieldsKey, restKey = "rust_pattern_fields", "rust_pattern_rest"
			}
			rest := e.Meta[restKey] == true
			if formChange != "" {
				if !rest {
					c.record(e, e.Line, role, formChange)
				}
				continue
			}
			fields, _ := e.Meta[fieldsKey].(string)
			used := strings.Fields(fields)
			if !rest {
				for _, name := range added {
					if !slices.Contains(used, name) {
						c.record(e, e.Line, role, "missing required field "+name+" of "+id)
					}
				}
			}
			for _, name := range removed {
				if slices.Contains(used, name) {
					c.record(e, e.Line, role, "names removed field "+name+" of "+id)
				}
			}
		}
	}
}

func (c *rustShapeCheck) record(e *graph.Edge, line int, role, reason string) {
	if e.IsSpeculative() || e.Provisional || e.NameOnly || e.Origin == graph.OriginTextMatched || len(c.sites) >= MaxVerifiedCallers {
		return
	}
	c.sites = append(c.sites, ContractViolation{
		SymbolID: e.From, FilePath: e.FilePath, Line: line, Kind: "rust_" + role,
		Description: fmt.Sprintf("%s at line %d: %s", role, line, reason),
	})
}
