package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const rustAssertedFieldVia = "rust_assert_field"

func rustAssertedFieldCandidate(e graph.FrameworkCensusEdge) bool {
	return e.Via == rustAssertedFieldVia
}

func resolveRustAssertedFields(g graph.Store, cands *frameworkPassCandidates) int {
	stream := g.EdgesByKind(graph.EdgeReferences)
	if cands != nil {
		stream = frameworkEdgeSeq(cands.refs)
	}
	var aliases *rustTypeAliasIndex
	aliasesBuilt := false
	var batch []graph.EdgeReindex
	for e := range stream {
		if e == nil || e.Meta["via"] != rustAssertedFieldVia {
			continue
		}
		path, _ := e.Meta["rust_field_path"].(string)
		caller := g.GetNode(e.From)
		if path == "" || caller == nil || caller.Language != "rust" {
			continue
		}
		if !aliasesBuilt {
			aliasesBuilt = true
			// Use the original use spelling for this proof, not a generic
			// import edge's rewritten destination.
			aliases = newRustTypeAliasIndexWithPath(g, func(edge *graph.Edge) string {
				if raw, _ := edge.Meta["rust_source_use_path"].(string); raw != "" {
					return normalizeRustUsePath(raw)
				}
				return rustUsePathFromEdge(edge)
			})
		}
		// Recheck previously bound references too: an intermediate field or
		// return declaration can change while the assertion file is untouched.
		to, origin, confidence := "unresolved::rust_assert_field/"+path, "", 0.0
		if field := resolveRustAssertedFieldPath(g, aliases, caller, path); field != nil {
			to, origin, confidence = field.ID, graph.OriginASTResolved, 0.9
		}
		if e.To == to && e.Origin == origin && e.Confidence == confidence {
			continue
		}
		oldTo := e.To
		e.To, e.Origin, e.Confidence = to, origin, confidence
		e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, confidence)
		batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
	}
	if len(batch) > 0 {
		g.ReindexEdges(batch)
	}
	return len(batch)
}

func resolveRustAssertedFieldPath(g graph.Store, aliases *rustTypeAliasIndex, caller *graph.Node, path string) *graph.Node {
	hops := strings.Split(path, "/")
	if len(hops) < 2 || len(hops) > 14 {
		return nil
	}
	site, raw := caller, hops[0]
	async := false
	for i, hop := range hops[1:] {
		if hop == "async" && i == 0 {
			async = true
			continue
		}
		if hop == "await" && async {
			async = false
			continue
		}
		if async {
			return nil
		}
		kind, name, ok := strings.Cut(hop, ":")
		if !ok || name == "" {
			return nil
		}
		if kind == "method" && (name == "expect" || name == "unwrap") {
			// Only peel the prelude Option supported by this pass.
			inner, ok := strings.CutPrefix(raw, "Option<")
			inner, closed := strings.CutSuffix(inner, ">")
			imported := false
			if aliases != nil {
				_, imported = aliases.local[rustAliasKey{repo: site.RepoPrefix, file: site.FilePath, name: "Option"}]
			}
			if !ok || !closed || imported || strings.ContainsAny(inner, "<>,") ||
				rustOptionNameDeclared(g, site) {
				return nil
			}
			raw = strings.TrimSpace(inner)
			continue
		}
		owner := rustNamedTypeInScope(g, aliases, site, raw)
		if owner == nil || owner.Meta["type_flavor"] != "struct" {
			return nil
		}
		switch kind {
		case "field":
			field := g.GetNode(owner.ID + "." + name)
			if field == nil || field.Kind != graph.KindField {
				return nil
			}
			if i == len(hops)-2 {
				return field
			}
			site = field
			raw, _ = field.Meta["field_type"].(string)
		case "method":
			method := rustAssertedFieldMethod(g, owner, name)
			if method == nil {
				return nil
			}
			async, _ = method.Meta["is_async"].(bool)
			raw, _ = method.Meta["rust_field_return"].(string)
			site = method
		default:
			return nil
		}
	}
	return nil
}

// Reject Option declared anywhere in the same crate. This is intentionally
// conservative: a duplicate or an inline module must not restore prelude credit.
func rustOptionNameDeclared(g graph.Store, site *graph.Node) bool {
	crate := rustCrateOf(site.FilePath)
	for _, n := range g.FindNodesByNameInRepo("Option", site.RepoPrefix) {
		if n != nil && n.Language == "rust" && n.Kind == graph.KindType && rustCrateOf(n.FilePath) == crate {
			return true
		}
	}
	return false
}

func rustAssertedFieldMethod(g graph.Store, owner *graph.Node, name string) *graph.Node {
	var match *graph.Node
	for _, e := range graph.InEdgesByNodeIDsOfKinds(g, []string{owner.ID}, []graph.EdgeKind{graph.EdgeMemberOf})[owner.ID] {
		if e == nil || e.Kind != graph.EdgeMemberOf {
			continue
		}
		method := g.GetNode(e.From)
		if method == nil || method.Kind != graph.KindMethod || method.Name != name || method.Language != "rust" {
			continue
		}
		if match != nil && match.ID != method.ID {
			return nil
		}
		match = method
	}
	if match != nil {
		for _, edge := range g.GetOutEdges(match.ID) {
			if edge.Kind == graph.EdgeOverrides { // trait dispatch is not a proof here
				return nil
			}
		}
	}
	return match
}
