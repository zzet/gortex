package resolver

import (
	"maps"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const rustVariantPrefix = "rust_variant::"
const rustVariantEnumPrefix = "rust_variant_enum::"
const rustStructPrefix = "rust_struct::"
const rustAbsoluteImport = "!absolute"

var rustAbsoluteUseGroupItem = regexp.MustCompile(`([,{]\s*)::`)

func rustVariantReferenceCandidate(e graph.FrameworkCensusEdge) bool {
	name := graph.UnresolvedName(e.To)
	return strings.HasPrefix(name, rustVariantPrefix) || strings.HasPrefix(name, rustVariantEnumPrefix) || strings.HasPrefix(name, rustStructPrefix)
}

func resolveRustVariantReferences(g graph.Store, cands *frameworkPassCandidates, mounts *rustMountFiles) int {
	stream := g.EdgesByKind(graph.EdgeReferences)
	if cands != nil {
		stream = frameworkEdgeSeq(cands.refs)
	}
	var batch []graph.EdgeReindex
	var aliases *rustTypeAliasIndex
	aliasesBuilt := false
	written := rustWrittenTypes{g: g}
	for e := range stream {
		if e == nil || mounts.collect(e) {
			continue
		}
		name := graph.UnresolvedName(e.To)
		path, isStruct := strings.CutPrefix(name, rustStructPrefix)
		isEnum := false
		var member string
		if !isStruct && strings.HasPrefix(name, rustVariantEnumPrefix) {
			isEnum = true
			path = strings.TrimPrefix(name, rustVariantEnumPrefix)
		} else if !isStruct {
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
		inferred := false
		if target == nil {
			target, inferred = written.owner(e, caller, path, isEnum || isStruct)
		}
		if target == nil || (isStruct && target.Meta["type_flavor"] != "struct") {
			continue
		}
		if isEnum {
			if target.Kind != graph.KindType {
				continue
			}
		} else if !isStruct {
			variant, field, _ := strings.Cut(member, ".")
			owner := target
			target = g.GetNode(owner.ID + "." + variant)
			if target == nil || target.Kind != graph.KindVariable || target.Meta["kind"] != "enum_variant" {
				// A capitalized Type::MEMBER may be an associated const or
				// static rather than a variant; bind it there instead.
				if field != "" {
					continue
				}
				memberNode := g.GetNode(owner.ID + "." + variant)
				if memberNode == nil || (memberNode.Kind != graph.KindConstant && (memberNode.Kind != graph.KindVariable || memberNode.Meta["kind"] == "enum_variant")) {
					continue
				}
				target = memberNode
			}
			if field != "" && target.Meta["kind"] == "enum_variant" {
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
		if inferred {
			e.Origin, e.Confidence = graph.OriginASTInferred, 0.7
		}
		e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
		batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
	}
	resolved := len(batch)
	if resolved > 0 {
		g.ReindexEdges(withRustShapeSiteUpdates(g, batch))
	}
	// Imported variants (bare, aliased, globbed or cross-crate) are a
	// separate pass over the same candidate stream, after the shape
	// logic above has had first claim on every lead it can prove.
	resolved += resolveRustImportedVariantReferences(g, cands)
	return resolved
}

// rustWrittenTypes finds a type by its written path through modules and
// re-exports, for paths that don't name the declaring module.
type rustWrittenTypes struct {
	g      graph.Store
	shared rustCargoProviders
}

func (w *rustWrittenTypes) owner(e *graph.Edge, caller *graph.Node, raw string, whole bool) (*graph.Node, bool) {
	if expanded, _ := e.Meta["rust_value_path"].(string); expanded != "" {
		raw = expanded
		if !whole {
			raw = raw[:max(strings.LastIndex(raw, "::"), 0)]
		}
	}
	l := rustValueLookup{get: w.g.GetNode, nodes: w.g.GetFileNodes, out: w.g.GetOutEdges, shared: &w.shared, repo: caller.RepoPrefix, kind: e.Kind, typeRef: true}
	l.library = func(file, name string) string {
		entry, _ := w.shared.lookup(l.get, caller.RepoPrefix, file, name)
		return entry
	}
	target := l.choose(e, caller, raw, func(head, item string) *graph.Node {
		if entry := l.library(caller.FilePath, head); entry != "" {
			return l.fromRoot(entry, item, true)
		}
		return nil
	})
	if target != nil || e.Meta["rust_value_globs"] != nil {
		return target, false
	}
	return l.onlyBelow(caller, raw, func(name string) []*graph.Node {
		return w.g.FindNodesByNameInRepo(name, caller.RepoPrefix)
	}), true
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
