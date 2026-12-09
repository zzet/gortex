package resolver

import (
	"path"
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
	aliasesBuilt := false
	for e := range stream {
		if e == nil {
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
		owner := rustVariantOwner(g, aliases, caller, path[:i])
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

func rustVariantOwner(g graph.Store, aliases *rustTypeAliasIndex, caller *graph.Node, raw string) *graph.Node {
	crate, module := rustTraitCrateAndModule(caller.FilePath)
	testRoot, integration := rustIntegrationTestRoot(caller.FilePath)
	if integration {
		crate, module = testRoot, ""
	}
	if aliases != nil {
		head, tail, qualified := strings.Cut(raw, "::")
		if binding, ok := aliases.local[rustAliasKey{repo: caller.RepoPrefix, file: caller.FilePath, name: head}]; ok {
			if binding.ambiguous {
				return nil
			}
			raw = binding.source
			if qualified {
				raw += "::" + tail
			}
			// Only explicit local qualifiers prove an import in a child module.
			// A bare head can instead name an external crate. Keep the child
			// module for self::; crate:: is normalised below.
			if module != "" && !strings.HasPrefix(raw, "self::") && !strings.HasPrefix(raw, "crate::") {
				return nil
			}
		}
	}
	if strings.HasPrefix(raw, rustAbsoluteImport+"::") {
		return nil
	}
	if integration {
		manifest := g.GetNode(path.Join(crate, "Cargo.toml"))
		if manifest == nil || manifest.RepoPrefix != caller.RepoPrefix {
			return nil
		}
		library, _ := manifest.Meta["cargo_library_name"].(string)
		remainder, found := strings.CutPrefix(raw, library+"::")
		if library == "" || !found {
			return nil
		}
		raw = remainder
		if aliases != nil && !strings.Contains(raw, "::") {
			if exported, ok := aliases.exported[rustExportAliasKey{repo: caller.RepoPrefix, crate: crate, name: raw}]; ok {
				if exported.ambiguous || exported.file != path.Join(crate, "src/lib.rs") {
					return nil
				}
				raw = exported.source
			}
		}
	}
	if unqualified, ok := strings.CutPrefix(raw, "crate::"); ok {
		raw = unqualified
		module = ""
	}
	raw = strings.TrimPrefix(raw, "self::")
	if module != "" {
		raw = module + "::" + raw
	}
	name := rustUseBindingName(raw)
	var owner *graph.Node
	for _, n := range g.FindNodesByNameInRepo(name, caller.RepoPrefix) {
		if n == nil || n.Kind != graph.KindType || n.Language != "rust" {
			continue
		}
		nodeCrate, nodeModule := rustTraitCrateAndModule(n.FilePath)
		if nodeCrate != crate {
			continue
		}
		exact := name
		if nodeModule != "" {
			exact = nodeModule + "::" + name
		}
		if raw != exact {
			continue
		}
		if owner != nil && owner.ID != n.ID {
			return nil
		}
		owner = n
	}
	return owner
}

func rustIntegrationTestRoot(file string) (string, bool) {
	if strings.Contains(file, "/src/") || strings.HasPrefix(file, "src/") {
		return "", false
	}
	if i := strings.LastIndex(file, "/tests/"); i >= 0 {
		return file[:i], true
	}
	return "", strings.HasPrefix(file, "tests/")
}
