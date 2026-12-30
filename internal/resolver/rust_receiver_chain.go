package resolver

import (
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Helpers for rustScopeIndex.resolveReceiverChain / fieldWalk: verbatim
// generic returns (Result<T,E>, Option<T>, Box<T>) are kept on method
// nodes as rust_return_raw and on field nodes as field_type, so a chain
// step can unwrap a wrapper from those declarations alone.

// rustStripRefTypeName strips a leading &, lifetime, and mut.
func rustStripRefTypeName(raw string) string {
	t := strings.TrimSpace(raw)
	t = strings.TrimPrefix(t, "&mut ")
	t = strings.TrimPrefix(t, "&")
	t = strings.TrimSpace(t)
	if strings.HasPrefix(t, "'") {
		if i := strings.IndexAny(t, " \t"); i >= 0 {
			t = strings.TrimSpace(t[i:])
			t = strings.TrimPrefix(t, "mut ")
			t = strings.TrimSpace(t)
		}
	}
	return t
}

// rustChainReturnRaw is the verbatim return type of a call/method node:
// the raw generic spelling when stamped, Self resolved to the owner,
// otherwise the stripped chain/return base.
func rustChainReturnRaw(method *graph.Node) string {
	if method == nil {
		return ""
	}
	if method.Meta["rust_returns_self"] == true {
		if t := nodeReceiverType(method); t != "" {
			return t
		}
	}
	if raw, _ := method.Meta["rust_return_raw"].(string); raw != "" && raw != "Self" {
		if rustStripRefTypeName(raw) == "Self" {
			return nodeReceiverType(method)
		}
		return raw
	}
	if owner, _ := method.Meta["rust_chain_return"].(string); owner != "" {
		return owner
	}
	owner, _ := method.Meta["return_type"].(string)
	if owner == "Self" {
		return nodeReceiverType(method)
	}
	return owner
}

func rustSplitTopLevelArgs(s string) []string {
	var out []string
	depth := 0
	last := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<', '(', '[', '{':
			depth++
		case '>', ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(s[last:i]))
				last = i + 1
			}
		}
	}
	if rest := strings.TrimSpace(s[last:]); rest != "" {
		out = append(out, rest)
	}
	return out
}

func rustGenericArgsOf(raw string) []string {
	start := strings.Index(raw, "<")
	if start < 0 {
		return nil
	}
	depth := 0
	for i := start; i < len(raw); i++ {
		switch raw[i] {
		case '<':
			depth++
		case '>':
			depth--
			if depth == 0 {
				return rustSplitTopLevelArgs(raw[start+1 : i])
			}
		}
	}
	return nil
}

func rustWrapperBase(raw string) string {
	base := rustBaseTypeName(raw)
	if i := strings.LastIndex(base, "::"); i >= 0 {
		base = base[i+2:]
	}
	return base
}

// rustWrapperInner returns the payload type of an Option<T> (ok) or
// Result<T, E> (err=false: T, err=true: E) from a verbatim declaration.
func rustWrapperInner(raw string, err bool) string {
	args := rustGenericArgsOf(raw)
	switch rustWrapperBase(raw) {
	case "Option":
		if !err && len(args) == 1 {
			return args[0]
		}
	case "Result":
		if err && len(args) >= 2 {
			return args[1]
		}
		if !err && len(args) >= 1 {
			return args[0]
		}
	}
	return ""
}

// rustDerefInner unwraps a single-argument smart pointer (Box/Rc/Arc).
func rustDerefInner(raw string) string {
	switch rustWrapperBase(raw) {
	case "Box", "Rc", "Arc":
		if args := rustGenericArgsOf(raw); len(args) == 1 {
			return args[0]
		}
	}
	return ""
}

// rustWrapperNameOK reports whether a declared Option/Result spelling
// names the standard (or anyhow/crate-aliased) wrapper rather than a
// same-named local declaration shadowing it in the caller's scope.
func (idx *rustScopeIndex) rustWrapperNameOK(caller *graph.Node, raw string) bool {
	full := rustBaseTypeName(raw)
	if head, _, qualified := strings.Cut(full, "::"); qualified {
		switch head {
		case "std", "alloc", "core", "anyhow", "crate":
			return true
		}
		return false
	}
	return idx.rustUnqualifiedStdName(caller, full, true)
}

// rustDerefNameOK is the stricter guard for Box/Rc/Arc auto-deref: only
// std/alloc/core spellings auto-deref; a crate-local Box never does.
func (idx *rustScopeIndex) rustDerefNameOK(caller *graph.Node, raw string) bool {
	full := rustBaseTypeName(raw)
	if head, _, qualified := strings.Cut(full, "::"); qualified {
		switch head {
		case "std", "alloc", "core":
			return true
		}
		return false
	}
	return idx.rustUnqualifiedStdName(caller, full, false)
}

func (idx *rustScopeIndex) rustUnqualifiedStdName(caller *graph.Node, base string, allowCrate bool) bool {
	if caller == nil {
		return true
	}
	for _, tn := range idx.ownerTypes[rustOwnerKey{repo: caller.RepoPrefix, owner: base}] {
		if tn != nil && tn.FilePath == caller.FilePath {
			return false // local declaration shadows the prelude name
		}
	}
	if idx.typeAliases != nil {
		path, aliased, ok := idx.ownerPath(caller, base)
		if !ok {
			return false
		}
		if aliased {
			// `use anyhow::Result` in the caller still names the std
			// wrapper; `use crate::mine::Result` does not.
			head, _, _ := strings.Cut(path, "::")
			switch head {
			case "std", "alloc", "core", "anyhow":
				return true
			case "crate":
				return allowCrate
			}
			return false
		}
	}
	return true
}

func (idx *rustScopeIndex) rustWrapperInnerFor(caller *graph.Node, raw string, err bool) string {
	if !idx.rustWrapperNameOK(caller, raw) {
		return ""
	}
	return rustWrapperInner(raw, err)
}

func (idx *rustScopeIndex) rustDerefInnerFor(caller *graph.Node, raw string) string {
	if !idx.rustDerefNameOK(caller, raw) {
		return ""
	}
	return rustDerefInner(raw)
}

// --- Declared field identity ---------------------------------------------
// fieldByIdentity keys each declaration by its qualified owner as
// resolved at the declaring file. Lookups are exact: no base-name or
// cross-crate guessing.

type rustFieldIdentityKey struct {
	repo    string
	crate   string
	owner   string
	variant string
	field   string
}

type rustFieldIdentityEntry struct {
	rawType       string
	typeQualified string
	node          *graph.Node
}

func rustFieldVariantOf(receiver string) (enumPart, variant string) {
	if i := strings.LastIndex(receiver, "."); i >= 0 {
		return receiver[:i], receiver[i+1:]
	}
	return receiver, ""
}

func (idx *rustScopeIndex) rustFieldEntry(repo, crate, owner, variant, field string) *rustFieldIdentityEntry {
	return idx.fieldByIdentity[rustFieldIdentityKey{repo: repo, crate: crate, owner: owner, variant: variant, field: field}]
}

// rustQualifiedType resolves a written type against node's file scope.
func (idx *rustScopeIndex) rustQualifiedType(node *graph.Node, written string) string {
	base := rustBaseTypeName(written)
	if base == "" || node == nil {
		return base
	}
	path, aliased, ok := idx.ownerPath(node, base)
	if !ok || path == "" {
		return ""
	}
	if aliased {
		head, _, hasSeg := strings.Cut(path, "::")
		switch head {
		case "crate", "std", "alloc", "core", "self", "super":
			return path
		}
		if hasSeg && idx.typeAliases != nil && idx.typeAliases.foreign[rustAliasKey{file: node.FilePath, name: head}] {
			return path
		}
		if hasSeg && !idx.startsAtLibrary(node, head) {
			return "crate::" + path
		}
		return path
	}
	if strings.Contains(path, "::") {
		head, _, _ := strings.Cut(path, "::")
		switch head {
		case "crate", "self", "super":
			return path
		}
		if idx.startsAtLibrary(node, head) {
			return path
		}
		return "crate::" + path
	}
	_, module := rustFactoryModule(node)
	if module != "" {
		return "crate::" + module + "::" + path
	}
	return path
}

// startsAtLibrary reports whether the first name of a path is another crate of
// this repository, and not a module of node's own crate.
func (idx *rustScopeIndex) startsAtLibrary(node *graph.Node, head string) bool {
	from := idx.crateModuleOf(node)
	if crate, library := idx.libraryCrate(node.RepoPrefix, head); !library || crate == from.crate {
		return false
	}
	return !idx.hasModule(node.RepoPrefix, from.crate, head) && !idx.hasModule(node.RepoPrefix, from.crate, joinRustUsePath(from.module, head))
}

// rustFieldWalkIdentity walks exact qualified identities from the
// caller's owner type; any missing or ambiguous hop fails closed.
func (idx *rustScopeIndex) rustFieldWalkIdentity(caller *graph.Node, fields []string) string {
	cur := idx.rustQualifiedType(caller, nodeReceiverType(caller))
	if cur == "" {
		return ""
	}
	crate := rustCrateOf(caller.FilePath)
	for _, f := range fields {
		e := idx.rustFieldEntry(caller.RepoPrefix, crate, cur, "", f)
		if e == nil || e.typeQualified == "" {
			return ""
		}
		cur = e.typeQualified
	}
	return cur
}

// rustFieldRawType returns the verbatim declared type for a #field hop
// from currentType (resolved in ctx, the producing declaration), plus
// the declaring field node. Falls back to the unambiguous base index.
func (idx *rustScopeIndex) rustFieldRawType(ctx *graph.Node, currentType, field, variant string) (string, *graph.Node) {
	if tuple := strings.TrimSpace(currentType); strings.HasPrefix(tuple, "(") && strings.HasSuffix(tuple, ")") {
		parts := rustSplitTopLevelArgs(tuple[1 : len(tuple)-1])
		if place, err := strconv.Atoi(field); err == nil && variant == "" && place < len(parts) {
			return parts[place], nil
		}
		return "", nil
	}
	if qualified := idx.rustQualifiedType(ctx, currentType); qualified != "" {
		key := rustFieldIdentityKey{repo: ctx.RepoPrefix, crate: rustCrateOf(ctx.FilePath), owner: qualified, variant: variant, field: field}
		if e, ok := idx.fieldByIdentity[key]; ok {
			if e == nil {
				return "", nil
			}
			return e.rawType, e.node
		}
	}
	if variant == "" && idx.fieldTypesByOwner != nil {
		return idx.fieldTypesByOwner[rustFieldKey{repo: ctx.RepoPrefix, crate: rustCrateOf(ctx.FilePath), owner: rustBaseTypeName(currentType), field: field}], nil
	}
	return "", nil
}

// rustFreeRootAccessible reports whether a same-file free function in
// candidate's inline scope is actually reachable from caller: same
// scope, or an explicit/glob import in the caller's own scope whose
// super/crate path lands exactly on the candidate's scope. A unique
// same-file name alone proves nothing — a sibling inline module can
// shadow the root factory with its own import.
func (idx *rustScopeIndex) rustFreeRootAccessible(caller, candidate *graph.Node, fn string) bool {
	candScope, _ := candidate.Meta["scope_mod"].(string)
	callerScope, _ := caller.Meta["scope_mod"].(string)
	if candScope == callerScope {
		return true
	}
	aliases := idx.typeAliases
	if aliases == nil {
		return false
	}
	scope := rustImportScope{caller.RepoPrefix, caller.FilePath, callerScope}
	if e, ok := aliases.inlineUses[rustScopedOwner{scope, fn}]; ok && !e.ambiguous {
		if target, ok := rustUseTargetScope(callerScope, e.source, true); ok && target == candScope {
			if strings.HasPrefix(normalizeRustUsePath(e.source), "crate") {
				_, module := rustFactoryModule(candidate)
				return module == ""
			}
			return true
		}
	}
	if e, ok := aliases.globs[scope]; ok && !e.ambiguous {
		if target, ok := rustUseTargetScope(callerScope, e.source, false); ok && target == candScope {
			if strings.HasPrefix(normalizeRustUsePath(e.source), "crate") {
				_, module := rustFactoryModule(candidate)
				return module == ""
			}
			return true
		}
	}
	return false
}

// rustUseTargetScope resolves a use path written in scope to the inline
// scope it names. For an explicit import (isFn) the final segment is the
// imported name; for a glob source it is the module prefix itself.
func rustUseTargetScope(scope, source string, isFn bool) (string, bool) {
	segs := strings.Split(strings.Trim(normalizeRustUsePath(source), ":"), "::")
	if isFn {
		if len(segs) == 0 {
			return "", false
		}
		segs = segs[:len(segs)-1]
	}
	if len(segs) == 0 {
		return scope, true
	}
	switch segs[0] {
	case "super":
		n := 0
		for n < len(segs) && segs[n] == "super" {
			n++
		}
		parts := []string{}
		if scope != "" {
			parts = strings.Split(scope, "::")
		}
		if n > len(parts) {
			return "", false
		}
		parts = parts[:len(parts)-n]
		parts = append(parts, segs[n:]...)
		return strings.Join(parts, "::"), true
	case "crate":
		return strings.Join(segs[1:], "::"), true
	case "self":
		parts := []string{}
		if scope != "" {
			parts = strings.Split(scope, "::")
		}
		parts = append(parts, segs[1:]...)
		return strings.Join(parts, "::"), true
	}
	return "", false
}

// rustFactoryAccessible requires a complete module path for cross-file
// factories. A named import shadows globs even when it is ambiguous.
func (idx *rustScopeIndex) rustFactoryAccessible(caller, candidate *graph.Node, fn, name string) bool {
	prefix, qualified := strings.CutSuffix(fn, "::"+name)
	if !qualified {
		if caller.FilePath == candidate.FilePath {
			return idx.rustFreeRootAccessible(caller, candidate, name)
		}
		if idx.typeAliases == nil {
			return false
		}
		scope := rustNodeImportScope(caller)
		use, named := idx.typeAliases.inlineUses[rustScopedOwner{scope, name}]
		if !named && scope.inline == "" {
			use, named = idx.typeAliases.rootUses[rustAliasKey{repo: caller.RepoPrefix, file: caller.FilePath, name: name}]
		}
		if named {
			var ok bool
			prefix, ok = strings.CutSuffix(use.source, "::"+name)
			if use.ambiguous || !ok {
				return false
			}
		} else {
			glob, ok := idx.typeAliases.globs[scope]
			if !ok || glob.ambiguous {
				return false
			}
			prefix = glob.source
		}
	}
	from, to := idx.crateModuleOf(caller), idx.crateModuleOf(candidate)
	module, crate, crossed, ok := idx.resolveExportPrefix(caller.RepoPrefix, from.crate, from.module, false, prefix)
	head, _, _ := strings.Cut(prefix, "::")
	if !ok || !crossed && !rustCrateKeyword(head) || crate != to.crate || module != to.module {
		return false
	}
	if crossed {
		return candidate.Meta["visibility"] == "public"
	}
	return candidate.Meta["visibility"] != "private" || module == "" || module == from.module || strings.HasPrefix(from.module, module+"::")
}
