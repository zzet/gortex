package resolver

import (
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const rustVariantPrefix = "rust_variant::"
const rustStructPrefix = "rust_struct::"
const rustAbsoluteImport = "!absolute"

var rustAbsoluteUseGroupItem = regexp.MustCompile(`([,{]\s*)::`)

func rustVariantReferenceCandidate(e graph.FrameworkCensusEdge) bool {
	name := graph.UnresolvedName(e.To)
	return strings.HasPrefix(name, rustVariantPrefix) || strings.HasPrefix(name, rustStructPrefix)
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
		path, isStruct := strings.CutPrefix(name, rustStructPrefix)
		var member string
		if !isStruct {
			qualified, ok := strings.CutPrefix(name, rustVariantPrefix)
			i := strings.LastIndex(qualified, "::")
			if !ok || i < 0 {
				continue
			}
			path, member = qualified[:i], qualified[i+2:]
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
		target := rustNamedTypeInScope(g, aliases, caller, path)
		if target == nil || (isStruct && target.Meta["type_flavor"] != "struct") {
			continue
		}
		if !isStruct {
			variant, field, _ := strings.Cut(member, ".")
			target = g.GetNode(target.ID + "." + variant)
			if target == nil || target.Kind != graph.KindVariable || target.Meta["kind"] != "enum_variant" {
				continue
			}
			if field != "" {
				target = g.GetNode(target.ID + "." + field)
				if target == nil || target.Kind != graph.KindField {
					continue
				}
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
