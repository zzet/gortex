package resolver

import (
	"maps"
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
		if !built {
			built = true
			// These references need the original import spelling even when
			// the generic import resolver has already rewritten the edge.
			// Keep the evidence local to this pass: it does not change how
			// existing Rust call edges choose their receivers.
			aliases = newRustTypeAliasIndexWithPath(g, rustVariantImportEvidence)
			imported = newRustVariantImported(g, aliases)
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
		bind(e, target)
	}
	resolved := len(batch)
	if resolved > 0 {
		g.ReindexEdges(withRustShapeSiteUpdates(g, batch))
	}
	return resolved
}

// A type annotation and pattern can point to the same declaration on one
// line. Reindexing folds the moving reference into the stationary one, so
// copy the verified syntax to that row as well. Keep its original context.
func withRustShapeSiteUpdates(g graph.Store, batch []graph.EdgeReindex) []graph.EdgeReindex {
	var sites []graph.EdgeIdentity
	for _, move := range batch {
		if move.Edge.Meta["rust_site"] != nil {
			sites = append(sites, graph.EdgeIdentityFor(move.Edge))
		}
	}
	if len(sites) == 0 {
		return batch
	}
	byID := findFrameworkEdgesByIdentities(g, sites)
	updates := batch
	for id, old := range byID {
		merged := *old
		merged.Meta = maps.Clone(old.Meta)
		byID[id] = &merged
		updates = append(updates, graph.EdgeReindex{Edge: &merged, OldTo: old.To})
	}
	for _, move := range batch {
		e := move.Edge
		if e.Meta["rust_site"] == nil {
			continue
		}
		id := graph.EdgeIdentityFor(e)
		winner := byID[id]
		if winner == nil {
			// With no stationary row, the first mover wins. Two spellings
			// (e.g. an alias and a glob) can resolve to the same identity.
			byID[id] = e
			continue
		}
		if winner.Meta == nil {
			winner.Meta = maps.Clone(e.Meta)
			continue
		}
		prior := winner.Meta["rust_site"]
		for k, v := range e.Meta {
			if _, present := winner.Meta[k]; !present {
				winner.Meta[k] = v
			}
		}
		if prior != nil && prior != e.Meta["rust_site"] {
			winner.Meta["rust_site"] = "construction pattern"
		}
	}
	return updates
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
