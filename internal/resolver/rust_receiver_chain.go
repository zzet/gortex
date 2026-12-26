package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Helpers for rustScopeIndex.resolveReceiverChain / fieldWalk: verbatim
// generic returns (Result<T,E>, Option<T>, Box<T>) are kept on method
// nodes as rust_return_raw and on field nodes as field_type, so a chain
// step can unwrap a wrapper from those declarations alone.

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
// fieldTypesByOwner keys fields by base owner name within a crate, so two
// same-named types in different modules of one crate (searcher::Config
// and line_buffer::Config, both with a `binary` field) blank each other.
// The identity walk below keeps each field's qualified owner identity
// (resolved through the declaring file's imports) and its verbatim type.

type rustFieldIdentityEntry struct {
	ownerQualified string
	ownerBase      string
	// variant is the enum variant for variant fields (receiver meta
	// "Error.WithPath"); "" for struct fields. Same-named fields on
	// different variants carry different declared types.
	variant       string
	field         string
	rawType       string
	typeQualified string
	repo          string
	// node is the declaring field node, used as the producing context
	// for the next hop (its file wrote the field's type).
	node *graph.Node
}

// rustFieldVariantOf splits a field receiver spelling into its enum part
// and variant suffix ("Error.WithPath" -> "Error", "WithPath").
func rustFieldVariantOf(receiver string) (enumPart, variant string) {
	if i := strings.LastIndex(receiver, "."); i >= 0 {
		return receiver[:i], receiver[i+1:]
	}
	return receiver, ""
}

// rustFieldIdentityEntries returns this pass's field declarations,
// built alongside fieldTypesByOwner in buildRustScopeIndex's existing
// field scan. Per-index storage means a save or a different worktree
// can never inherit another pass's field identities.
func (idx *rustScopeIndex) rustFieldIdentityEntries() []rustFieldIdentityEntry {
	return idx.fieldIdentity
}

// rustQualifiedType resolves a written type against node's file scope:
// import-aliased paths keep their resolved source, unqualified local
// declarations gain their declaring module, and module-relative paths
// gain the crate root.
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
		// Alias sources are spelled relative to their exporting
		// module (e.g. `searcher::Config` from lib.rs) while import
		// sites spell them crate-rooted (`crate::searcher::Config`).
		// Canonicalize same-crate relatives so identities compare
		// equal; foreign library heads keep their spelling.
		head, _, hasSeg := strings.Cut(path, "::")
		switch head {
		case "crate", "std", "alloc", "core", "self", "super":
			return path
		}
		if hasSeg && idx.typeAliases != nil && idx.typeAliases.foreign[rustAliasKey{file: node.FilePath, name: head}] {
			return path
		}
		if hasSeg {
			return "crate::" + path
		}
		return path
	}
	if strings.Contains(path, "::") {
		head, _, _ := strings.Cut(path, "::")
		switch head {
		case "crate":
			return path
		case "self", "super":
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

// rustQualifiedSuffix reports whether one qualified spelling is a
// segment suffix of the other (crate::searcher::Config vs
// searcher::Config), for identities spelled from different files.
func rustQualifiedSuffix(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return strings.HasSuffix(a, "::"+b) || strings.HasSuffix(b, "::"+a)
}

// rustFieldWalkIdentity walks qualified field identities from the
// caller's owner type. It returns the final qualified type only when
// every hop is unambiguous for that identity chain.
func (idx *rustScopeIndex) rustFieldWalkIdentity(caller *graph.Node, fields []string) string {
	if got := idx.rustFieldWalkFrom(caller, fields, idx.rustQualifiedType(caller, nodeReceiverType(caller))); got != "" {
		return got
	}
	// Retry from every qualified identity whose base matches the
	// caller's owner (the computed start can miss when the impl
	// block's module spelling differs from the declaration's).
	base := rustBaseTypeName(nodeReceiverType(caller))
	if i := strings.LastIndex(base, "::"); i >= 0 {
		base = base[i+2:]
	}
	starts := map[string]bool{}
	for _, e := range idx.rustFieldIdentityEntries() {
		if e.repo == caller.RepoPrefix && e.ownerBase == base && e.ownerQualified != "" {
			starts[e.ownerQualified] = true
		}
	}
	results := map[string]bool{}
	for start := range starts {
		if got := idx.rustFieldWalkFrom(caller, fields, start); got != "" {
			results[got] = true
		}
	}
	if len(results) == 1 {
		for got := range results {
			return got
		}
	}
	return ""
}

func (idx *rustScopeIndex) rustFieldWalkFrom(caller *graph.Node, fields []string, start string) string {
	entries := idx.rustFieldIdentityEntries()
	if start == "" {
		return ""
	}
	current := map[string]bool{start: true}
	for _, f := range fields {
		next := map[string]bool{}
		for _, e := range entries {
			// Plain self.a.b hops walk struct fields only; variant
			// fields are reached through #field:<Variant> hops.
			if e.variant != "" {
				continue
			}
			if e.repo != caller.RepoPrefix || e.field != f {
				continue
			}
			matched := false
			for q := range current {
				if q == e.ownerQualified || rustQualifiedSuffix(q, e.ownerQualified) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			if e.typeQualified != "" {
				next[e.typeQualified] = true
			}
		}
		if len(next) == 0 {
			// Fall back to base-name matching for types whose qualified
			// identity could not be established (synthetic/foreign).
			for q := range current {
				base := rustBaseTypeName(q)
				for _, e := range entries {
					if e.variant == "" && e.repo == caller.RepoPrefix && e.field == f && e.ownerBase == base && e.typeQualified != "" {
						next[e.typeQualified] = true
					}
				}
			}
		}
		if len(next) == 0 {
			return ""
		}
		current = next
	}
	if len(current) != 1 {
		return ""
	}
	for q := range current {
		return q
	}
	return ""
}

// rustFieldRawType returns the verbatim declared field type for a
// #field chain hop from currentType, when every matching declaration
// agrees on one raw type.
func (idx *rustScopeIndex) rustFieldRawType(caller *graph.Node, currentType, field, variant string) (string, *graph.Node) {
	entries := idx.rustFieldIdentityEntries()
	qualified := idx.rustQualifiedType(caller, currentType)
	base := rustBaseTypeName(currentType)
	if i := strings.LastIndex(base, "::"); i >= 0 {
		base = base[i+2:]
	}
	// Qualified owner matches win; base-name matches are the fallback
	// for identities that could not be qualified. Variant hops match
	// only that variant's declarations, plain hops only struct fields.
	var qualifiedRaws, suffixRaws, baseRaws map[string]bool
	var qualifiedNode, suffixNode, baseNode *graph.Node
	for _, e := range entries {
		if e.repo != caller.RepoPrefix || e.field != field || e.variant != variant {
			continue
		}
		switch {
		case qualified != "" && e.ownerQualified == qualified:
			if qualifiedRaws == nil {
				qualifiedRaws = map[string]bool{}
			}
			if qualifiedNode == nil {
				qualifiedNode = e.node
			}
			qualifiedRaws[e.rawType] = true
		case qualified != "" && rustQualifiedSuffix(qualified, e.ownerQualified):
			if suffixRaws == nil {
				suffixRaws = map[string]bool{}
			}
			if suffixNode == nil {
				suffixNode = e.node
			}
			suffixRaws[e.rawType] = true
		case e.ownerBase == base:
			if baseRaws == nil {
				baseRaws = map[string]bool{}
			}
			if baseNode == nil {
				baseNode = e.node
			}
			baseRaws[e.rawType] = true
		}
	}
	for _, pair := range []struct {
		raws map[string]bool
		node *graph.Node
	}{{qualifiedRaws, qualifiedNode}, {suffixRaws, suffixNode}, {baseRaws, baseNode}} {
		if len(pair.raws) == 1 {
			for r := range pair.raws {
				return r, pair.node
			}
		}
		if len(pair.raws) > 1 {
			return "", nil
		}
	}
	if variant == "" && idx.fieldTypesByOwner != nil {
		return idx.fieldTypesByOwner[rustFieldKey{repo: caller.RepoPrefix, crate: rustCrateOf(caller.FilePath), owner: rustBaseTypeName(currentType), field: field}], nil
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
