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

func resolveRustVariantReferences(g graph.Store, cands *frameworkPassCandidates, mounts *rustMountFiles) int {
	stream := g.EdgesByKind(graph.EdgeReferences)
	if cands != nil {
		stream = frameworkEdgeSeq(cands.refs)
	}
	var batch []graph.EdgeReindex
	var aliases *rustTypeAliasIndex
	aliasesBuilt := false
	for e := range stream {
		if e == nil || mounts.collect(e) {
			continue
		}
		path, ok := strings.CutPrefix(graph.UnresolvedName(e.To), rustVariantPrefix)
		if !ok {
			continue
		}
		i := strings.LastIndex(path, "::")
		if i < 0 {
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
		owner := rustNamedTypeInScope(g, aliases, caller, path[:i])
		if owner == nil {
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
