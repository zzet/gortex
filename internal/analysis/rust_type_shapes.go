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
	} else if proposed.Tuple != "" && n.Meta["rust_tuple"] != proposed.Tuple {
		c.notes = append(c.notes, id+" tuple field types need review")
	}
	oldFields := make(map[string]string)
	for _, e := range incoming {
		if e.Kind == graph.EdgeMemberOf {
			if f := members[e.From]; f != nil && f.Kind == graph.KindField {
				oldFields[f.Name], _ = f.Meta["field_type"].(string)
			}
		}
	}
	var added, removed []string
	for name, typ := range proposed.Fields {
		if old, exists := oldFields[name]; !exists {
			added = append(added, name)
			c.notes = append(c.notes, id+" added required field "+name)
		} else if old != typ {
			c.notes = append(c.notes, fmt.Sprintf("%s field %s type needs review: %s -> %s", id, name, old, typ))
		}
	}
	for name := range oldFields {
		if _, ok := proposed.Fields[name]; !ok {
			removed = append(removed, name)
			c.notes = append(c.notes, id+" removed field "+name)
		}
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
