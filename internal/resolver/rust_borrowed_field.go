package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A direct borrowed trait object has a declared dispatch boundary. Use the
// trait declaration, not a particular impl. Keep the proof in one source
// module: qualified imports, nested chains, and smart pointers need more
// information (for example an extension method may run before autoderef).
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
	// Do not strip the <...> of a generic bound: this is limited to one
	// named trait, with an optional lifetime on the reference itself.
	if !strings.HasPrefix(raw, "&") || strings.ContainsAny(raw, "<>+()") {
		return ""
	}
	bound := strings.Fields(rustBaseTypeName(raw))
	if len(bound) != 2 || bound[0] != "dyn" || normalizeRustTraitIdentifier(bound[1]) != bound[1] {
		return ""
	}
	traitID := idx.traitTargets.resolve(caller, "self::"+bound[1])
	trait := g.GetNode(traitID)
	if trait == nil || trait.FilePath != field.FilePath || trait.Meta["rust_file_root"] != true {
		return ""
	}
	name := selectorCallName(e.To)
	// The extractor strips references and dyn from impl receivers. An
	// impl indexed under this owner can compete before dereferencing.
	for _, method := range idx.methodsByOwner[rustOwnerKey{repo: caller.RepoPrefix, owner: bound[1]}] {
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
