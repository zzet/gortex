package resolver

import (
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

// rustTraitObjectField extracts a single named trait object from a declared
// field type. It returns the trait name and the wrapper kind. It leaves
// multi-bound and generic trait objects unresolved.
func rustTraitObjectField(raw string) (string, rustTraitObjectKind) {
	raw = strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(raw, "&"):
		rest := strings.TrimSpace(strings.TrimPrefix(raw, "&"))
		rest = strings.TrimPrefix(rest, "mut ")
		rest = strings.TrimSpace(rest)
		if strings.HasPrefix(rest, "'") {
			if i := strings.IndexByte(rest, ' '); i >= 0 {
				rest = strings.TrimSpace(rest[i+1:])
			} else {
				return "", rustTraitObjectNone
			}
		}
		if strings.HasPrefix(rest, "dyn ") {
			return strings.TrimSpace(strings.TrimPrefix(rest, "dyn ")), rustTraitObjectReference
		}
		return "", rustTraitObjectNone
	case strings.HasPrefix(raw, "Arc<") && strings.HasSuffix(raw, ">"):
		inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(raw, "Arc<"), ">"))
		if !strings.HasPrefix(inner, "dyn ") || strings.Contains(inner, " + ") {
			return "", rustTraitObjectNone
		}
		return strings.TrimSpace(strings.TrimPrefix(inner, "dyn ")), rustTraitObjectArc
	}
	return "", rustTraitObjectNone
}

func (idx *rustScopeIndex) borrowedFieldTraitMethod(g graph.Reader, e *graph.Edge, caller *graph.Node) string {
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
	traitName, kind := rustTraitObjectField(raw)
	if traitName == "" || normalizeRustTraitIdentifier(traitName) != traitName {
		return ""
	}
	name := selectorCallName(e.To)
	if kind == rustTraitObjectArc && rustIsArcInherentOrStdMethod(name) {
		return ""
	}
	// A method implemented on the wrapper itself (for example on
	// `Arc<dyn Trait>`) is resolved before autoderef to the trait object,
	// so it competes with the trait declaration. Indexed under the verbatim
	// receiver and its base name.
	if kind == rustTraitObjectArc {
		for _, key := range rustOwnerLookupKeys(strings.TrimSpace(raw)) {
			for _, method := range idx.methodsByOwner[rustOwnerKey{repo: caller.RepoPrefix, owner: key}] {
				if method.Name == name && method.Meta["trait_decl"] != "true" {
					return ""
				}
			}
		}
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
	return target
}

// rustIsArcInherentOrStdMethod reports methods that would resolve on the Arc
// wrapper itself (its inherent API or the standard blanket traits Arc takes
// part in) rather than through autoderef to the trait object.
func rustIsArcInherentOrStdMethod(name string) bool {
	switch name {
	case "as_ptr", "as_ptr_range", "as_ssize", "assume_init", "clone", "clone_from", "cmp", "decrement_strong_count",
		"deref", "downgrade", "eq", "fmt", "from_raw", "from_raw_parts", "from_raw_parts_uninit", "ge",
		"get_mut", "get_mut_unchecked", "gt", "hash", "increment_strong_count", "into", "into_inner", "into_raw",
		"into_raw_parts", "le", "leak", "lt", "make_mut", "ne", "new", "new_cyclic", "new_uninit", "new_zeroed",
		"partial_cmp", "pin", "poll", "poll_next", "ptr_eq", "strong_count", "to_owned", "to_string", "try_into",
		"try_new", "try_new_uninit", "try_new_zeroed", "try_pin", "try_unwrap", "type_id", "weak_count":
		return true
	}
	return false
}
