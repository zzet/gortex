package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A shared trait object field dispatches through the trait declaration. Use
// the declaration, never a particular impl. Two shapes are supported: a
// borrowed `&dyn Trait` and `Arc<dyn Trait>`. Calling through the Arc
// autoderefs to the trait object, but Arc's own inherent methods and any
// blanket/std trait methods it participates in are resolved first, so they
// never count as proof of the local trait.
type rustTraitObjectKind int

const (
	rustTraitObjectNone rustTraitObjectKind = iota
	rustTraitObjectReference
	rustTraitObjectArc
)

// rustTraitObjectField extracts a shared reference or a single principal trait
// in a standard Arc. Extra Arc bounds may only name unshadowed auto traits.
func (idx *rustScopeIndex) rustTraitObjectField(g graph.Reader, field *graph.Node, raw string) (string, rustTraitObjectKind) {
	raw = strings.TrimSpace(raw)
	if rest, ref := strings.CutPrefix(raw, "&"); ref {
		parts := strings.Fields(rest)
		if len(parts) != 0 && strings.HasPrefix(parts[0], "'") {
			parts = parts[1:]
		}
		if len(parts) == 2 && parts[0] == "dyn" {
			return parts[1], rustTraitObjectReference
		}
		return "", rustTraitObjectNone
	}
	wrapper, inner, ok := strings.Cut(raw, "<")
	if !ok || !strings.HasSuffix(inner, ">") {
		return "", rustTraitObjectNone
	}
	wrapper = strings.TrimSpace(wrapper)
	if !rustStandardArcPath(wrapper) {
		if idx.typeAliases == nil || normalizeRustTraitIdentifier(wrapper) != wrapper {
			return "", rustTraitObjectNone
		}
		// Prove the spelling with an explicit use in this file. A local
		// homonym, arbitrary re-export, or type alias is not proof.
		entry := idx.typeAliases.rootUses[rustAliasKey{repo: field.RepoPrefix, file: field.FilePath, name: wrapper}]
		if entry.ambiguous || !rustStandardArcPath(entry.source) {
			return "", rustTraitObjectNone
		}
		if g.GetNode(field.FilePath+"::"+wrapper) != nil {
			return "", rustTraitObjectNone
		}
	}
	bounds := strings.Split(strings.TrimSuffix(inner, ">"), "+")
	principal := strings.Fields(bounds[0])
	if len(principal) != 2 || principal[0] != "dyn" {
		return "", rustTraitObjectNone
	}
	for _, bound := range bounds[1:] {
		bound = strings.TrimSpace(bound)
		switch strings.TrimPrefix(bound, "::") {
		case "std::marker::Send", "std::marker::Sync", "core::marker::Send", "core::marker::Sync":
		case "Send", "Sync":
			if g.GetNode(field.FilePath+"::"+bound) != nil {
				return "", rustTraitObjectNone
			}
			if idx.typeAliases != nil {
				if _, imported := idx.typeAliases.rootUses[rustAliasKey{repo: field.RepoPrefix, file: field.FilePath, name: bound}]; imported {
					return "", rustTraitObjectNone
				}
			}
		default:
			return "", rustTraitObjectNone
		}
	}
	return principal[1], rustTraitObjectArc
}

func rustStandardArcPath(path string) bool {
	switch strings.TrimPrefix(path, "::") {
	case "std::sync::Arc", "alloc::sync::Arc":
		return true
	default:
		return false
	}
}

func (idx *rustScopeIndex) borrowedFieldTraitMethod(g graph.Store, e *graph.Edge, caller *graph.Node) string {
	if idx.traitTargets == nil || caller.Meta["rust_file_root"] != true {
		return ""
	}
	expr, _ := e.Meta["rust_recv_expr"].(string)
	fieldName, ok := strings.CutPrefix(expr, "self.")
	if !ok || fieldName == "" || strings.Contains(fieldName, ".") {
		return ""
	}
	owner := rustBaseTypeName(nodeReceiverType(caller))
	if owner == "" || normalizeRustTraitIdentifier(owner) != owner {
		return ""
	}
	field := g.GetNode(caller.FilePath + "::" + owner + "." + fieldName)
	if field == nil || field.Kind != graph.KindField || field.Meta["rust_file_root"] != true || field.Meta["receiver"] != owner {
		return ""
	}
	raw, _ := field.Meta["field_type"].(string)
	traitName, kind := idx.rustTraitObjectField(g, field, raw)
	if traitName == "" || normalizeRustTraitIdentifier(traitName) != traitName {
		return ""
	}
	name := selectorCallName(e.To)
	if kind == rustTraitObjectArc && rustIsArcInherentOrStdMethod(name) {
		return ""
	}
	traitID := idx.traitTargets.resolve(caller, "self::"+traitName)
	trait := g.GetNode(traitID)
	if trait == nil || trait.FilePath != field.FilePath || trait.Meta["rust_file_root"] != true {
		return ""
	}
	// The extractor strips references and dyn from impl receivers. An
	// impl indexed under this owner can compete before dereferencing.
	for _, method := range idx.methodsByOwner[rustOwnerKey{repo: caller.RepoPrefix, owner: traitName}] {
		if method.Name == name && method.Meta["trait_decl"] != "true" {
			return ""
		}
	}
	var target string
	for _, method := range idx.traitMethodsByID[traitID] {
		if method.Name != name {
			continue
		}
		if target != "" && target != method.ID {
			return ""
		}
		target = method.ID
	}
	if kind == rustTraitObjectArc && target != "" && idx.rustArcHasCompetitor(g, caller, target, name, raw) {
		return ""
	}
	return target
}

func (idx *rustScopeIndex) rustArcHasCompetitor(g graph.Store, caller *graph.Node, target, name, raw string) bool {
	key := rustAliasKey{repo: caller.RepoPrefix, file: caller.FilePath}
	if idx.typeAliases != nil {
		if idx.typeAliases.opaqueUses[key] {
			return true
		}
		for _, use := range idx.typeAliases.uses[key] {
			if !idx.rustArcKnownImport(g, caller, use) {
				return true
			}
		}
	}
	wrapper, _, _ := strings.Cut(raw, "<")
	wrapper = strings.TrimSpace(wrapper)
	if idx.arcImplTraits == nil {
		idx.arcImplTraits = rustArcImplTraits(g, idx.typeAliases)
	}
	for _, method := range g.FindNodesByNameInRepo(name, caller.RepoPrefix) {
		if method.Language != "rust" || method.Kind != graph.KindMethod || method.ID == target {
			continue
		}
		owner := rustBaseTypeName(nodeReceiverType(method))
		if method.Meta["trait_decl"] == "true" {
			// A visible trait declaration with concrete impls alone cannot
			// compete at the wrapper. An impl that inherits its default can.
			if method.FilePath == caller.FilePath || idx.arcImplTraits[rustNameKey{repo: caller.RepoPrefix, name: owner}] {
				return true
			}
			continue
		}
		if owner == wrapper || rustUseBindingName(owner) == "Arc" || rustTypeParamPresent(method.Meta["type_params"], owner) {
			return true
		}
		if rustArcImportAlias(idx.typeAliases, method, owner) {
			return true
		}
	}
	return false
}

// An opaque named import may bring an extension trait into scope, regardless
// of its spelling. Accept standard Arc and directly indexed local traits; the
// latter are still subject to the wrapper/blanket impl checks above.
func (idx *rustScopeIndex) rustArcKnownImport(g graph.Reader, caller *graph.Node, use rustUseBinding) bool {
	if use.local == "_" {
		return false
	}
	if rustStandardArcPath(use.source) {
		return true
	}
	anchor, rest, ok := strings.Cut(use.source, "::")
	if !ok || (anchor != "self" && anchor != "crate") {
		return false
	}
	trait := g.GetNode(idx.traitTargets.resolve(caller, use.source))
	if trait == nil || trait.Meta["rust_file_root"] != true {
		return false
	}
	key := rustAliasKey{repo: caller.RepoPrefix, file: trait.FilePath}
	if idx.typeAliases.opaqueUses[key] {
		return false
	}
	key.name = trait.Name
	if _, rebound := idx.typeAliases.rootUses[key]; rebound {
		return false
	}
	if trait.FilePath == caller.FilePath {
		return rest == trait.Name
	}
	// File layout alone does not prove a module path: a #[path] or an
	// inline module can point elsewhere. Only follow a declared direct child.
	if base := path.Base(caller.FilePath); base != "lib.rs" && base != "main.rs" {
		return false
	}
	module, name, ok := strings.Cut(rest, "::")
	if !ok || name != trait.Name {
		return false
	}
	declaration := g.GetNode(caller.FilePath + "::" + module)
	if declaration == nil || declaration.Meta["rust_default_module_file"] != true {
		return false
	}
	stem := path.Join(path.Dir(caller.FilePath), module)
	flat, nested := stem+".rs", stem+"/mod.rs"
	return (trait.FilePath == flat && g.GetNode(nested) == nil) ||
		(trait.FilePath == nested && g.GetNode(flat) == nil)
}

func rustArcImplTraits(g graph.Store, aliases *rustTypeAliasIndex) map[rustNameKey]bool {
	out := map[rustNameKey]bool{}
	for _, file := range frameworkKindNodes(g, nil, graph.KindFile) {
		if file.Language != "rust" {
			continue
		}
		raw, _ := file.Meta["rust_trait_impl_receivers"].(string)
		for line := range strings.SplitSeq(raw, "\n") {
			trait, receiver, ok := strings.Cut(line, " ")
			if !ok {
				continue
			}
			if receiver == "*" || rustUseBindingName(receiver) == "Arc" || rustArcImportAlias(aliases, file, receiver) {
				out[rustNameKey{repo: file.RepoPrefix, name: trait}] = true
			}
		}
	}
	return out
}

func rustArcImportAlias(aliases *rustTypeAliasIndex, node *graph.Node, name string) bool {
	if aliases == nil {
		return false
	}
	for _, use := range aliases.uses[rustAliasKey{repo: node.RepoPrefix, file: node.FilePath}] {
		if use.local == name && rustStandardArcPath(use.source) {
			return true
		}
	}
	return false
}

// rustIsArcInherentOrStdMethod reports methods that would resolve on the Arc
// wrapper itself (its inherent API or the standard blanket traits Arc takes
// part in) rather than through autoderef to the trait object.
func rustIsArcInherentOrStdMethod(name string) bool {
	switch name {
	case "as_ptr", "as_ptr_range", "as_ref", "as_ssize", "assume_init", "borrow", "cause", "clamp", "clone", "clone_from", "cmp",
		"decrement_strong_count", "description",
		"deref", "downgrade", "eq", "fmt", "from_raw", "from_raw_parts", "from_raw_parts_uninit", "ge",
		"get_mut", "get_mut_unchecked", "gt", "hash", "increment_strong_count", "into", "into_inner", "into_raw",
		"into_raw_parts", "le", "leak", "lt", "make_mut", "max", "min", "ne", "new", "new_cyclic", "new_uninit", "new_zeroed",
		"partial_cmp", "pin", "poll", "poll_next", "ptr_eq", "source", "strong_count", "to_owned", "to_string", "try_into",
		"try_new", "try_new_uninit", "try_new_zeroed", "try_pin", "try_unwrap", "type_id", "weak_count":
		return true
	}
	return false
}
