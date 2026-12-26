package resolver

import (
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const rustVariantPrefix = "rust_variant::"
const rustAbsoluteImport = "!absolute"

var rustAbsoluteUseGroupItem = regexp.MustCompile(`([,{]\s*)::`)

func rustVariantReferenceCandidate(e graph.FrameworkCensusEdge) bool {
	return strings.HasPrefix(graph.UnresolvedName(e.To), rustVariantPrefix)
}

func resolveRustVariantReferences(g graph.Store, cands *frameworkPassCandidates) int {
	stream := g.EdgesByKind(graph.EdgeReferences)
	if cands != nil {
		stream = frameworkEdgeSeq(cands.refs)
	}
	var batch []graph.EdgeReindex
	var aliases *rustTypeAliasIndex
	var imported *rustVariantImported
	built := false
	bind := func(e *graph.Edge, target *graph.Node) {
		oldTo := e.To
		e.To = target.ID
		e.Origin = graph.OriginASTResolved
		e.Confidence = 0.9
		e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
		batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
	}
	for e := range stream {
		if e == nil {
			continue
		}
		path, ok := strings.CutPrefix(graph.UnresolvedName(e.To), rustVariantPrefix)
		if !ok {
			continue
		}
		caller := g.GetNode(e.From)
		if caller == nil || caller.Language != "rust" {
			continue
		}
		if !built {
			built = true
			// These references need the original import spelling even when
			// the generic import resolver has already rewritten the edge.
			// Keep the evidence local to this pass: it does not change how
			// existing Rust call edges choose their receivers.
			aliases = newRustTypeAliasIndexWithPath(g, rustVariantImportEvidence)
			imported = newRustVariantImported(g, cands, aliases)
		}
		i := strings.LastIndex(path, "::")
		if i < 0 {
			// A bare imported variant: the spelling alone names no
			// owner, so the import evidence has to supply it.
			if target := imported.targetFor(caller, path); target != nil {
				bind(e, target)
			}
			continue
		}
		owner := rustNamedTypeInScope(g, aliases, caller, path[:i])
		if owner == nil {
			if target := imported.targetFor(caller, path); target != nil {
				bind(e, target)
			}
			continue
		}
		variant, field, _ := strings.Cut(path[i+2:], ".")
		variantNode := g.GetNode(owner.ID + "." + variant)
		if variantNode == nil || variantNode.Kind != graph.KindVariable || variantNode.Meta["kind"] != "enum_variant" {
			continue
		}
		target := variantNode
		if field != "" {
			target = g.GetNode(variantNode.ID + "." + field)
			if target == nil || target.Kind != graph.KindField {
				continue
			}
		}
		bind(e, target)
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
