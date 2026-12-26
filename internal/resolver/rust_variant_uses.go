package resolver

import (
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const rustVariantPrefix = "rust_variant::"
const rustVariantEnumPrefix = "rust_variant_enum::"
const rustAbsoluteImport = "!absolute"

var rustAbsoluteUseGroupItem = regexp.MustCompile(`([,{]\s*)::`)

func rustVariantReferenceCandidate(e graph.FrameworkCensusEdge) bool {
	name := graph.UnresolvedName(e.To)
	return strings.HasPrefix(name, rustVariantPrefix) || strings.HasPrefix(name, rustVariantEnumPrefix)
}

func resolveRustVariantReferences(g graph.Store, cands *frameworkPassCandidates) int {
	stream := g.EdgesByKind(graph.EdgeReferences)
	if cands != nil {
		stream = frameworkEdgeSeq(cands.refs)
	}
	var batch []graph.EdgeReindex
	var aliases *rustTypeAliasIndex
	aliasesBuilt := false
	for e := range stream {
		if e == nil {
			continue
		}
		name := graph.UnresolvedName(e.To)
		enumMode := strings.HasPrefix(name, rustVariantEnumPrefix)
		var path string
		var ok bool
		if enumMode {
			path, ok = strings.CutPrefix(name, rustVariantEnumPrefix)
		} else {
			path, ok = strings.CutPrefix(name, rustVariantPrefix)
		}
		if !ok {
			continue
		}
		caller := g.GetNode(e.From)
		if caller == nil || caller.Language != "rust" {
			continue
		}
		if !aliasesBuilt {
			// These references need the original import spelling even when
			// the generic import resolver has already rewritten the edge.
			// Keep the evidence local to this pass: it does not change how
			// existing Rust call edges choose their receivers.
			aliases = newRustTypeAliasIndexWithPath(g, rustVariantImportEvidence)
			aliasesBuilt = true
		}
		if enumMode {
			owner := rustNamedTypeInScope(g, aliases, caller, path)
			if owner == nil || owner.Kind != graph.KindType {
				continue
			}
			oldTo := e.To
			e.To = owner.ID
			e.Origin = graph.OriginASTResolved
			e.Confidence = 0.9
			e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
			batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
			continue
		}
		i := strings.LastIndex(path, "::")
		if i < 0 {
			continue
		}
		owner := rustNamedTypeInScope(g, aliases, caller, path[:i])
		if owner == nil {
			continue
		}
		variant, field, _ := strings.Cut(path[i+2:], ".")
		variantNode := g.GetNode(owner.ID + "." + variant)
		if variantNode == nil || variantNode.Kind != graph.KindVariable || variantNode.Meta["kind"] != "enum_variant" {
			// A capitalized Type::MEMBER may be an associated const or
			// static rather than a variant; bind it there instead of
			// leaving the claim the variant pass made unresolved.
			if field != "" {
				continue
			}
			member := g.GetNode(owner.ID + "." + variant)
			if member == nil || (member.Kind != graph.KindConstant && !(member.Kind == graph.KindVariable && member.Meta["kind"] != "enum_variant")) {
				continue
			}
			variantNode = member
		}
		target := variantNode
		if field != "" {
			target = g.GetNode(variantNode.ID + "." + field)
			if target == nil || target.Kind != graph.KindField {
				continue
			}
		}
		oldTo := e.To
		e.To = target.ID
		e.Origin = graph.OriginASTResolved
		e.Confidence = 0.9
		e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
		batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
	}
	if len(batch) > 0 {
		g.ReindexEdges(batch)
	}
	return len(batch)
}

func rustVariantImportEvidence(edge *graph.Edge) string {
	if edge.Meta["rust_use_non_root"] == true {
		return ""
	}
	raw, _ := edge.Meta["rust_source_use_path"].(string)
	raw = strings.TrimSpace(raw)
	// Keep absolute imports as shadowing evidence, without turning an
	// extern-prelude path into a same-named local module when normalised.
	if strings.HasPrefix(raw, "::") {
		raw = rustAbsoluteImport + raw
	}
	return rustAbsoluteUseGroupItem.ReplaceAllString(raw, "${1}"+rustAbsoluteImport+"::")
}
